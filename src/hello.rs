//! The CLI submits a regular example manifest. Only the worker controls containers.
use crate::{lifecycle::Lab, worker};
use anyhow::{Context, Result, bail, ensure};
use serde_json::Value;
use std::{
    io::Write,
    process::Stdio,
    thread::sleep,
    time::{Duration, Instant},
};

fn kubectl(lab: &Lab, args: &[&str], input: Option<Value>) -> Result<String> {
    let mut child = lab
        .client()
        .args(["--request-timeout=10s", "--namespace=default"])
        .args(args)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()?;
    if let Some(obj) = input {
        child
            .stdin
            .take()
            .context("kubectl stdin")?
            .write_all(&serde_json::to_vec(&obj)?)?;
    }
    let out = child.wait_with_output()?;
    ensure!(
        out.status.success(),
        "kubectl {}: {}",
        args[0],
        String::from_utf8_lossy(&out.stderr)
    );
    Ok(String::from_utf8(out.stdout)?)
}

/// Submits the example Pod with kubectl and checks its completion status.
pub fn run(lab: &Lab, engine: Option<worker::Backend>) -> Result<()> {
    let active = worker::active(&lab.dir)?;
    ensure!(
        lab.running()? && active.is_some() && (engine.is_none() || engine == active),
        "start the selected worker with winkube up --engine docker or --engine cri"
    );
    let sample = serde_json::from_str(include_str!("../docs/examples/hello.json"))?;
    let created: Value = serde_json::from_str(&kubectl(
        lab,
        &["create", "-f", "-", "-o", "json"],
        Some(sample),
    )?)?;
    let pod = format!(
        "pod/{}",
        created["metadata"]["name"]
            .as_str()
            .context("missing Pod name")?
    );
    let result = (|| -> Result<()> {
        let until = Instant::now() + Duration::from_secs(180);
        loop {
            let obj: Value =
                serde_json::from_str(&kubectl(lab, &["get", &pod, "-o", "json"], None)?)?;
            ensure!(
                obj["metadata"]["uid"] == created["metadata"]["uid"],
                "Pod was replaced"
            );
            match obj["status"]["phase"].as_str() {
                Some("Succeeded") => {
                    let status = &obj["status"]["containerStatuses"][0];
                    ensure!(
                        status["state"]["terminated"]["exitCode"] == 0,
                        "unexpected exit status"
                    );
                    let output = kubectl(lab, &["logs", &pod], None)?;
                    println!(
                        "{}\n{pod} Succeeded (exit 0)\n{}",
                        status["containerID"]
                            .as_str()
                            .context("missing container ID")?,
                        output.trim()
                    );
                    return Ok(());
                }
                Some("Failed") => bail!("{pod} failed. Check the worker log."),
                _ => ensure!(
                    Instant::now() < until,
                    "{pod} timed out. Check the worker log."
                ),
            }
            sleep(Duration::from_millis(500));
        }
    })();
    kubectl(
        lab,
        &["delete", &pod, "--ignore-not-found", "--timeout=10s"],
        None,
    )?;
    result
}
