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
    /// A missing port disables registration.
    pub fn metrics(&self, dir: &Path, port: Option<u16>) -> Result<()> {
        let versions = [("v1", 100), ("v1beta1", 90)];
        if let Some(port) = port {
            let ca = STANDARD.encode(fs::read(dir.join("pki/metrics/ca.crt"))?);
            self.sync_metrics_object(SERVICES, service(), true)?;
            for (version, priority) in versions {
                self.sync_metrics_object(APIS, registration(version, priority, port, &ca), true)?;
            }
        } else if dir.join("pki/metrics").is_dir() {
            // Reopening a worker lab in control-plane-only mode must not
            // leave discovery pointing at an expired loopback listener.
            for (version, priority) in versions {
                self.sync_metrics_object(APIS, registration(version, priority, 0, ""), false)?;
            }
            self.sync_metrics_object(SERVICES, service(), false)?;
        }
        Ok(())
    }

    fn sync_metrics_object(
        &self,
        collection: &str,
        mut desired: Value,
        enabled: bool,
    ) -> Result<()> {
        let name = desired["metadata"]["name"]
            .as_str()
            .context("missing metrics name")?
            .to_owned();
        let path = format!("{collection}/{name}");
        let (status, old) = self.request("GET", &path, "", true)?;
        if status == 404 {
            if !enabled {
                return Ok(());
            }
            let (code, _) = self.request("POST", collection, &desired.to_string(), false)?;
            ensure!(code == 201, "could not create {name} (HTTP {code})");
            return Ok(());
        }
        ensure!(status == 200, "could not inspect {name} (HTTP {status})");
        if old["metadata"]["labels"][OWNER] != "true" {
            ensure!(
                !enabled,
                "{name} is already managed by another installation"
            );
            return Ok(());
        }
        let rv = old["metadata"]["resourceVersion"]
            .as_str()
            .context("missing metrics resource version")?;
        if enabled {
            if collection == SERVICES {
                ensure!(
                    old["spec"]["type"] == "ExternalName"
                        && old["spec"]["externalName"] == "localhost",
                    "unexpected metrics service target"
                );
                return Ok(());
            }
            desired["metadata"]["resourceVersion"] = json!(rv);
            let (code, _) = self.request("PUT", &path, &desired.to_string(), false)?;
            ensure!(code == 200, "could not update {name} (HTTP {code})");
        } else {
            let options = json!({"apiVersion":"v1","kind":"DeleteOptions","preconditions":{"uid":old["metadata"]["uid"],"resourceVersion":rv}});
            let (code, _) = self.request("DELETE", &path, &options.to_string(), false)?;
            ensure!(
                matches!(code, 200 | 202 | 404),
                "could not unregister {name} (HTTP {code})"
            );
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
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
