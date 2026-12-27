//! A single-use worker for an explicit, immutable Hello World workload.
//! Use the bundled client so the Windows control plane retains scheduling authority.
use crate::{
    engine::{Engine, IMAGE},
    lifecycle::Lab,
};
use anyhow::{Context, Result, bail, ensure};
use serde_json::{Value, json};
use std::{
    io::Write,
    process::Stdio,
    thread::sleep,
    time::{Duration, Instant},
};

const SELECTOR: &str = "winkube.local/hello";

fn pod(node: &str) -> Value {
    json!({
        "apiVersion":"v1","kind":"Pod","metadata":{"generateName":"hello-","namespace":"default"},
        "spec":{
            "restartPolicy":"Never","automountServiceAccountToken":false,"enableServiceLinks":false,
            "nodeSelector":{(SELECTOR):node},
            "tolerations":[{"key":SELECTOR,"operator":"Equal","value":node,"effect":"NoSchedule"}],
            "containers":[{
                "name":"hello","image":IMAGE,"imagePullPolicy":"IfNotPresent",
                "resources":{"limits":{"memory":"64Mi","cpu":"1"}},
                "securityContext":{"runAsUser":65534,"runAsGroup":65534,"runAsNonRoot":true,
                    "allowPrivilegeEscalation":false,"readOnlyRootFilesystem":true,"capabilities":{"drop":["ALL"]}}
            }]
        }
    })
}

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

fn status(lab: &Lab, resource: &str, body: Value) -> Result<Value> {
    let out = kubectl(
        lab,
        &[
            "patch",
            resource,
            "--subresource=status",
            "--type=merge",
            "-p",
            &body.to_string(),
            "-o",
            "json",
        ],
        None,
    )?;
    Ok(serde_json::from_str(&out)?)
}

fn verify_binding(actual: &Value, admitted: &Value, node: &str) -> Result<()> {
    let spec = &actual["spec"];
    let c = &spec["containers"][0];
    ensure!(
        actual["metadata"]["uid"] == admitted["metadata"]["uid"]
            && actual["metadata"]["deletionTimestamp"].is_null(),
        "Pod was deleted or replaced"
    );
    ensure!(
        spec["nodeName"] == node
            && actual["status"]["conditions"]
                .as_array()
                .is_some_and(|conditions| conditions
                    .iter()
                    .any(|c| c["type"] == "PodScheduled" && c["status"] == "True")),
        "missing scheduler binding"
    );
    ensure!(
        spec["containers"].as_array().is_some_and(|a| a.len() == 1)
            && c["name"] == "hello"
            && c["image"] == IMAGE
            && c["command"].is_null()
            && c["args"].is_null()
            && c["env"].is_null()
            && c["envFrom"].is_null()
            && c["volumeMounts"].is_null()
            && spec["automountServiceAccountToken"] == false
            && spec["nodeSelector"][SELECTOR] == node
            && spec["restartPolicy"] == "Never"
            && c["securityContext"]["allowPrivilegeEscalation"] == false
            && c["securityContext"]["readOnlyRootFilesystem"] == true
            && spec["initContainers"].is_null()
            && spec["volumes"].is_null(),
        "unsupported change to the Hello World Pod"
    );
    Ok(())
}

fn wait_for_assignment(lab: &Lab, resource: &str, admitted: &Value, node: &str) -> Result<()> {
    let until = Instant::now() + Duration::from_secs(35);
    while Instant::now() < until {
        let actual: Value =
            serde_json::from_str(&kubectl(lab, &["get", resource, "-o", "json"], None)?)?;
        if actual["spec"]["nodeName"].is_string() {
            return verify_binding(&actual, admitted, node);
        }
        sleep(Duration::from_millis(400));
    }
    bail!("the scheduler did not bind {resource} to {node}")
}

