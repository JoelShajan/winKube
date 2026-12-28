//! Select the workload provider and retain the connection needed for cleanup.

use crate::{components::Component, lifecycle::Lab};
use anyhow::{Context, Result, ensure};
use std::{fs, path::Path, process::Command};

/// Worker executable. The selected backend supplies its arguments at startup.
pub const COMPONENT: Component = Component {
    name: "winkube-worker",
    args: &[],
};

/// Runtime selection shared by the CLI and the saved worker session.
#[derive(Clone, Copy, PartialEq, clap::ValueEnum)]
pub enum Backend {
    Docker,
    /// Connect to a CRI v1 runtime through the profile’s local Windows pipe.
    Cri,
}

impl Backend {
    /// Returns the stable identifier used by the worker and its session file.
    pub fn name(self) -> &'static str {
        match self {
            Self::Docker => "docker",
            Self::Cri => "cri",
        }
    }
}

/// Profile settings persisted separately from the active cleanup session.
#[derive(Debug, Clone, Default, serde::Serialize, serde::Deserialize, clap::Args)]
#[serde(deny_unknown_fields)]
pub struct CriConfig {
    /// Local CRI v1 runtime pipe (npipe://./pipe/NAME).
    #[arg(long)]
    cri_endpoint: Option<String>,
    /// Separate image service. Defaults to the runtime pipe.
    #[arg(long, requires = "cri_endpoint")]
    cri_image_endpoint: Option<String>,
    /// CRI runtime handler for new Pod sandboxes.
    #[arg(long, requires = "cri_endpoint")]
    cri_handler: Option<String>,
}

fn local_pipe(s: &str) -> bool {
    let Some(name) = s
        .strip_prefix("npipe://./pipe/")
        .or_else(|| s.strip_prefix("npipe:////./pipe/"))
    else {
        return false;
    };
    !name.is_empty()
        && name.len() <= 240
        && !name.starts_with('.')
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"._-".contains(&b))
}

impl CriConfig {
    /// Reports whether the profile omits all external runtime settings.
    pub fn empty(&self) -> bool {
        self.cri_endpoint.is_none()
            && self.cri_image_endpoint.is_none()
            && self.cri_handler.is_none()
    }

    /// Validates local endpoints and requires an explicit scheduling budget for CRI.
    pub fn validate(&self, budget: &crate::profile::NodeBudget) -> Result<()> {
        if self.empty() {
            return Ok(());
        }
        self.arguments()?;
        ensure!(
            budget.node_cpu_millis.is_some()
                && budget.node_memory_mib.is_some()
                && budget.max_pods.is_some(),
            "CRI needs explicit --node-cpu-millis, --node-memory-mib and --max-pods"
        );
        Ok(())
    }

    pub(crate) fn arguments(&self) -> Result<Vec<String>> {
        let endpoint = self
            .cri_endpoint
            .as_deref()
            .context("create a profile with --cri-endpoint before selecting cri")?;
        ensure!(
            local_pipe(endpoint),
            "expected npipe://./pipe/NAME for the local CRI runtime"
        );
        let mut args = vec![format!("--cri-endpoint={endpoint}")];
        if let Some(image) = &self.cri_image_endpoint {
            ensure!(
                local_pipe(image),
                "expected npipe://./pipe/NAME for the image service"
            );
            args.push(format!("--cri-image-endpoint={image}"));
        }
        if let Some(handler) = &self.cri_handler {
            ensure!(
                !handler.is_empty()
                    && handler.len() <= 128
                    && handler
                        .bytes()
                        .all(|b| b.is_ascii_alphanumeric() || b"._-".contains(&b)),
                "invalid CRI runtime handler"
            );
            args.push(format!("--cri-handler={handler}"));
        }
        Ok(args)
    }
}

/// Reads the last recorded provider. A session can outlive the worker if
/// runtime cleanup needs another attempt.
pub fn active(dir: &Path) -> Option<Backend> {
    match fs::read_to_string(dir.join("worker.session"))
        .ok()?
        .lines()
        .next()?
        .trim()
    {
        "docker" => Some(Backend::Docker),
        "cri" => Some(Backend::Cri),
        _ => None,
    }
}

