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

/// Loopback API client with the lab’s trust roots and administrator identity.
pub struct Probe {
    config: Arc<ClientConfig>,
    address: SocketAddr,
}

impl Probe {
    /// Loads credentials for the specified local API port.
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

    /// Sends an authenticated API request and optionally reads the bounded response.
    pub(crate) fn request(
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
        let bytes = read_object_body(&mut reader)?;
        Ok((code, serde_json::from_slice(&bytes)?))
    }

    /// Returns true only when the authenticated readiness endpoint returns HTTP 200.
    pub fn ready(&self) -> bool {
        matches!(self.status("GET", "/readyz", ""), Ok(200))
    }

    /// Grants read access to policy data. Only the local extensions need Service
    /// discovery and volume provisioning. Node credentials govern Pod writes.
    pub fn worker_access(
        &self,
        local_extensions: bool,
        peers: &[crate::credentials::Peer],
    ) -> Result<bool> {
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
        if local_extensions {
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
        // Keep the existing discovery grant intact on upgrades. Only the
        // coordinator reads policy and namespace selectors.
        let policy = serde_json::json!({
            "apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRole",
            "metadata":{"name":"winkube-policy-reader"},
            "rules":[
                {"apiGroups":["networking.k8s.io"],"resources":["networkpolicies"],"verbs":["list"]},
                {"apiGroups":[""],"resources":["namespaces"],"verbs":["list"]}
            ]
        });
        let mut policy_binding = binding.clone();
        policy_binding["metadata"]["name"] = serde_json::json!("winkube-policy-reader");
        policy_binding["roleRef"]["name"] = serde_json::json!("winkube-policy-reader");
        let mut grants = vec![
            ("clusterroles", policy),
            ("clusterrolebindings", policy_binding.clone()),
        ];
        for peer in peers {
            let mut grant = policy_binding.clone();
            grant["metadata"]["name"] =
                serde_json::json!(format!("winkube-policy-reader-{}", peer.name));
            grant["subjects"][0]["name"] = serde_json::json!(format!("system:node:{}", peer.name));
            grants.push(("clusterrolebindings", grant));
        }
        if local_extensions {
            grants.extend([
                ("clusterroles", role),
                ("clusterrolebindings", binding),
                ("clusterroles", provision),
                ("clusterrolebindings", grant),
            ]);
        }
        for (collection, resource) in grants {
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

    /// Ensures the default service account exists before accepting workloads.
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

// Kubernetes may switch from a fixed length to chunked encoding as an
// object's managed fields grow. Bound the entire bootstrap response.
fn read_object_body(reader: &mut impl BufRead) -> Result<Vec<u8>> {
    const MAX: usize = 65536;
    let mut input = reader.take((MAX * 2) as u64);
    let mut length = None;
    let mut chunked = false;
    let mut line = String::new();
    loop {
        line.clear();
        anyhow::ensure!(input.read_line(&mut line)? > 0, "missing response header");
        if line == "\r\n" {
            break;
        }
        if let Some((k, v)) = line.split_once(':') {
            if k.eq_ignore_ascii_case("content-length") {
                anyhow::ensure!(length.is_none(), "duplicate content length");
                length = Some(v.trim().parse::<usize>()?);
            } else if k.eq_ignore_ascii_case("transfer-encoding") {
                anyhow::ensure!(
                    v.trim().eq_ignore_ascii_case("chunked"),
                    "unsupported transfer encoding"
                );
                chunked = true;
            }
        }
    }
    if let Some(n) = length {
        anyhow::ensure!(!chunked && n <= MAX, "invalid bootstrap object length");
        let mut data = vec![0; n];
        input.read_exact(&mut data)?;
        return Ok(data);
    }
    anyhow::ensure!(chunked, "missing bootstrap object length");
    let mut data = Vec::new();
    loop {
        line.clear();
        input.read_line(&mut line)?;
        let n = usize::from_str_radix(line.trim(), 16)?;
        if n == 0 {
            return Ok(data);
        }
        let off = data.len();
        anyhow::ensure!(n <= MAX - off, "bootstrap object too large");
        data.resize(off + n, 0);
        input.read_exact(&mut data[off..])?;
        let mut end = [0; 2];
        input.read_exact(&mut end)?;
        anyhow::ensure!(&end == b"\r\n", "invalid chunk terminator");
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
    fn handles_bounded_bootstrap_responses() {
        use super::read_object_body;
        for body in [
            "Content-Length: 4\r\n\r\ntest",
            "Transfer-Encoding: chunked\r\n\r\n2\r\nte\r\n2\r\nst\r\n0\r\n\r\n",
        ] {
            assert_eq!(read_object_body(&mut body.as_bytes()).unwrap(), b"test");
        }
        for body in [
            "Content-Length: 65537\r\n\r\n",
            "Transfer-Encoding: chunked\r\n\r\n10001\r\n",
            "Transfer-Encoding: chunked\r\n\r\n4\r\nx",
            "Content-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\n",
        ] {
            assert!(read_object_body(&mut body.as_bytes()).is_err());
        }
    }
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
