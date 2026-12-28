//! Serialize user commands separately from the running supervisor. A command
//! can request shutdown while the supervisor still holds the cluster lock.

use crate::{cluster::Cluster, components::ALL, logs};
use anyhow::{Context, Result, bail, ensure};
use std::{
    env,
    fs::{self, File, TryLockError},
    net::{Ipv4Addr, TcpListener},
    os::windows::process::CommandExt,
    path::PathBuf,
    process::{Command, Stdio},
    thread::sleep,
    time::{Duration, Instant},
};
use windows_sys::Win32::System::Threading::CREATE_NO_WINDOW;

/// Resolved paths and settings for one invocation of the CLI.
pub struct Lab {
    pub backend: Option<crate::worker::Backend>,
    pub profile: crate::profile::Profile,
    pub bin: PathBuf,
    pub dir: PathBuf,
}

impl Lab {
    /// Builds a kubectl command bound to this lab’s administrator kubeconfig.
    pub fn client(&self) -> Command {
        let mut cmd = Command::new(self.bin.join("kubectl.exe"));
        cmd.arg("--kubeconfig")
            .arg(self.dir.join("pki/admin.conf"))
            .env("NO_PROXY", "127.0.0.1,localhost");
        cmd
    }

    /// Checks the API with this lab’s credentials.
    pub fn ready(&self) -> bool {
        crate::readiness::Probe::new(&self.dir, self.profile.api_port).is_ok_and(|p| p.ready())
    }

    /// Validates the required binaries. Check ports only for a stopped lab.
    pub fn preflight(&self, ports: bool) -> Result<()> {
        for name in ALL.iter().map(|c| c.name).chain(["kubectl"]) {
            let exe = self.bin.join(format!("{name}.exe"));
            ensure!(
                exe.is_file(),
                "missing {}. Extract the full release.",
                exe.display()
            );
        }
        if ports {
            for port in self.profile.ports() {
                TcpListener::bind((Ipv4Addr::LOCALHOST, port))
                    .with_context(|| format!("loopback port {port} unavailable"))?;
            }
        }
        Ok(())
    }

    /// Uses the cluster lock to detect an active supervisor, even during startup.
    pub fn running(&self) -> Result<bool> {
        if !self.dir.try_exists()? {
            return Ok(false);
        }
        Cluster::prepare(&self.dir)?;
        let lock = File::options()
            .write(true)
            .open(self.dir.join("cluster.lock"))?;
        match lock.try_lock() {
            Ok(()) => Ok(false),
            Err(TryLockError::WouldBlock) => Ok(true),
            Err(TryLockError::Error(e)) => Err(e.into()),
        }
    }

    /// Reports process ownership and API readiness separately.
    pub fn status(&self) -> Result<()> {
        if !self.running()? {
            println!("Stopped");
        } else if self.ready() {
            let state = fs::read_to_string(self.dir.join("ready")).unwrap_or_default();
            if state.is_empty() {
                println!("Starting");
            } else {
                println!("Ready {}\n{state}", self.profile.endpoint());
            }
        } else {
            println!("API unavailable");
        }
        Ok(())
    }

    /// Checks the active API or the port bindings needed for the next startup.
    pub fn doctor(&self) -> Result<()> {
        let active = self.running()?;
        if self.dir.try_exists()? {
            crate::credentials::check(&self.dir.join("pki"))?;
            crate::worker::active(&self.dir)?;
        }
        self.preflight(!active)?;
        println!("Binaries: {}", self.bin.display());
        println!("State: {}", self.dir.display());
        println!("Ports: {:?}", self.profile.ports());
        if let Some(percent) = self.profile.cpu_percent {
            println!("CPU cap: {percent}%");
        }
        if let Some(mib) = self.profile.memory_mib {
            println!("Memory cap: {mib} MiB");
        }
        if active {
            ensure!(
                self.ready(),
                "API unavailable. Run winkube logs kube-apiserver"
            );
            println!("Authenticated API ready at {}", self.profile.endpoint());
        } else {
            println!("Loopback ports available. Cluster stopped.");
        }
        Ok(())
    }

    /// Serializes lifecycle changes until the returned file is dropped.
    pub fn lock_command(&self) -> Result<File> {
        let command = File::options()
            .create(true)
            .truncate(false)
            .write(true)
            .open(self.dir.join("command.lock"))?;
        command
            .try_lock()
            .context("another lifecycle command is in progress")?;
        Ok(command)
    }

