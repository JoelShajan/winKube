//! Own the Windows process group and publish readiness only after the API and
//! any requested worker have completed their startup checks.

use crate::{cluster::Cluster, components::*, lifecycle::Lab, logs, windows};
use anyhow::{Context, Result, ensure};
use std::{
    collections::VecDeque,
    fs, io,
    io::Write,
    os::windows::process::CommandExt,
    path::Path,
    process::{Child, Command, Stdio},
    sync::mpsc::{self, Receiver},
    time::{Duration, Instant},
};
use windows_sys::Win32::System::Threading::CREATE_NEW_PROCESS_GROUP;

struct Supervisor {
    lab: Lab,
    _cluster: Cluster,
    children: Vec<(&'static Component, Child)>,
    stop: Receiver<()>,
    failures: VecDeque<Instant>,
    egress: Option<std::net::TcpListener>,
    gateway: Option<crate::linux::Tunnel>,
}

fn clear_worker_ready(dir: &Path) -> Result<()> {
    match fs::remove_file(dir.join("worker.ready")) {
        Err(e) if e.kind() == io::ErrorKind::NotFound => Ok(()),
        result => result.context("remove stale worker.ready"),
    }
}

// The worker publishes a complete record by rename. Only a missing file
// means startup is still in progress. A zero port disables metrics.
fn worker_port(dir: &Path, expected_pid: u32) -> Result<Option<u16>> {
    let ready = match fs::read_to_string(dir.join("worker.ready")) {
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(None),
        result => result.context("read worker.ready")?,
    };
    let mut fields = ready.split_whitespace();
    ensure!(
        fields.next().and_then(|s| s.parse::<u32>().ok()) == Some(expected_pid),
        "worker.ready does not belong to the current worker"
    );
    let port = fields
        .next()
        .context("missing metrics port")?
        .parse::<u16>()?;
    ensure!(fields.next().is_none(), "unexpected data in worker.ready");
    Ok(Some(port))
}

impl Supervisor {
    fn start(&mut self, component: &'static Component) -> Result<()> {
        let name = component.name;
        let log = logs::capture(&self.lab.dir, name, self.lab.profile.log_mib)?;
        let mut cmd = Command::new(self.lab.bin.join(format!("{name}.exe")));
        for (key, _) in std::env::vars_os() {
            if key
                .to_string_lossy()
                .to_ascii_uppercase()
                .starts_with("ETCD_")
            {
                cmd.env_remove(key);
            }
        }
        let mut arguments: Vec<_> = component
            .args
            .iter()
            .map(|arg| self.lab.profile.render(arg))
            .collect();
        if name == SERVER.name {
            if self.lab.profile.audit {
                fs::write(
                    self.lab.dir.join("audit-policy.yaml"),
                    include_str!("audit-policy.yaml"),
                )?;
                arguments.extend([
                    "--audit-policy-file=audit-policy.yaml".to_string(),
                    "--audit-log-path=audit.log".to_string(),
                    format!("--audit-log-maxsize={}", self.lab.profile.log_mib),
                    "--audit-log-maxbackup=1".to_string(),
                    "--audit-log-mode=batch".to_string(),
                ]);
            }
            let path = self.lab.dir.join("pki/service-cidr");
            let cidr = if path.try_exists()? {
                fs::read_to_string(path)?
            } else {
                "10.96.0.0/12".to_string()
            };
            arguments.push(format!("--service-cluster-ip-range={}", cidr.trim()));
            let network = self
                .lab
                .backend
                .map(|engine| self.lab.selected_network(engine))
                .transpose()?;
            if let Some(plan) = &self.lab.profile.linux {
                arguments.retain(|a| {
                    !a.starts_with("--client-ca-file=") && !a.starts_with("--allow-privileged=")
                });
                arguments.push(format!("--allow-privileged={}", plan.isolated_privileged));
                arguments.extend(
                    [
                        "--client-ca-file=pki/node-clients.crt",
                        "--kubelet-certificate-authority=pki/node-servers.crt",
                        "--kubelet-client-certificate=pki/linux/proxy.crt",
                        "--kubelet-client-key=pki/linux/proxy.key",
                        "--kubelet-preferred-address-types=InternalIP,Hostname",
                        "--egress-selector-config-file=egress.yaml",
                    ]
                    .map(String::from),
                );
            }
            if self.lab.profile.linux.is_some()
                || network.is_some_and(|provider| provider.advertises_api())
            {
                // Keep the actual Windows socket on loopback. The standard
                // reconciler advertises the reachable in-cluster TLS relay.
                let relay = crate::credentials::api_relay(cidr.trim())?;
                arguments.retain(|a| {
                    !a.starts_with("--advertise-address=")
                        && !a.starts_with("--endpoint-reconciler-type=")
                });
                arguments.push(format!("--advertise-address={relay}"));
            }
        }
        if let Some(backend) = self.lab.backend {
            if name == SERVER.name {
                // The API loads this configuration once. Reserve an OS-assigned
                // port until the worker can bind it, including during recovery.
                let reservation = std::net::TcpListener::bind((std::net::Ipv4Addr::LOCALHOST, 0))?;
                let port = reservation.local_addr()?.port();
                fs::write(
                    self.lab.dir.join("egress.yaml"),
                    include_str!("egress.yaml").replace("{port}", &port.to_string()),
                )?;
                self.egress = Some(reservation);
                arguments.push("--egress-selector-config-file=egress.yaml".to_string());
                arguments.retain(|s| !s.starts_with("--client-ca-file="));
                arguments.extend(
                    [
                        "--client-ca-file=pki/node-clients.crt",
                        "--kubelet-certificate-authority=pki/node-servers.crt",
                        "--kubelet-client-certificate=pki/worker/proxy.crt",
                        "--kubelet-client-key=pki/worker/proxy.key",
                        "--kubelet-preferred-address-types=Hostname,InternalIP",
                    ]
                    .map(String::from),
                );
            } else if name == crate::worker::COMPONENT.name {
                arguments.extend(self.lab.runtime_arguments(backend)?);
                let reservation = self
                    .egress
                    .as_ref()
                    .context("missing egress listener reservation")?;
                arguments.push("--wait-for-api".into());
                arguments.push(format!(
                    "--egress-port={}",
                    reservation.local_addr()?.port()
                ));
                arguments.extend([
                    format!("--api={}", self.lab.profile.endpoint()),
                    format!("--engine={}", backend.name()),
                    format!("--log-mib={}", self.lab.profile.log_mib),
                ]);
            }
        }
        let child = cmd
            .args(arguments)
            .current_dir(&self.lab.dir)
            .creation_flags(CREATE_NEW_PROCESS_GROUP)
            .env_remove("KUBECONFIG")
            .env("NO_PROXY", "127.0.0.1,localhost")
            .stdin(if name == crate::worker::COMPONENT.name {
                Stdio::piped()
            } else {
                Stdio::null()
            })
            .stdout(log.try_clone()?)
            .stderr(log)
            .spawn()
            .with_context(|| format!("start {name}"))?;
        println!("Started {name} (PID {}).", child.id());
        self.children.push((component, child));
        Ok(())
    }