fn run_pod(lab: &Lab, engine: Engine, node: &str) -> Result<()> {
    let created = kubectl(lab, &["create", "-f", "-", "-o", "json"], Some(pod(node)))?;
    let admitted: Value = serde_json::from_str(&created)?;
    let resource = format!(
        "pod/{}",
        admitted["metadata"]["name"]
            .as_str()
            .context("missing Pod name")?
    );
    let uid = admitted["metadata"]["uid"]
        .as_str()
        .context("missing Pod UID")?;
    let outcome = (|| -> Result<()> {
        wait_for_assignment(lab, &resource, &admitted, node)?;
        println!("Scheduled {resource} on {node}.");
        let done = engine.execute(uid)?;
        let observed = status(
            lab,
            &resource,
            json!({"metadata":{"uid":uid},"status":{
                "phase":"Succeeded","containerStatuses":[{
                    "name":"hello","ready":false,"restartCount":0,"image":IMAGE,"imageID":done.image_id,
                    "containerID":done.id,"state":{"terminated":{"exitCode":0,"reason":"Completed",
                        "startedAt":done.started,"finishedAt":done.finished,"containerID":done.id}}
                }]
            }}),
        )?;
        ensure!(
            observed["status"]["phase"] == "Succeeded"
                && observed["status"]["containerStatuses"][0]["containerID"] == done.id,
            "API did not record completion"
        );
        println!(
            "{}\n{resource} Succeeded (exit 0)\n{}",
            done.id,
            done.stdout.trim()
        );
        Ok(())
    })();
    if outcome.is_err() {
        let _ = status(
            lab,
            &resource,
            json!({"metadata":{"uid":uid},"status":{"phase":"Failed","reason":"HelloFailed"}}),
        );
    }
    kubectl(
        lab,
        &[
            "delete",
            &resource,
            "--force",
            "--grace-period=0",
            "--ignore-not-found",
            "--wait=false",
        ],
        None,
    )?;
    outcome
}

pub fn run(lab: &Lab, engine: Engine) -> Result<()> {
    ensure!(
        lab.running()? && lab.ready(),
        "start the cluster with winkube up"
    );
    let _session = lab.lock_command()?;
    ensure!(lab.running()?, "cluster stopped");
    engine.prepare()?;
    // A pull can be slow. Verify the local service is still ours before registration.
    ensure!(
        lab.running()? && lab.ready(),
        "cluster unavailable after image preparation"
    );
    let node = format!(
        "hello-{}",
        time::OffsetDateTime::now_utc().unix_timestamp_nanos()
    );
    let manifest = json!({"apiVersion":"v1","kind":"Node",
        "metadata":{"name":node,"labels":{(SELECTOR):node,"kubernetes.io/os":"linux","kubernetes.io/arch":"amd64"}},
        "spec":{"taints":[{"key":SELECTOR,"value":node,"effect":"NoSchedule"}]}
    });
    kubectl(lab, &["create", "-f", "-"], Some(manifest))?;
    let resource = format!("node/{node}");
    let outcome = (|| -> Result<()> {
        let limits = json!({"cpu":"1","memory":"64Mi","pods":"1"});
        status(
            lab,
            &resource,
            json!({"status":{"capacity":limits,"allocatable":limits,
            "conditions":[{"type":"Ready","status":"True","reason":"HelloWorkerReady"}]}}),
        )?;
        run_pod(lab, engine, &node)
    })();
    kubectl(
        lab,
        &["delete", &resource, "--ignore-not-found", "--wait=false"],
        None,
    )?;
    outcome
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn require_scheduler_and_reject_substitutions() {
        let mut p = pod("local");
        p["metadata"]["uid"] = json!("demo");
        let original = p.clone();
        assert!(verify_binding(&p, &original, "local").is_err());
        p["spec"]["nodeName"] = json!("local");
        p["status"] = json!({"conditions":[{"type":"PodScheduled","status":"True"}]});
        assert!(verify_binding(&p, &original, "local").is_ok());
        let mut altered = p.clone();
        altered["spec"]["containers"][0]["command"] = json!(["sh"]);
        assert!(verify_binding(&altered, &original, "local").is_err());
        p["spec"]["containers"][0]["image"] = json!("other");
        assert!(verify_binding(&p, &original, "local").is_err());
    }
}