impl Lab {
    /// Builds provider arguments and checks the selected node topology.
    pub fn runtime_arguments(&self, engine: Backend) -> Result<Vec<String>> {
        let mut args: Vec<_> = self.profile.node.arguments().collect();
        if engine == Backend::Cri {
            ensure!(
                self.profile.node.count() == 1,
                "external CRI supports one worker per profile"
            );
            args.extend(self.profile.cri.arguments()?);
        }
        Ok(args)
    }

    /// Records the original endpoint before starting the worker. Cleanup must
    /// reach that endpoint even after the profile changes.
    pub fn save_runtime(&self, engine: Backend) -> Result<()> {
        let mut session = engine.name().to_owned();
        if engine == Backend::Cri {
            session.push('\n');
            session.push_str(&serde_json::to_string(&self.profile.cri)?);
        }
        let tmp = self.dir.join("worker.session.tmp");
        fs::write(&tmp, session)?;
        fs::rename(tmp, self.dir.join("worker.session"))?;
        Ok(())
    }

    /// Runs a short-lived worker operation. Cleanup reads the recorded session
    /// instead of resolving the current profile again.
    pub fn worker_command(&self, engine: Backend, mode: &str) -> Result<()> {
        let mut cmd = Command::new(self.bin.join("winkube-worker.exe"));
        if self.dir.is_dir() {
            cmd.current_dir(&self.dir);
        }
        if mode == "--cleanup" && engine == Backend::Cri {
            let session = fs::read_to_string(self.dir.join("worker.session"))?;
            let saved: CriConfig = serde_json::from_str(
                session
                    .lines()
                    .nth(1)
                    .context("missing saved runtime endpoint")?,
            )?;
            cmd.args(saved.arguments()?);
        } else if mode == "--check" || engine == Backend::Cri {
            cmd.args(self.runtime_arguments(engine)?);
        }
        let result = cmd
            .args(["--engine", engine.name(), mode])
            .output()
            .context("start winkube-worker.exe")?;
        ensure!(
            result.status.success(),
            "{} worker: {}",
            engine.name(),
            String::from_utf8_lossy(&result.stderr)
        );
        if mode == "--capabilities" {
            print!("{}", String::from_utf8(result.stdout)?);
        }
        Ok(())
    }

    /// Reports scheduler reservations for one node or the complete lab.
    pub fn resources(&self, json: bool, node: Option<&str>) -> Result<()> {
        ensure!(
            self.running()? && self.ready() && active(&self.dir).is_some(),
            "start the cluster with a worker to view resources"
        );
        let mut cmd = Command::new(self.bin.join("winkube-worker.exe"));
        cmd.current_dir(&self.dir)
            .arg("--resources")
            .arg(format!("--nodes={}", self.profile.node.count()))
            .arg(format!("--api={}", self.profile.endpoint()))
            .env("NO_PROXY", "127.0.0.1,localhost");
        if let Some(name) = node {
            crate::nodes::validate_name(self.profile.node.count(), name)?;
            cmd.arg(format!("--node={name}"));
        }
        if json {
            cmd.arg("--json");
        }
        ensure!(
            cmd.status().context("read worker resources")?.success(),
            "could not read node resources"
        );
        Ok(())
    }

    /// Clears the session only after the provider removes its owned workloads.
    pub fn cleanup_runtime(&self) -> Result<()> {
        if let Some(engine) = active(&self.dir) {
            self.worker_command(engine, "--cleanup")?;
            fs::remove_file(self.dir.join("worker.session"))?;
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn accepts_only_local_named_pipe_uris() {
        for good in [
            "npipe://./pipe/containerd-containerd",
            "npipe:////./pipe/winelf_1",
        ] {
            assert!(local_pipe(good))
        }
        for bad in [
            "tcp://localhost:1234",
            "npipe://host/pipe/test",
            "npipe://./pipe/../x",
            "npipe://./pipe/",
            "npipe://./pipe/a?token=test",
            "npipe://./pipe/..",
        ] {
            assert!(!local_pipe(bad))
        }
    }
}
