//! The supervisor owns registration. The worker receives no APIService
//! privileges and accepts only the cluster's dedicated proxy certificate.
use crate::readiness::Probe;
use anyhow::{Context, Result, ensure};
use base64::{Engine, engine::general_purpose::STANDARD};
use serde_json::{Value, json};
use std::{fs, path::Path};

const SERVICES: &str = "/api/v1/namespaces/kube-system/services";
const APIS: &str = "/apis/apiregistration.k8s.io/v1/apiservices";
const NAME: &str = "winkube-metrics";
const OWNER: &str = "winkube.local/metrics";

fn metadata(name: &str) -> Value {
    json!({"name":name,"labels":{(OWNER):"true"}})
}

fn service() -> Value {
    json!({
        "apiVersion":"v1","kind":"Service","metadata":metadata(NAME),
        "spec":{"type":"ExternalName","externalName":"localhost"}
    })
}

fn registration(version: &str, priority: u32, port: u16, ca: &str) -> Value {
    json!({
        "apiVersion":"apiregistration.k8s.io/v1","kind":"APIService",
        "metadata":metadata(&format!("{version}.metrics.k8s.io")),
        "spec":{"group":"metrics.k8s.io","version":version,"groupPriorityMinimum":100,
            "versionPriority":priority,"caBundle":ca,
            "service":{"namespace":"kube-system","name":NAME,"port":port}}
    })
}

impl Probe {
    /// Reconciles metrics API registration with the worker’s current listener.
    /// A missing port disables registration. A conflict returns false so
    /// the next readiness pass rechecks ownership and the resource version.
    pub fn metrics(&self, dir: &Path, port: Option<u16>) -> Result<bool> {
        let sync = |collection: &str, desired: Value, enabled: bool| {
            sync_metrics_object(collection, desired, enabled, |verb, path, body, read| {
                self.request(verb, path, body, read)
            })
        };
        let versions = [("v1", 100), ("v1beta1", 90)];
        if let Some(port) = port {
            let ca = STANDARD.encode(fs::read(dir.join("pki/metrics/ca.crt"))?);
            if !sync(SERVICES, service(), true)? {
                return Ok(false);
            }
            for (version, priority) in versions {
                if !sync(APIS, registration(version, priority, port, &ca), true)? {
                    return Ok(false);
                }
            }
        } else if dir.join("pki/metrics").is_dir() {
            // Reopening a worker lab in control-plane-only mode must not
            // leave discovery pointing at an expired loopback listener.
            for (version, priority) in versions {
                if !sync(APIS, registration(version, priority, 0, ""), false)? {
                    return Ok(false);
                }
            }
            return sync(SERVICES, service(), false);
        }
        Ok(true)
    }
}

fn sync_metrics_object(
    collection: &str,
    mut desired: Value,
    enabled: bool,
    mut request: impl FnMut(&str, &str, &str, bool) -> Result<(u16, Value)>,
) -> Result<bool> {
    let name = desired["metadata"]["name"]
        .as_str()
        .context("missing metrics name")?
        .to_owned();
    let path = format!("{collection}/{name}");
    let (status, old) = request("GET", &path, "", true)?;
    if status == 404 {
        if !enabled {
            return Ok(true);
        }
        let (code, _) = request("POST", collection, &desired.to_string(), false)?;
        if code == 409 {
            return Ok(false);
        }
        ensure!(code == 201, "could not create {name} (HTTP {code})");
        return Ok(true);
    }
    ensure!(status == 200, "could not inspect {name} (HTTP {status})");
    if old["metadata"]["labels"][OWNER] != "true" {
        ensure!(
            !enabled,
            "{name} is already managed by another installation"
        );
        return Ok(true);
    }
    let rv = old["metadata"]["resourceVersion"]
        .as_str()
        .context("missing metrics resource version")?;
    if enabled {
        if collection == SERVICES {
            ensure!(
                old["spec"]["type"] == "ExternalName" && old["spec"]["externalName"] == "localhost",
                "unexpected metrics service target"
            );
            return Ok(true);
        }
        // An earlier pass may already have registered this version.
        // Do not race the APIService status controller on a no-op write.
        if old["spec"] == desired["spec"] {
            return Ok(true);
        }
        desired["metadata"]["resourceVersion"] = json!(rv);
        let (code, _) = request("PUT", &path, &desired.to_string(), false)?;
        if code == 409 {
            return Ok(false);
        }
        ensure!(code == 200, "could not update {name} (HTTP {code})");
    } else {
        let options = json!({"apiVersion":"v1","kind":"DeleteOptions","preconditions":{"uid":old["metadata"]["uid"],"resourceVersion":rv}});
        let (code, _) = request("DELETE", &path, &options.to_string(), false)?;
        if code == 409 {
            return Ok(false);
        }
        ensure!(
            matches!(code, 200 | 202 | 404),
            "could not unregister {name} (HTTP {code})"
        );
    }
    Ok(true)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn registration_rechecks_conflicts_and_ownership() -> Result<()> {
        let desired = registration("v1", 100, 12345, "ca");
        let mut current = registration("v1", 100, 12346, "ca");
        current["metadata"]["uid"] = json!("original");
        for (revision, code) in [("first", 409), ("next", 200)] {
            current["metadata"]["resourceVersion"] = json!(revision);
            let mut put = false;
            let ready = sync_metrics_object(APIS, desired.clone(), true, |verb, _, body, _| {
                if verb == "GET" {
                    return Ok((200, current.clone()));
                }
                assert_eq!(verb, "PUT");
                assert_eq!(
                    serde_json::from_str::<Value>(body)?["metadata"]["resourceVersion"],
                    revision
                );
                put = true;
                Ok((code, Value::Null))
            })?;
            assert!(put);
            assert_eq!(ready, code == 200);
        }
        assert!(!sync_metrics_object(
            APIS,
            desired.clone(),
            false,
            |verb, _, body, _| {
                if verb == "GET" {
                    return Ok((200, current.clone()));
                }
                assert_eq!(verb, "DELETE");
                assert_eq!(
                    serde_json::from_str::<Value>(body)?["preconditions"]["uid"],
                    "original"
                );
                Ok((409, Value::Null))
            }
        )?);
        current["metadata"]["labels"] = json!({});
        assert!(
            sync_metrics_object(APIS, desired, true, |verb, _, _, _| {
                assert_eq!(verb, "GET");
                Ok((200, current.clone()))
            })
            .is_err()
        );
        Ok(())
    }

    #[test]
    fn registration_handles_concurrent_create() -> Result<()> {
        assert!(!sync_metrics_object(
            SERVICES,
            service(),
            true,
            |verb, _, _, _| {
                match verb {
                    "GET" => Ok((404, Value::Null)),
                    "POST" => Ok((409, Value::Null)),
                    _ => panic!("unexpected call"),
                }
            }
        )?);
        Ok(())
    }

    #[test]
    fn metrics_are_local_and_verified() {
        let api = registration("v1beta1", 90, 12345, "test-ca");
        assert_eq!(api["spec"]["service"]["port"], 12345);
        assert_eq!(api["spec"]["caBundle"], "test-ca");
        assert_eq!(api["metadata"]["labels"][OWNER], "true");
        assert!(api["spec"]["insecureSkipTLSVerify"].is_null());
        assert_eq!(service()["spec"]["externalName"], "localhost");
    }
}
