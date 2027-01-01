//! Operator-mediated enrollment. Only public files cross between hosts.
//! The worker directory never contains an administrator kubeconfig.
use crate::{
    cluster::Cluster,
    profile,
    worker::{Backend, CriConfig},
};
use anyhow::{Context, Result, ensure};
use std::{
    env, fs,
    path::{Path, PathBuf},
    process::Command,
};

#[derive(clap::Subcommand)]
pub enum Action {
    /// Generate a local key and a public request on the joining PC.
    Request {
        name: String,
        #[arg(long)]
        address: String,
        #[arg(long)]
        out: PathBuf,
    },
    /// Sign a verified request while the target control plane is stopped.
    Approve {
        name: String,
        /// Reserve Pod addresses for this worker (default 110).
        #[arg(long, value_parser = clap::value_parser!(i32).range(1..))]
        max_pods: Option<i32>,
        #[arg(long)]
        address: String,
        #[arg(long)]
        listen: String,
        #[arg(long)]
        request: PathBuf,
        #[arg(long)]
        sha256: String,
        #[arg(long)]
        out: PathBuf,
    },
    /// Install the verified approval on the joining PC.
    Join {
        name: String,
        #[arg(long)]
        approval: PathBuf,
        #[arg(long)]
        sha256: String,
    },
    /// Run the joined worker in this console. Stop with Ctrl+C or worker stop.
    Run {
        name: String,
        #[arg(long, value_enum)]
        engine: Backend,
        /// Maximum concurrent health probes on this worker (default 16).
        #[arg(long, value_parser = clap::value_parser!(i64).range(1..))]
        probe_concurrency: Option<i64>,
        #[command(flatten)]
        budget: profile::NodeBudget,
        #[command(flatten)]
        worker: profile::WorkerSettings,
        #[command(flatten)]
        cri: CriConfig,
    },
    /// Stop this worker or retry incomplete cleanup on the original runtime.
    Stop { name: String },
    /// Remove the trust root from a stopped control plane.
    Revoke { name: String },
}

fn busy(lock: &fs::File) -> Result<bool> {
    match lock.try_lock() {
        Ok(()) => Ok(false),
        Err(fs::TryLockError::WouldBlock) => Ok(true),
        Err(fs::TryLockError::Error(e)) => Err(e.into()),
    }
}

// The launcher holds the enrollment lock. Put both long-running workers and
// offline cleanup in its Job Object so neither can outlive that lock.
fn supervise(cmd: &Command) -> Result<()> {
    ensure!(
        Path::new(cmd.get_program()).is_file(),
        "missing winkube-worker.exe"
    );
    // The child receives Ctrl+C directly. Keep the launcher alive until exit.
    ctrlc::set_handler(|| {})?;
    std::mem::forget(crate::windows::supervise_descendants(
        &profile::Profile::default(),
    )?);
    Ok(())
}

