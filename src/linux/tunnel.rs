//! Keep the Linux gateway tied to the Windows supervisor's job. SSH transports
//! encrypted TCP streams. Both API and egress independently authenticate TLS.
use super::{Inventory, enroll};
use crate::lifecycle::Lab;
use anyhow::{Context, Result, ensure};
use std::{
    fs,
    io::{BufRead, BufReader, Write},
    net::{Ipv4Addr, TcpListener},
    os::windows::process::CommandExt,
    process::{Child, Stdio},
    sync::mpsc::{self, Receiver},
};
use windows_sys::Win32::System::Threading::CREATE_NEW_PROCESS_GROUP;

pub struct Tunnel {
    child: Child,
    signal: Receiver<Option<std::process::ChildStdin>>,
    ready: bool,
}

impl Tunnel {
    pub fn start(lab: &Lab, plan: &Inventory) -> Result<Self> {
        let pki = lab.dir.join("pki");
        plan.verify(&pki)?;
        enroll::trust(plan, &pki)?;
        let gateway = plan.node(&plan.gateway)?;
        let api = lab.profile.api_port;
        let service = crate::credentials::service_range(api).0;
        ensure!(
            fs::read_to_string(pki.join("service-cidr"))?.trim() == service,
            "unexpected Service address range"
        );
        let networks = plan
            .nodes
            .iter()
            .filter(|n| pki.join("linux").join(format!("node-{}", n.name)).is_dir())
            .map(|n| format!("{}/32", n.address))
            .chain([service, plan.pod_network.clone()])
            .collect::<Vec<_>>();
        let mut payload = serde_json::json!({
            "API":format!("{}:{api}",gateway.address),
            "Egress":plan.egress_port,"Networks":networks,
            "Certificate":fs::read_to_string(pki.join("egress/server.crt"))?,
            "Key":fs::read_to_string(pki.join("egress/server.key"))?,
            "CA":fs::read_to_string(pki.join("egress/ca.crt"))?
        });
        let local = TcpListener::bind((Ipv4Addr::LOCALHOST, 0))?;
        let port = local.local_addr()?.port();
        fs::write(
            lab.dir.join("egress.yaml"),
            include_str!("../egress.yaml").replace("{port}", &port.to_string()),
        )?;
        let mut cmd = plan.ssh(lab, gateway)?;
        cmd.args([
            "-o",
            "ExitOnForwardFailure=yes",
            "-R",
            &format!("127.0.0.1:0:127.0.0.1:{api}"),
            "-L",
            &format!("127.0.0.1:{port}:127.0.0.1:{}", plan.egress_port),
            &gateway.ssh.ip().to_string(),
            "/usr/local/bin/winkube-netd gateway",
        ])
        .creation_flags(CREATE_NEW_PROCESS_GROUP)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
        let mut log = crate::logs::capture(&lab.dir, "linux-gateway", lab.profile.log_mib)?;
        // OpenSSH must acquire this port itself. ExitOnForwardFailure makes
        // a competing bind a startup failure instead of using another relay.
        drop(local);
        let mut child = cmd
            .spawn()
            .context("start the Linux gateway over Windows OpenSSH")?;
        let mut input = child.stdin.take().expect("piped gateway input");
        let output = child.stdout.take().expect("piped gateway output");
        let stderr = child.stderr.take().expect("piped gateway diagnostics");
        let (tx, signal) = mpsc::channel();
        std::thread::spawn(move || {
            // Fedora permits an ephemeral reverse forward. Wait for OpenSSH
            // to confirm the assigned port before starting the guest listener.
            let mut errors = BufReader::new(stderr);
            let mut line = String::new();
            let port = loop {
                line.clear();
                match errors.read_line(&mut line) {
                    Ok(0) | Err(_) => return,
                    Ok(_) => {
                        let _ = log.write_all(line.as_bytes());
                    }
                }
                if let Some(port) = allocated_port(&line, api) {
                    break port;
                }
            };
            std::thread::spawn(move || {
                let _ = std::io::copy(&mut errors, &mut log);
            });
            payload["Forward"] = port.into();
            line.clear();
            let ok = serde_json::to_writer(&mut input, &payload).is_ok()
                && input.write_all(b"\n").is_ok()
                && BufReader::new(output).read_line(&mut line).is_ok()
                && line.trim() == "ready";
            let _ = tx.send(ok.then_some(input));
        });
        Ok(Self {
            child,
            signal,
            ready: false,
        })
    }

    pub fn alive(&mut self) -> Result<bool> {
        Ok(self.child.try_wait()?.is_none())
    }

    pub fn ready(&mut self) -> Result<bool> {
        if !self.ready {
            match self.signal.try_recv() {
                Ok(Some(input)) => {
                    self.child.stdin = Some(input);
                    self.ready = true;
                }
                Err(mpsc::TryRecvError::Empty) => return Ok(false),
                _ => anyhow::bail!("gateway startup failed. Check linux-gateway.log"),
            }
        }
        Ok(self.ready)
    }
}

impl Drop for Tunnel {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

fn allocated_port(line: &str, api: u16) -> Option<u16> {
    let (port, dest) = line
        .trim()
        .strip_prefix("Allocated port ")?
        .split_once(" for remote forward to ")?;
    if dest != format!("127.0.0.1:{api}") {
        return None;
    }
    port.parse().ok().filter(|v| *v != 0)
}

#[test]
fn accepts_only_the_requested_loopback_forward() {
    assert_eq!(
        allocated_port(
            "Allocated port 42322 for remote forward to 127.0.0.1:19460\r\n",
            19460
        ),
        Some(42322)
    );
    assert_eq!(
        allocated_port(
            "Allocated port 42322 for remote forward to 127.0.0.1:19461",
            19460
        ),
        None
    );
}