    // Runtime preparation can overlap etcd and API startup. The worker
    // waits for an explicit grant before serving requests or reconciling.
    fn launch(&mut self) -> Result<()> {
        if let Some(plan) = &self.lab.profile.linux {
            self.gateway = Some(crate::linux::Tunnel::start(&self.lab, plan)?);
        }
        self.start(&ETCD)?;
        self.start(&SERVER)?;
        if let Some(engine) = self.lab.backend {
            clear_worker_ready(&self.lab.dir)?;
            self.lab.save_runtime(engine)?;
            self.start(&crate::worker::COMPONENT)?;
        }
        Ok(())
    }

    fn interrupted(&self, delay: Duration) -> bool {
        self.stop.recv_timeout(delay).is_ok() || self.lab.dir.join("stop").exists()
    }

    fn monitor(&mut self) -> Result<()> {
        let mut deadline = Instant::now() + Duration::from_secs(120);
        let probe = crate::readiness::Probe::new(&self.lab.dir, self.lab.profile.api_port)?;
        let mut ready = false;
        while !self.interrupted(Duration::from_millis(if ready { 300 } else { 45 })) {
            let mut failed = None;
            for (component, child) in &mut self.children {
                if let Some(status) = child.try_wait()? {
                    eprintln!(
                        "{} exited with {status}. Check {}.log",
                        component.name, component.name
                    );
                    failed = Some(component.name);
                    break;
                }
            }
            if let Some(tunnel) = &mut self.gateway
                && !tunnel.alive()?
            {
                failed = Some("linux-gateway");
            }
            if let Some(name) = failed {
                let _ = fs::remove_file(self.lab.dir.join("ready"));
                self.failures
                    .retain(|t| t.elapsed() < Duration::from_secs(60));
                ensure!(
                    self.failures.len() < 3,
                    "restart limit reached after failure of {name}"
                );
                self.failures.push_back(Instant::now());
                self.shutdown();
                if self.interrupted(Duration::from_secs(self.failures.len() as u64)) {
                    return Ok(());
                }
                self.launch()?;
                ready = false;
                deadline = Instant::now() + Duration::from_secs(120);
                continue;
            }
            if !ready {
                ensure!(
                    Instant::now() < deadline,
                    "API readiness timeout. Check kube-apiserver.log"
                );
                if let Some(tunnel) = &mut self.gateway
                    && !tunnel.ready()?
                {
                    continue;
                }
                if !probe.ready() {
                    continue;
                }
                if !self.children.iter().any(|(c, _)| c.name == CONTROLLER.name) {
                    self.start(&CONTROLLER)?;
                    self.start(&SCHEDULER)?;
                }
                if let Some(engine) = self.lab.backend
                    && self.egress.is_some()
                {
                    if !probe.worker_access(
                        engine == crate::worker::Backend::Docker,
                        &crate::credentials::enrolled(&self.lab.dir.join("pki"))?,
                    )? {
                        continue;
                    }
                    let (_, worker) = self
                        .children
                        .iter_mut()
                        .find(|(c, _)| c.name == crate::worker::COMPONENT.name)
                        .context("worker process missing")?;
                    let mut gate = worker.stdin.take().context("worker startup pipe missing")?;
                    self.egress.take();
                    gate.write_all(b"ready\n")
                        .context("release worker startup gate")?;
                }
                if self.gateway.is_some() && !probe.linux_access()? {
                    continue;
                }
                if !probe.default_account() {
                    continue;
                }
                let port = if self.lab.backend.is_some() {
                    let (_, child) = self
                        .children
                        .iter()
                        .find(|(component, _)| component.name == crate::worker::COMPONENT.name)
                        .context("worker process missing")?;
                    let Some(port) = worker_port(&self.lab.dir, child.id())? else {
                        continue;
                    };
                    (port != 0).then_some(port)
                } else {
                    None
                };
                if !probe.metrics(&self.lab.dir, port)? {
                    continue;
                }
                let mut info = format!("supervisor {}", std::process::id());
                for (component, child) in &self.children {
                    info.push_str(&format!("\n{} {}", component.name, child.id()));
                }
                fs::write(self.lab.dir.join("ready.new"), info)?;
                fs::rename(self.lab.dir.join("ready.new"), self.lab.dir.join("ready"))?;
                println!(
                    "API ready at {}. Press Ctrl+C to stop.",
                    self.lab.profile.endpoint()
                );
                ready = true;
            }
        }
        Ok(())
    }

