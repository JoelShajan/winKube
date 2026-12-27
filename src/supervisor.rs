use crate::{cluster::Cluster, components::*, windows};
use anyhow::{Context, Result, bail, ensure};
use std::{
    fs::File,
    net::{Ipv4Addr, TcpListener},
    path::PathBuf,
    process::{Child, Command, Stdio},
    sync::mpsc::{self, Receiver},
    time::{Duration, Instant},
};

struct Supervisor {
    bin: PathBuf,
    cluster: Cluster,
    children: Vec<(&'static str, Child)>,
    stop: Receiver<()>,
}

impl Supervisor {
    fn start(&mut self, component: &'static Component) -> Result<()> {
        let name = component.name;
        let log = File::create(self.cluster.dir.join(format!("{name}.log")))?;
        let mut cmd = Command::new(self.bin.join(format!("{name}.exe")));
        // etcd also accepts settings from the environment. Keep user settings
        // for other clusters from changing this server's listeners or identity.
        for (key, _) in std::env::vars_os() {
            if key
                .to_string_lossy()
                .to_ascii_uppercase()
                .starts_with("ETCD_")
            {
                cmd.env_remove(key);
            }
        }
        let child = cmd
            .args(component.args)
            .current_dir(&self.cluster.dir)
            .env_remove("KUBECONFIG")
            .env("NO_PROXY", "127.0.0.1,localhost")
            .stdin(Stdio::null())
            .stdout(log.try_clone()?)
            .stderr(log)
            .spawn()
            .with_context(|| format!("start {name}"))?;
        println!("Started {name} (PID {}).", child.id());
        self.children.push((name, child));
        Ok(())
    }

    fn stopped(&mut self) -> Result<bool> {
        if self.stop.recv_timeout(Duration::from_millis(300)).is_ok() {
            return Ok(true);
        }
        for (name, child) in &mut self.children {
            if let Some(status) = child.try_wait()? {
                bail!(
                    "{name} exited with {status}. See {}",
                    self.cluster.dir.join(format!("{name}.log")).display()
                );
            }
        }
        Ok(false)
    }

    fn wait_for_api(&mut self) -> Result<bool> {
        let deadline = Instant::now() + Duration::from_secs(120);
        while !self.stopped()? {
            let result = Command::new(self.bin.join("kubectl.exe"))
                .arg("--kubeconfig")
                .arg(self.cluster.config())
                .args(["--request-timeout=3s", "get", "--raw=/readyz"])
                .env("NO_PROXY", "127.0.0.1,localhost")
                .output()?;
            if result.status.success() && result.stdout == b"ok" {
                return Ok(true);
            }
            if Instant::now() >= deadline {
                bail!(
                    "API readiness timeout. Check kube-apiserver.log. {}",
                    String::from_utf8_lossy(&result.stderr)
                );
            }
        }
        Ok(false)
    }
}

impl Drop for Supervisor {
    fn drop(&mut self) {
        // Ctrl+C is delivered to all processes sharing this console. Allow
        // a short drain before enforcing shutdown, including on startup error.
        let deadline = Instant::now() + Duration::from_secs(5);
        for (_, child) in self.children.iter_mut().rev() {
            while Instant::now() < deadline && matches!(child.try_wait(), Ok(None)) {
                std::thread::sleep(Duration::from_millis(50));
            }
            let _ = child.kill();
            let _ = child.wait();
        }
    }
}

pub fn run(bin: PathBuf, dir: PathBuf) -> Result<()> {
    for name in ALL.iter().map(|c| c.name).chain(["kubectl"]) {
        let exe = bin.join(format!("{name}.exe"));
        ensure!(
            exe.is_file(),
            "missing {}. Run scripts/build.ps1 first",
            exe.display()
        );
    }
    for port in PORTS {
        TcpListener::bind((Ipv4Addr::LOCALHOST, port))
            .with_context(|| format!("loopback port {port} unavailable"))?;
    }
    let (send, stop) = mpsc::channel();
    ctrlc::set_handler(move || {
        let _ = send.send(());
    })?;
    let cluster = Cluster::open(dir)?;
    // Closing this handle terminates the entire job, including this process.
    // Keep it alive until Windows closes it at process exit.
    std::mem::forget(windows::supervise_descendants()?);
    let mut host = Supervisor {
        bin,
        cluster,
        children: Vec::new(),
        stop,
    };
    host.start(&ETCD)?;
    host.start(&SERVER)?;
    if !host.wait_for_api()? {
        return Ok(());
    }
    host.start(&CONTROLLER)?;
    host.start(&SCHEDULER)?;
    println!("API ready at {API}. There is no workload worker yet.");
    println!("Kubeconfig: {}", host.cluster.config().display());
    println!("Press Ctrl+C to stop.");
    while !host.stopped()? {}
    Ok(())
}
