use anyhow::Result;
use rcgen::{
    BasicConstraints, CertificateParams, DnType, ExtendedKeyUsagePurpose as Usage, IsCa, Issuer,
    KeyPair, KeyUsagePurpose,
};
use serde_json::json;
use std::{fs, path::Path};
use time::{Duration, OffsetDateTime};

fn subject(name: &str, hosts: &[&str]) -> Result<CertificateParams> {
    let mut params =
        CertificateParams::new(hosts.iter().map(|s| s.to_string()).collect::<Vec<_>>())?;
    params.distinguished_name.push(DnType::CommonName, name);
    let now = OffsetDateTime::now_utc();
    params.not_before = now - Duration::minutes(5);
    params.not_after = now + Duration::days(365);
    Ok(params)
}

struct Authority<'a> {
    dir: &'a Path,
    signer: Issuer<'static, KeyPair>,
}

impl<'a> Authority<'a> {
    fn new(dir: &'a Path, name: &str) -> Result<Self> {
        let mut params = subject(name, &[])?;
        params.is_ca = IsCa::Ca(BasicConstraints::Constrained(0));
        params.key_usages.push(KeyUsagePurpose::KeyCertSign);
        let key = KeyPair::generate()?;
        fs::write(
            dir.join(format!("{name}.crt")),
            params.self_signed(&key)?.pem(),
        )?;
        Ok(Self {
            dir,
            signer: Issuer::new(params, key),
        })
    }

    fn issue(&self, name: &str, mut params: CertificateParams, usage: &[Usage]) -> Result<()> {
        params.extended_key_usages = usage.to_vec();
        let key = KeyPair::generate()?;
        let cert = params.signed_by(&key, &self.signer)?;
        fs::write(self.dir.join(format!("{name}.key")), key.serialize_pem())?;
        fs::write(self.dir.join(format!("{name}.crt")), cert.pem())?;
        Ok(())
    }
}

pub fn generate(dir: &Path, endpoint: &str) -> Result<()> {
    let local = ["127.0.0.1", "localhost"];
    let etcd = Authority::new(dir, "etcd-ca")?;
    etcd.issue(
        "etcd",
        subject("etcd", &local)?,
        &[Usage::ServerAuth, Usage::ClientAuth],
    )?;
    etcd.issue("storage", subject("apiserver", &[])?, &[Usage::ClientAuth])?;

    let cluster = Authority::new(dir, "ca")?;
    cluster.issue(
        "api",
        subject(
            "kube-apiserver",
            &[
                "127.0.0.1",
                "localhost",
                "10.96.0.1",
                "kubernetes",
                "kubernetes.default",
                "kubernetes.default.svc",
                "kubernetes.default.svc.cluster.local",
            ],
        )?,
        &[Usage::ServerAuth],
    )?;
    for (name, identity) in [
        ("admin", "winkube-admin"),
        ("controller", "system:kube-controller-manager"),
        ("scheduler", "system:kube-scheduler"),
    ] {
        let mut params = subject(identity, &[])?;
        if name == "admin" {
            params
                .distinguished_name
                .push(DnType::OrganizationName, "system:masters");
        }
        cluster.issue(name, params, &[Usage::ClientAuth])?;
        // Relative paths resolve against this kubeconfig, even from another shell.
        let config = json!({
            "apiVersion":"v1", "kind":"Config", "current-context":"winkube",
            "clusters":[{"name":"winkube", "cluster":{"server":endpoint,"certificate-authority":"ca.crt"}}],
            "contexts":[{"name":"winkube","context":{"cluster":"winkube","user":name}}],
            "users":[{"name":name,"user":{"client-certificate":format!("{name}.crt"),"client-key":format!("{name}.key")}}]
        });
        fs::write(
            dir.join(format!("{name}.conf")),
            serde_json::to_vec_pretty(&config)?,
        )?;
    }
    // The API server's verification key loader expects a public EC key
    // or a SEC1 key. The signing key uses PKCS#8.
    let signer = KeyPair::generate()?;
    fs::write(dir.join("sa.key"), signer.serialize_pem())?;
    fs::write(dir.join("sa.pub"), signer.public_key_pem())?;
    Ok(())
}

/// A separate CA lets installations created before v0.5 add a worker
/// without replacing any existing API certificates or user credentials.
pub fn worker(pki: &Path) -> Result<()> {
    let destination = pki.join("worker");
    if destination.is_dir() {
        return Ok(());
    }
    let tmp = pki.join(format!("worker-{}", std::process::id()));
    fs::create_dir(&tmp)?;
    let ca = Authority::new(&tmp, "ca")?;
    ca.issue(
        "server",
        subject("winkube-local", &["127.0.0.1"])?,
        &[Usage::ServerAuth],
    )?;
    ca.issue(
        "proxy",
        subject("winkube-api-proxy", &[])?,
        &[Usage::ClientAuth],
    )?;
    let mut node = subject("system:node:winkube-local", &[])?;
    node.distinguished_name
        .push(DnType::OrganizationName, "system:nodes");
    ca.issue("node", node, &[Usage::ClientAuth])?;
    let bundle = format!(
        "{}\n{}",
        fs::read_to_string(pki.join("ca.crt"))?,
        fs::read_to_string(tmp.join("ca.crt"))?
    );
    fs::write(tmp.join("clients.crt"), bundle)?;
    fs::rename(tmp, destination)?;
    Ok(())
}
