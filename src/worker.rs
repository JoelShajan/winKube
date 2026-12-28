use crate::{components::Component, lifecycle::Lab};
use anyhow::{Context, Result, ensure};
use std::{fs, path::Path, process::Command};

pub const COMPONENT: Component = Component {
    name: "winkube-worker",
    args: &[],
};

#[derive(Clone, Copy, PartialEq, clap::ValueEnum)]
pub enum Backend {
    Docker,
}

impl Backend {
    pub fn name(self) -> &'static str {
        match self {
            Self::Docker => "docker",
        }
    }
}

pub fn active(dir: &Path) -> Option<Backend> {
    match fs::read_to_string(dir.join("worker.session")).ok()?.trim() {
        "docker" => Some(Backend::Docker),
        _ => None,
    }
}

impl Lab {
    pub fn worker_command(&self, engine: Backend, mode: &str) -> Result<()> {
        let mut cmd = Command::new(self.bin.join("winkube-worker.exe"));
        if self.dir.is_dir() {
            cmd.current_dir(&self.dir);
        }
        if mode == "--check" {
            cmd.args(self.profile.node.arguments());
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

    pub fn cleanup_runtime(&self) -> Result<()> {
        if let Some(engine) = active(&self.dir) {
            self.worker_command(engine, "--cleanup")?;
            fs::remove_file(self.dir.join("worker.session"))?;
        }
        Ok(())
    }
}
