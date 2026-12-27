//! Direct loopback probes. Only an authenticated 200 response signals readiness.
use anyhow::{Context, Result};
use rustls::{
    ClientConfig, ClientConnection, RootCertStore, StreamOwned,
    pki_types::{CertificateDer, PrivateKeyDer, pem::PemObject},
};
use std::{
    io::{BufRead, BufReader, Read, Write},
    net::{SocketAddr, TcpStream},
    path::Path,
    sync::Arc,
    time::Duration,
};

pub struct Probe {
    config: Arc<ClientConfig>,
    address: SocketAddr,
}

impl Probe {
    pub fn new(dir: &Path, port: u16) -> Result<Self> {
        let pki = dir.join("pki");
        let mut roots = RootCertStore::empty();
        roots.add(CertificateDer::from_pem_file(pki.join("ca.crt"))?)?;
        let cert = CertificateDer::from_pem_file(pki.join("admin.crt"))?;
        let key = PrivateKeyDer::from_pem_file(pki.join("admin.key"))?;
        #[allow(
            deprecated,
            reason = "Use rcgen's ring provider for the loopback TLS client"
        )]
        let config =
            ClientConfig::builder_with_provider(Arc::new(rustls::crypto::ring::default_provider()))
                .with_safe_default_protocol_versions()?
                .with_root_certificates(roots)
                .with_client_auth_cert(vec![cert], key)?;
        Ok(Self {
            config: Arc::new(config),
            address: SocketAddr::from(([127, 0, 0, 1], port)),
        })
    }

    fn status(&self, method: &str, path: &str, body: &str) -> Result<u16> {
        self.request(method, path, body, false)
            .map(|(code, _)| code)
    }

    fn request(
        &self,
        method: &str,
        path: &str,
        body: &str,
        read_object: bool,
    ) -> Result<(u16, serde_json::Value)> {
        let socket = TcpStream::connect_timeout(&self.address, Duration::from_millis(200))?;
        socket.set_read_timeout(Some(Duration::from_secs(2)))?;
        socket.set_write_timeout(Some(Duration::from_secs(2)))?;
        socket.set_nodelay(true)?;
        let session = ClientConnection::new(self.config.clone(), self.address.ip().into())?;
        let mut stream = StreamOwned::new(session, socket);
        write!(
            stream,
            "{method} {path} HTTP/1.1\r\nHost: {}\r\nConnection: close\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{body}",
            self.address,
            body.len()
        )?;
        stream.flush()?;
        let mut line = String::new();
        let mut reader = BufReader::new(stream);
        reader.read_line(&mut line)?;
        let code = line
            .split_whitespace()
            .nth(1)
            .context("missing HTTP status")?
            .parse()?;
        if !read_object || code != 200 {
            return Ok((code, serde_json::Value::Null));
        }
        let mut length = None;
        loop {
            line.clear();
            anyhow::ensure!(reader.read_line(&mut line)? > 0, "missing response header");
            if line == "\r\n" {
                break;
            }
            if let Some((k, v)) = line.split_once(':')
                && k.eq_ignore_ascii_case("content-length")
            {
                length = Some(v.trim().parse::<usize>()?);
            }
        }
        let length = length.context("missing bootstrap object length")?;
        anyhow::ensure!(length <= 65536, "bootstrap object too large");
        let mut bytes = vec![0; length];
        reader.read_exact(&mut bytes)?;
        Ok((code, serde_json::from_slice(&bytes)?))
    }

    pub fn ready(&self) -> bool {
        matches!(self.status("GET", "/readyz", ""), Ok(200))
    }

    // The worker needs read-only discovery. Its node certificate continues
    // to govern all Pod and Node writes.
    pub fn worker_access(&self) -> Result<bool> {
        const BASE: &str = "/apis/rbac.authorization.k8s.io/v1";
        let storage = serde_json::json!({
            "apiVersion":"storage.k8s.io/v1","kind":"StorageClass",
            "metadata":{"name":"winkube-local"},"provisioner":"local.winkube.io",
            "volumeBindingMode":"Immediate","reclaimPolicy":"Delete"
        });
        let driver = serde_json::json!({
            "apiVersion":"storage.k8s.io/v1","kind":"CSIDriver",
            "metadata":{"name":"local.winkube.io"},"spec":{"attachRequired":false}
        });
        for (kind, obj) in [("storageclasses", storage), ("csidrivers", driver)] {
            if !matches!(
                self.status(
                    "POST",
                    &format!("/apis/storage.k8s.io/v1/{kind}"),
                    &obj.to_string()
                )?,
                201 | 409
            ) {
                return Ok(false);
            }
        }
        let provision = serde_json::json!({
            "apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRole",
            "metadata":{"name":"winkube-provisioner"},
            "rules":[
                {"apiGroups":[""],"resources":["persistentvolumeclaims"],"verbs":["list"]},
                {"apiGroups":[""],"resources":["persistentvolumes"],"verbs":["list","create","delete","patch"]},
                {"apiGroups":["storage.k8s.io"],"resources":["storageclasses"],"resourceNames":["winkube-local"],"verbs":["get"]}
            ]
        });
        let grant = serde_json::json!({
            "apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRoleBinding",
            "metadata":{"name":"winkube-provisioner"},
            "roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"ClusterRole","name":"winkube-provisioner"},
            "subjects":[{"apiGroup":"rbac.authorization.k8s.io","kind":"User","name":"winkube-provisioner"}]
        });
        let role = serde_json::json!({
            "apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRole",
            "metadata":{"name":"winkube-network-reader"},
            "rules":[
                {"apiGroups":[""],"resources":["services"],"verbs":["list"]},
                {"apiGroups":["discovery.k8s.io"],"resources":["endpointslices"],"verbs":["list"]}
            ]
        });
        let binding = serde_json::json!({
            "apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRoleBinding",
            "metadata":{"name":"winkube-network-reader"},
            "roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"ClusterRole","name":"winkube-network-reader"},
            "subjects":[{"apiGroup":"rbac.authorization.k8s.io","kind":"User","name":"system:node:winkube-local"}]
        });
        for (collection, resource) in [
            ("clusterroles", role),
            ("clusterrolebindings", binding),
            ("clusterroles", provision),
            ("clusterrolebindings", grant),
        ] {
            let path = format!("{BASE}/{collection}");
            match self.status("POST", &path, &resource.to_string())? {
                201 => {}
                409 => {
                    let name = resource["metadata"]["name"]
                        .as_str()
                        .context("missing RBAC name")?;
                    let (code, existing) =
                        self.request("GET", &format!("{path}/{name}"), "", true)?;
                    anyhow::ensure!(
                        code == 200 && matches_grant(&existing, &resource),
                        "unexpected RBAC configuration for {name}"
                    );
                }
                _ => return Ok(false),
            }
        }
        Ok(true)
    }

    pub fn default_account(&self) -> bool {
        const ACCOUNT: &str = "/api/v1/namespaces/default/serviceaccounts/default";
        match self.status("GET", ACCOUNT, "") {
            Ok(200) => true,
            Ok(404) => {
                // Create only when absent. A simultaneous controller creation
                // is harmless. Verify admission sees the account in either case.
                let body =
                    r#"{"apiVersion":"v1","kind":"ServiceAccount","metadata":{"name":"default"}}"#;
                matches!(
                    self.status("POST", "/api/v1/namespaces/default/serviceaccounts", body),
                    Ok(201 | 409)
                ) && matches!(self.status("GET", ACCOUNT, ""), Ok(200))
            }
            _ => false,
        }
    }
}

fn matches_grant(actual: &serde_json::Value, expected: &serde_json::Value) -> bool {
    ["rules", "aggregationRule", "roleRef", "subjects"]
        .iter()
        .all(|k| actual[*k] == expected[*k])
}

#[cfg(test)]
mod tests {
    use super::matches_grant;
    use serde_json::json;

    #[test]
    fn reject_broader_existing_grants() {
        let role = json!({"rules":[{"verbs":["get"]}]});
        assert!(matches_grant(&role, &role));
        assert!(!matches_grant(&json!({"rules":[{"verbs":["*"]}]}), &role));
        let binding = json!({"roleRef":{"name":"expected"},"subjects":[{"name":"worker"}]});
        assert!(!matches_grant(
            &json!({"roleRef":{"name":"other"},"subjects":[{"name":"worker"}]}),
            &binding
        ));
    }
}
