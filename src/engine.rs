//! Only the fixed demonstration image is executable. Never pass a Pod command,
//! host mount or arbitrary runtime argument to a local engine.
use anyhow::{Context, Result, ensure};
use serde_json::Value;
use std::process::{Command, Stdio};

pub const IMAGE: &str = "docker.io/library/hello-world@sha256:8c1bdbe92e92a6c632bd8ece95b3547a40c7607df1e44fd91f649a030a4abdd1";

#[derive(Clone, Copy, clap::ValueEnum)]
pub enum Engine {
    Docker,
    Podman,
}

impl Engine {
    pub fn name(self) -> &'static str {
        match self {
            Self::Docker => "docker",
            Self::Podman => "podman",
        }
    }

    fn command(self, args: &[&str]) -> Result<String> {
        let out = Command::new(format!("{}.exe", self.name()))
            .args(args)
            .stdin(Stdio::null())
            .output()
            .with_context(|| {
                format!(
                    "start {}. Install the CLI and start its Linux engine",
                    self.name()
                )
            })?;
        ensure!(
            out.status.success(),
            "{} {} failed: {}",
            self.name(),
            args[0],
            String::from_utf8_lossy(&out.stderr)
        );
        Ok(String::from_utf8(out.stdout)?)
    }

    pub fn prepare(self) -> Result<()> {
        if self.command(&["image", "inspect", IMAGE]).is_err() {
            self.command(&["pull", "--platform", "linux/amd64", IMAGE])?;
        }
        let info: Value = serde_json::from_str(&self.command(&["image", "inspect", IMAGE])?)?;
        ensure!(
            info[0]["Os"] == "linux" && info[0]["Architecture"] == "amd64",
            "expected a Linux x64 image"
        );
        Ok(())
    }

    pub fn execute(self, uid: &str) -> Result<Completion> {
        let result = self.command(&[
            "create",
            "--platform",
            "linux/amd64",
            "--network",
            "none",
            "--read-only",
            "--cap-drop",
            "ALL",
            "--security-opt",
            "no-new-privileges",
            "--user",
            "65534:65534",
            "--memory",
            "64m",
            "--cpus",
            "1",
            "--label",
            &format!("winkube.pod={uid}"),
            IMAGE,
        ])?;
        let id = result.trim();
        ensure!(
            id.len() == 64 && id.bytes().all(|b| b.is_ascii_hexdigit()),
            "engine returned an invalid container ID"
        );
        let completion = (|| {
            let stdout = self.command(&["start", "--attach", id])?;
            let inspect: Value =
                serde_json::from_str(&self.command(&["container", "inspect", id])?)?;
            let state = &inspect[0]["State"];
            ensure!(
                state["Status"] == "exited" && state["ExitCode"] == 0,
                "container failed: {state}"
            );
            ensure!(
                stdout.contains("Hello from Docker!"),
                "no greeting in the container output"
            );
            Ok(Completion {
                id: format!("{}://{id}", self.name()),
                image_id: inspect[0]["Image"]
                    .as_str()
                    .context("missing image ID")?
                    .to_owned(),
                started: state["StartedAt"]
                    .as_str()
                    .context("missing start time")?
                    .to_owned(),
                finished: state["FinishedAt"]
                    .as_str()
                    .context("missing finish time")?
                    .to_owned(),
                stdout,
            })
        })();
        self.command(&["rm", "--force", id])
            .context("remove the demonstration container")?;
        completion
    }
}

pub struct Completion {
    pub id: String,
    pub image_id: String,
    pub started: String,
    pub finished: String,
    pub stdout: String,
}
