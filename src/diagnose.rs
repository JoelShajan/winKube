//! Diagnostics are an allowlist. Never include arbitrary API values, command
//! output, local paths, application logs or error text in the report.
use crate::{components, lifecycle::Lab, worker};
use anyhow::{Context, Result};
use serde_json::{Value, json};
use std::{
    collections::BTreeMap,
    fs::File,
    io::{self, Write},
    path::Path,
};

fn known_reason(reason: &str) -> &'static str {
    const KNOWN: &[&str] = &[
        "FailedScheduling",
        "FailedAdmission",
        "FailedPrecondition",
        "Scheduled",
        "FailedMount",
        "Unhealthy",
        "BackOff",
        "Killing",
        "Pulled",
        "Pulling",
        "Created",
        "Started",
        "Failed",
        "UnsupportedSpec",
        "ImagePullBackOff",
        "ErrImagePull",
        "ErrImageNeverPull",
        "CreateContainerConfigError",
        "CreateContainerError",
        "RunContainerError",
        "CrashLoopBackOff",
        "ContainerCreating",
        "PodInitializing",
        "OOMKilled",
        "Completed",
        "Error",
        "Evicted",
        "TaintManagerEviction",
        "LogArchiveFailed",
    ];
    KNOWN
        .iter()
        .copied()
        .find(|s| *s == reason)
        .unwrap_or("Other")
}

fn summarize(kind: &str, list: &Value) -> Option<Value> {
    let items = list["items"].as_array()?;
    let mut counts = BTreeMap::<&str, u64>::new();
    let mut increment = |s: &'static str, n: u64| {
        let v = counts.entry(s).or_default();
        *v = v.saturating_add(n);
    };
    for item in items {
        let status = &item["status"];
        match kind {
            "pods" => {
                let phase = match status["phase"].as_str() {
                    Some("Running") => "Running",
                    Some("Pending") => "Pending",
                    Some("Succeeded") => "Succeeded",
                    Some("Failed") => "Failed",
                    _ => "Unknown",
                };
                increment(phase, 1);
                for group in ["initContainerStatuses", "containerStatuses"] {
                    for c in status[group].as_array().into_iter().flatten() {
                        increment("restarts", c["restartCount"].as_u64().unwrap_or(0));
                        for state in ["waiting", "terminated"] {
                            if let Some(reason) = c["state"][state]["reason"].as_str() {
                                increment(known_reason(reason), 1)
                            }
                        }
                    }
                }
            }
            "events" => {
                if item["type"] == "Warning" {
                    increment(
                        known_reason(item["reason"].as_str().unwrap_or("")),
                        item["count"].as_u64().unwrap_or(1),
                    );
                }
            }
            "nodes" => {
                let ready = status["conditions"]
                    .as_array()
                    .into_iter()
                    .flatten()
                    .any(|c| c["type"] == "Ready" && c["status"] == "True");
                increment(if ready { "Ready" } else { "NotReady" }, 1);
            }
            _ => return None,
        }
    }
    Some(json!({"objects":items.len(),"counts":counts}))
}

fn snapshot(lab: &Lab, kind: &str) -> Option<Value> {
    let result = lab
        .client()
        .args([
            "--request-timeout=5s",
            "get",
            kind,
            "--all-namespaces",
            "-o",
            "json",
        ])
        .output()
        .ok()?;
    if !result.status.success() {
        return None;
    }
    summarize(kind, &serde_json::from_slice(&result.stdout).ok()?)
}

fn report(lab: &Lab) -> Value {
    let running = lab.running().ok();
    let ready = running == Some(true) && lab.ready();
    let mut components = json!({});
    for name in components::ALL
        .iter()
        .map(|c| c.name)
        .chain(["supervisor", worker::COMPONENT.name])
    {
        let bytes = lab
            .dir
            .join(format!("{name}.log"))
            .metadata()
            .ok()
            .map(|m| m.len());
        let executable = if name == "supervisor" {
            "winkube"
        } else {
            name
        };
        let installed = lab.bin.join(format!("{executable}.exe")).is_file();
        components[name] = json!({"logBytes":bytes,"installed":installed});
    }
    let mut result = json!({
        "version":env!("CARGO_PKG_VERSION"),"running":running,"apiReady":ready,
        "provider":worker::active(&lab.dir).ok().flatten().map(|b|b.name()),"auditConfigured":lab.profile.audit,
        "logMiB":lab.profile.log_mib,"components":components
    });
    for kind in ["nodes", "pods", "events"] {
        result[kind] = if ready {
            snapshot(lab, kind).unwrap_or(Value::Null)
        } else {
            Value::Null
        };
    }
    result
}

/// Writes a sanitized snapshot to the requested file or standard output.
pub fn run(lab: &Lab, path: Option<&Path>) -> Result<()> {
    let mut data = serde_json::to_vec_pretty(&report(lab))?;
    data.push(b'\n');
    if let Some(path) = path {
        let mut out = File::create_new(path).context("create diagnostic report in a new file")?;
        out.write_all(&data)?;
        out.sync_all()?;
    } else {
        io::stdout().lock().write_all(&data)?
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn omit_untrusted_fields_and_unknown_reasons() {
        let data = json!({"items":[{"metadata":{"name":"private-value"},"spec":{"args":["private-value"]},
            "type":"Warning","reason":"private-value","message":"private-value",
            "status":{"phase":"private-value","containerStatuses":[{"restartCount":2,"state":{"waiting":{"reason":"CrashLoopBackOff","message":"private-value"}}}]}}]});
        for kind in ["nodes", "pods", "events"] {
            let value = summarize(kind, &data).unwrap();
            assert!(!value.to_string().contains("private-value"));
        }
        let pods = summarize("pods", &data).unwrap();
        assert_eq!(pods["counts"]["CrashLoopBackOff"], 1);
        assert_eq!(pods["counts"]["restarts"], 2);
        assert_eq!(summarize("events", &data).unwrap()["counts"]["Other"], 1);
    }
}
