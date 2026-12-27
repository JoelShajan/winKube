//! Direct loopback probes. Only an authenticated 200 response signals readiness.
use anyhow::{Context, Result};
use rustls::{
    ClientConfig, ClientConnection, RootCertStore, StreamOwned,
    pki_types::{CertificateDer, PrivateKeyDer, pem::PemObject},
};
use std::{
    io::{BufRead, BufReader, Write},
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
        BufReader::new(stream).read_line(&mut line)?;
        Ok(line
            .split_whitespace()
            .nth(1)
            .context("missing HTTP status")?
            .parse()?)
    }

    pub fn ready(&self) -> bool {
        matches!(self.status("GET", "/readyz", ""), Ok(200))
    }

    // The worker needs read-only discovery. Its node certificate continues
    // to govern all Pod and Node writes.
    pub fn network_access(&self) -> Result<bool> {
        const BASE: &str = "/apis/rbac.authorization.k8s.io/v1";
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
        for (collection, resource) in [("clusterroles", role), ("clusterrolebindings", binding)] {
            let path = format!("{BASE}/{collection}");
            if !matches!(
                self.status("POST", &path, &resource.to_string())?,
                201 | 409
            ) {
                return Ok(false);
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
