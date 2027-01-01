//! User-directed lifecycle commands use stock kubectl and its eviction API.
use crate::{lifecycle::Lab, worker};
use anyhow::{Context, Result, ensure};
use clap::Subcommand;

#[derive(Subcommand)]
pub enum Action {
    /// Install this Linux worker's credentials and systemd units over pinned SSH.
    Join { name: String },
    /// Withdraw this Linux node's API access while the cluster is stopped.
    Revoke { name: String },
    /// Show node conditions, addresses and versions.
    List,
    /// Prevent new scheduler placements.
    Cordon { name: String },
    /// Allow scheduling on a running node.
    Uncordon { name: String },
    /// Cordon and evict eligible Pods using the Kubernetes eviction API.
    Drain { name: String },
    /// Drain a node and suspend its workload processing until start.
    Stop { name: String },
    /// Resume a stopped node and allow scheduling.
    Start { name: String },
}

/// Maps a one-based worker index to its stable Kubernetes Node name.
pub fn name(index: u32) -> String {
    if index == 1 {
        "winkube-local".into()
    } else {
        format!("winkube-local-{index}")
    }
}

/// Checks that the requested Node belongs to the configured lab.
pub fn validate_name(count: u32, target: &str) -> Result<()> {
    ensure!(
        target == "winkube-local"
            || target
                .strip_prefix("winkube-local-")
                .and_then(|s| s.parse::<u32>().ok())
                .is_some_and(|index| index >= 2 && index <= count && name(index) == target),
        "unknown worker. Run winkube node list"
    );
    Ok(())
}

fn kubectl(lab: &Lab, args: &[&str]) -> Result<()> {
    let status = lab.client().args(args).status().context("start kubectl")?;
    ensure!(
        status.success(),
        "node operation failed. Check winkube node list before retrying"
    );
    Ok(())
}

/// Applies a node lifecycle operation to the selected lab.
pub fn run(lab: &Lab, action: Action) -> Result<()> {
    let external = lab.profile.linux.as_ref();
    match &action {
        Action::Join { name } => return crate::linux::join(lab, name),
        Action::Revoke { name } => return crate::linux::revoke(lab, name),
        _ => {}
    }
    ensure!(
        lab.running()?
            && lab.ready()
            && (external.is_some() || worker::active(&lab.dir)?.is_some()),
        "start a cluster with a worker first"
    );
    let target = match &action {
        Action::Join { .. } | Action::Revoke { .. } => unreachable!(),
        Action::List if external.is_some() => return kubectl(lab, &["get", "nodes", "-o", "wide"]),
        Action::List => {
            return kubectl(
                lab,
                &[
                    "get",
                    "nodes",
                    "-l",
                    "winkube.local/worker=http",
                    "-o",
                    "wide",
                ],
            );
        }
        Action::Cordon { name }
        | Action::Uncordon { name }
        | Action::Drain { name }
        | Action::Stop { name }
        | Action::Start { name } => name.as_str(),
    };
    if let Some(plan) = external {
        plan.node(target)?;
        return match action {
            Action::Cordon { .. } => kubectl(lab, &["cordon", target]),
            Action::Uncordon { .. } => kubectl(lab, &["uncordon", target]),
            Action::Drain { .. } => kubectl(lab, &["drain", target]),
            _ => anyhow::bail!("manage the external kubelet with systemctl on Linux"),
        };
    }
    validate_name(lab.profile.node.count(), target)?;
    let _lock = lab.lock_command()?;
    let response = lab
        .client()
        .args(["get", "node", target, "-o", "json", "--request-timeout=5s"])
        .output()?;
    ensure!(
        response.status.success(),
        "could not read the selected node"
    );
    let node: serde_json::Value = serde_json::from_slice(&response.stdout)?;
    ensure!(
        node["metadata"]["labels"]["winkube.local/worker"] == "http",
        "node is not managed by winKube"
    );
    let marker = lab.dir.join(format!("{target}.stopped"));
    let stopped = marker.try_exists()?;
    let drain = || kubectl(lab, &["drain", target, "--timeout=60s"]);
    match action {
        Action::Cordon { .. } => kubectl(lab, &["cordon", target]),
        Action::Uncordon { .. } => {
            ensure!(!stopped, "use node start to resume this worker");
            kubectl(lab, &["uncordon", target])
        }
        Action::Drain { .. } => drain(),
        Action::Stop { .. } => {
            if !stopped {
                drain()?;
                // Persist only an acknowledged drain. Never force unmanaged Pods off a node.
                std::fs::File::create_new(&marker)?.sync_all()?;
            }
            kubectl(
                lab,
                &[
                    "wait",
                    "node",
                    target,
                    "--for=jsonpath={.status.conditions[?(@.type==\"Ready\")].reason}=Maintenance",
                    "--timeout=30s",
                ],
            )
        }
        Action::Start { .. } => {
            if stopped {
                std::fs::remove_file(&marker)?;
            }
            kubectl(
                lab,
                &[
                    "wait",
                    "node",
                    target,
                    "--for=condition=Ready",
                    "--timeout=30s",
                ],
            )?;
            kubectl(lab, &["uncordon", target])
        }
        Action::List | Action::Join { .. } | Action::Revoke { .. } => unreachable!(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn target_must_be_a_configured_worker() {
        for bad in [
            "winkube-local-1",
            "winkube-local-0",
            "winkube-local-3",
            "--all",
            "other",
        ] {
            assert!(validate_name(2, bad).is_err());
        }
        assert!(validate_name(2, "winkube-local").is_ok());
        assert!(validate_name(2, "winkube-local-2").is_ok());
    }
}