/// Keep node keys on the joining host. Both administrative operations
/// serialize with cluster startup so that trust changes take effect together.
pub fn run(
    action: Action,
    state: Option<PathBuf>,
    cluster: Option<String>,
    bin: &Path,
) -> Result<()> {
    let name = match &action {
        Action::Request { name, .. }
        | Action::Approve { name, .. }
        | Action::Join { name, .. }
        | Action::Run { name, .. }
        | Action::Stop { name }
        | Action::Revoke { name } => name.clone(),
    };
    ensure!(
        (4..=63).contains(&name.len())
            && name.starts_with("wk-")
            && !name.ends_with('-')
            && !name[3..].starts_with('-')
            && name
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-'),
        "use a DNS label starting with wk-"
    );
    let admin = matches!(action, Action::Approve { .. } | Action::Revoke { .. });
    let dir = if admin {
        match state {
            Some(p) => p,
            None => profile::resolve(cluster)?.0,
        }
    } else {
        ensure!(
            cluster.is_none(),
            "--cluster applies only to approval and revocation"
        );
        match state {
            Some(p) => p,
            None => PathBuf::from(env::var_os("LOCALAPPDATA").context("LOCALAPPDATA missing")?)
                .join(format!("winKubeWorker-{name}")),
        }
    };
    let dir = std::path::absolute(dir)?;
    let mut cmd = Command::new(bin.join("winkube-worker.exe"));
    cmd.current_dir(&dir)
        .arg(format!("--peer-name={name}"))
        .env_remove("KUBECONFIG");
    let request = matches!(action, Action::Request { .. });
    let _cluster = if admin {
        crate::private::validate_lab(&dir)?;
        ensure!(
            dir.join("pki/admin.conf").is_file(),
            "create the control plane first"
        );
        ensure!(
            !dir.join("pki/linux").try_exists()?,
            "use node join for external Linux profiles"
        );
        let guard =
            Cluster::open(dir.clone()).context("stop the control plane before changing trust")?;
        if matches!(action, Action::Approve { .. }) {
            crate::credentials::worker(&dir.join("pki"))?;
        }
        Some(guard)
    } else {
        if matches!(action, Action::Request { .. }) {
            ensure!(!dir.try_exists()?, "worker directory already exists");
            crate::windows::create_private_dir(&dir)?;
            fs::write(dir.join("worker.name"), &name)?;
        }
        crate::private::validate_lab(&dir)?;
        ensure!(
            fs::read_to_string(dir.join("worker.name"))? == name,
            "worker directory mismatch"
        );
        None
    };
    let stop = dir.join("worker.stop");
    let lock = fs::File::options()
        .write(true)
        .create(true)
        .truncate(false)
        .open(dir.join("enrollment.lock"))?;
    if matches!(action, Action::Stop { .. }) {
        let pending = dir.join("worker.cleanup");
        if busy(&lock)? {
            let deadline = std::time::Instant::now() + std::time::Duration::from_secs(45);
            while busy(&lock)? {
                // A worker can still be starting and clearing an earlier stop.
                if !stop.try_exists()? {
                    match fs::File::create_new(&stop) {
                        Ok(_) => {}
                        Err(err) if err.kind() == std::io::ErrorKind::AlreadyExists => {}
                        Err(err) => return Err(err.into()),
                    }
                }
                ensure!(
                    std::time::Instant::now() < deadline,
                    "worker stop timed out. Check the original runtime and repeat worker stop {name}"
                );
                std::thread::sleep(std::time::Duration::from_millis(200));
            }
        } else if pending.try_exists()? {
            // Keep the lock until the adapter has checked the original key,
            // endpoint and inventory. This operation does not start a Node.
            supervise(&cmd)?;
            ensure!(
                cmd.arg("--cleanup").status()?.success(),
                "worker cleanup failed. Restore the original runtime and repeat worker stop {name}"
            );
        }
        ensure!(
            !pending.try_exists()?,
            "worker cleanup incomplete. Restore the original runtime and repeat worker stop {name}"
        );
        return Ok(());
    }
    lock.try_lock().context("worker is already running")?;
    match action {
        Action::Request { address, out, .. } => {
            cmd.args(["--enroll=request", "--peer-address", &address, "--out"])
                .arg(std::path::absolute(out)?);
        }
        Action::Approve {
            address,
            max_pods,
            listen,
            request,
            sha256,
            out,
            ..
        } => {
            if let Some(limit) = max_pods {
                cmd.arg(format!("--max-pods={limit}"));
            }
            cmd.args([
                "--enroll=approve",
                "--peer-address",
                &address,
                "--gateway",
                &listen,
                "--sha256",
                &sha256,
                "--file",
            ])
            .arg(std::path::absolute(request)?)
            .arg("--out")
            .arg(std::path::absolute(out)?);
        }
        Action::Join {
            approval, sha256, ..
        } => {
            cmd.args(["--enroll=join", "--sha256", &sha256, "--file"])
                .arg(std::path::absolute(approval)?);
        }
        Action::Revoke { .. } => {
            cmd.arg("--enroll=revoke");
        }
        Action::Run {
            engine,
            probe_concurrency,
            budget,
            worker,
            cri,
            ..
        } => {
            ensure!(budget.count() == 1, "use one worker per host");
            ensure!(
                dir.join("pki/identity.json").is_file(),
                "join this worker first"
            );
            if engine == Backend::Cri {
                cri.validate(&budget)?;
                cmd.args(cri.arguments()?);
            } else {
                ensure!(cri.empty(), "CRI options require --engine cri");
            }
            supervise(&cmd)?;
            cmd.args(budget.arguments())
                .args(worker.arguments(engine)?)
                .args(["--engine", engine.name()]);
            if let Some(limit) = probe_concurrency {
                cmd.arg(format!("--probe-concurrency={limit}"));
            }
            if stop.try_exists()? {
                fs::remove_file(stop)?;
            }
        }
        Action::Stop { .. } => unreachable!(),
    }
    let status = cmd.status();
    if request && !status.as_ref().is_ok_and(|s| s.success()) {
        drop(lock);
        // Only remove our own files in the new private request directory.
        for file in ["worker.key", "enrollment.lock", "worker.name"] {
            let path = dir.join(file);
            if path.try_exists()? {
                fs::remove_file(path)?;
            }
        }
        fs::remove_dir(&dir)?;
    }
    ensure!(status?.success(), "worker operation failed");
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn offline_stop_preserves_pending_cleanup_if_worker_is_missing() -> Result<()> {
        let root = tempfile::tempdir()?;
        let dir = root.path().join("peer");
        crate::windows::create_private_dir(&dir)?;
        fs::write(dir.join("worker.name"), "wk-lab")?;
        let stop = || {
            run(
                Action::Stop {
                    name: "wk-lab".into(),
                },
                Some(dir.clone()),
                None,
                root.path(),
            )
        };
        stop()?;
        let marker = dir.join("worker.cleanup");
        fs::write(&marker, "pending")?;
        assert!(stop().is_err());
        assert_eq!(fs::read_to_string(&marker)?, "pending");
        Ok(())
    }
}