    /// Applies the requested stop and start operations under one command lock.
    /// Check a new provider before stopping a healthy session.
    pub fn change(&self, stop: bool, start: bool) -> Result<()> {
        if !self.dir.try_exists()? {
            if !start {
                println!("Stopped");
                return Ok(());
            }
            self.preflight(true)?;
            drop(Cluster::open(self.dir.clone())?);
        }
        Cluster::prepare(&self.dir)?;
        let _command = self.lock_command()?;
        if start && !self.dir.join("pki").try_exists()? {
            // Recover first use before the launcher creates its supervisor log.
            drop(Cluster::open_at(
                self.dir.clone(),
                &self.profile.endpoint(),
            )?);
        }
        let active = self.running()?;
        // Stopping must remain possible when a session is unreadable. The
        // subsequent cleanup still requires a valid provider record.
        let mode = if start {
            crate::worker::active(&self.dir)?
        } else {
            None
        };
        let attach = start && self.backend.is_some() && mode != self.backend;
        if start
            && active
            && (attach || stop)
            && let Some(engine) = self.backend
        {
            self.worker_command(engine, "--check")?;
        }
        if (stop || attach) && active {
            fs::write(self.dir.join("stop"), b"stop")?;
            let until = Instant::now() + Duration::from_secs(70);
            while self.running()? {
                ensure!(Instant::now() < until, "stop timed out. Check winkube logs");
                sleep(Duration::from_millis(150));
            }
        }
        if !self.running()?
            && (!start
                || self.backend.is_none()
                || mode != self.backend
                || mode == Some(crate::worker::Backend::Cri))
        {
            self.cleanup_runtime()?;
        }
        if !start {
            println!("Stopped");
            return Ok(());
        }
        if !self.running()? {
            self.launch()?;
        } else {
            ensure!(self.ready(), "API unavailable. Run winkube logs");
        }
        println!(
            "API ready at {}.\nKubeconfig: {}",
            self.profile.endpoint(),
            self.dir.join("pki/admin.conf").display()
        );
        Ok(())
    }

    fn launch(&self) -> Result<()> {
        self.preflight(true)?;
        for file in ["stop", "ready"] {
            let path = self.dir.join(file);
            if path.try_exists()? {
                fs::remove_file(path)?;
            }
        }
        let log = logs::rotate(&self.dir, "supervisor")?;
        crate::windows::detach_stdio()?;
        let mut cmd = Command::new(env::current_exe()?);
        cmd.arg("up");
        if let Some(engine) = self.backend {
            cmd.args(["--engine", engine.name()]);
        }
        let mut child = cmd
            .args(["--foreground", "--state"])
            .arg(&self.dir)
            .arg("--bin-dir")
            .arg(&self.bin)
            .creation_flags(CREATE_NO_WINDOW)
            .stdin(Stdio::null())
            .stdout(log.try_clone()?)
            .stderr(log)
            .spawn()?;
        let until = Instant::now() + Duration::from_secs(145);
        loop {
            if let Some(code) = child.try_wait()? {
                let _ = logs::tail(&self.dir, "supervisor", 10, false);
                bail!("supervisor exited with {code}");
            }
            if self.dir.join("ready").is_file() {
                return Ok(());
            }
            if Instant::now() >= until {
                child.kill()?;
                child.wait()?;
                bail!("startup timed out. Run winkube logs");
            }
            sleep(Duration::from_millis(20));
        }
    }

    /// Moves a stopped lab’s etcd data to a backup after runtime cleanup.
    /// The lab keeps its credentials.
    pub fn reset(&self) -> Result<()> {
        ensure!(
            self.dir.join("pki/admin.conf").is_file(),
            "no cluster at {}",
            self.dir.display()
        );
        let _command = self.lock_command()?;
        let cluster = Cluster::open(self.dir.clone()).context("stop the cluster before reset")?;
        self.cleanup_runtime()?;
        let data = cluster.dir.join("data");
        if data.try_exists()? {
            ensure!(
                data.join("member").is_dir(),
                "unrecognized etcd data directory"
            );
            let backup = cluster.dir.join(format!(
                "backup-{}",
                time::OffsetDateTime::now_utc().unix_timestamp_nanos()
            ));
            fs::rename(data, &backup)?;
            println!("Saved previous database in {}", backup.display());
        }
        println!("Start the empty cluster with winkube up.");
        Ok(())
    }
}