    fn shutdown(&mut self) {
        self.gateway.take();
        // Stop the worker first so its cleanup can still use the API.
        if let Some(index) = self
            .children
            .iter()
            .position(|(c, _)| c.name == crate::worker::COMPONENT.name)
        {
            self.children[index..].rotate_left(1);
        }
        for (component, mut child) in self.children.drain(..).rev() {
            drop(child.stdin.take());
            if let Err(e) = windows::request_shutdown(&mut child) {
                eprintln!("{e:#}");
            }
            let deadline = Instant::now()
                + Duration::from_secs(if component.name == crate::worker::COMPONENT.name {
                    16
                } else {
                    8
                });
            while Instant::now() < deadline && matches!(child.try_wait(), Ok(None)) {
                std::thread::sleep(Duration::from_millis(80));
            }
            if matches!(child.try_wait(), Ok(None)) {
                eprintln!("Forced stop of {}", component.name);
                let _ = child.kill();
            }
            let _ = child.wait();
            if component.name == crate::worker::COMPONENT.name {
                if let Err(err) = clear_worker_ready(&self.lab.dir) {
                    eprintln!("{err:#}");
                }
                for index in 1..=self.lab.profile.node.count() {
                    let name = crate::nodes::name(index);
                    let result = self
                        .lab
                        .client()
                        .args([
                            "--request-timeout=4s",
                            "delete",
                            "nodes",
                            &format!("--field-selector=metadata.name={name}"),
                            "--selector=winkube.local/worker=http",
                            "--ignore-not-found",
                            "--wait=false",
                        ])
                        .output();
                    if !result.is_ok_and(|v| v.status.success()) {
                        eprintln!("Could not unregister {name}")
                    }
                }
            }
        }
    }
}

impl Drop for Supervisor {
    fn drop(&mut self) {
        let _ = fs::remove_file(self.lab.dir.join("ready"));
        self.shutdown();
    }
}

/// Runs the supervisor in the foreground while holding the lab lock.
/// The Windows job remains live until the supervisor exits.
pub fn run(lab: Lab) -> Result<()> {
    lab.preflight(true)?;
    let (send, stop) = mpsc::channel();
    ctrlc::set_handler(move || {
        let _ = send.send(());
    })?;
    let cluster = Cluster::open(lab.dir.clone())?;
    let pki = lab.dir.join("pki");
    crate::credentials::check(&pki)?;
    crate::credentials::aggregation(&pki)?;
    if let Some(saved) = crate::worker::active(&lab.dir)?
        && (Some(saved) != lab.backend || saved == crate::worker::Backend::Cri)
    {
        lab.cleanup_runtime()?;
    }
    if let Some(engine) = lab.backend {
        lab.worker_command(engine, "--check")?;
        crate::credentials::worker_group(&pki, lab.profile.node.count())?;
    }
    for file in ["stop", "ready"] {
        let _ = fs::remove_file(lab.dir.join(file));
    }
    // Early close would kill the supervisor itself. Windows owns cleanup at exit.
    std::mem::forget(windows::supervise_descendants(&lab.profile)?);
    let mut host = Supervisor {
        lab,
        _cluster: cluster,
        children: Vec::new(),
        stop,
        failures: VecDeque::new(),
        egress: None,
        gateway: None,
    };
    host.launch()?;
    host.monitor()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn worker_readiness_belongs_to_the_spawned_process() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("worker.ready");
        clear_worker_ready(dir.path())?;
        assert_eq!(worker_port(dir.path(), 42)?, None);
        for value in ["", "10 7777", "42", "abc 0", "42 65536", "42 0 extra"] {
            fs::write(&path, value)?;
            assert!(worker_port(dir.path(), 42).is_err());
        }
        for port in [0, 7777] {
            fs::write(&path, format!("42 {port}"))?;
            assert_eq!(worker_port(dir.path(), 42)?, Some(port));
            clear_worker_ready(dir.path())?;
        }
        fs::create_dir(&path)?;
        assert!(clear_worker_ready(dir.path()).is_err());
        assert!(worker_port(dir.path(), 42).is_err());
        Ok(())
    }
}
