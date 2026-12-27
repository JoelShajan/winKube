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
