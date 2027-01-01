//! Issue local identities for separate trust domains. Keep issuer keys in memory
//! and publish the completed credentials with the lab directory lock held.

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

/// Writes first-use credentials into a private staging directory.
/// The caller publishes the directory only after this function succeeds.
pub fn generate(dir: &Path, endpoint: &str) -> Result<()> {
    let port = endpoint
        .rsplit_once(':')
        .ok_or_else(|| anyhow::anyhow!("missing API port"))?
        .1
        .parse::<u16>()?;
    generate_for(dir, endpoint, &service_range(port).0)
}

/// The private DNS helper also accepts TLS on the API server's secure port.
/// Keep this address in sync with the bridge layout in internal/docker.
pub(crate) fn api_relay(cidr: &str) -> Result<String> {
    if cidr == "10.96.0.0/12" {
        return Ok("10.111.255.2".into());
    }
    let network = cidr
        .strip_suffix("/24")
        .ok_or_else(|| anyhow::anyhow!("invalid Service range"))?;
    let [a, b, c, _] = network.parse::<std::net::Ipv4Addr>()?.octets();
    anyhow::ensure!(c % 2 == 0, "invalid Service range");
    Ok(std::net::Ipv4Addr::new(a, b, c + 1, 2).to_string())
}

/// Retain the stored Service range when replacing an existing trust root.
pub(crate) fn generate_for(dir: &Path, endpoint: &str, cidr: &str) -> Result<()> {
    let (network, bits) = cidr
        .split_once('/')
        .ok_or_else(|| anyhow::anyhow!("missing Service network prefix"))?;
    let address = network.parse::<std::net::Ipv4Addr>()?;
    anyhow::ensure!(
        bits == "24" || cidr == "10.96.0.0/12",
        "unsupported service prefix"
    );
    let service_ip = std::net::Ipv4Addr::from(
        u32::from(address)
            .checked_add(1)
            .ok_or_else(|| anyhow::anyhow!("invalid service address"))?,
    )
    .to_string();
    fs::write(dir.join("service-cidr"), cidr)?;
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
                &service_ip,
                &api_relay(cidr)?,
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
        return provisioner(pki);
    }
    let tmp = pki.join(format!("issuing-primary-{}", std::process::id()));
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
    provisioner(pki)
}

// Existing profiles have no CA private keys. Add a dedicated client issuer
// without rotating the node, API proxy or any user credentials.
fn provisioner(pki: &Path) -> Result<()> {
    let destination = pki.join("provisioner");
    if destination.is_dir() {
        return Ok(());
    }
    let tmp = pki.join(format!("provisioner-{}", std::process::id()));
    fs::create_dir(&tmp)?;
    let ca = Authority::new(&tmp, "ca")?;
    ca.issue(
        "client",
        subject("winkube-provisioner", &[])?,
        &[Usage::ClientAuth],
    )?;
    let bundle = format!(
        "{}\n{}",
        fs::read_to_string(pki.join("worker/clients.crt"))?,
        fs::read_to_string(tmp.join("ca.crt"))?
    );
    fs::write(tmp.join("clients.crt"), bundle)?;
    fs::rename(tmp, destination)?;
    Ok(())
}

/// Prepare the API aggregation proxy for every control plane. Keep the
/// original metrics directory so upgrades preserve the existing trust root.
/// Issue the local extension's serving certificate before discarding the CA key.
pub(crate) fn aggregation(pki: &Path) -> Result<()> {
    let dir = pki.join("metrics");
    if dir.is_dir() {
        for file in ["ca.crt", "proxy.crt", "proxy.key"] {
            anyhow::ensure!(
                dir.join(file).is_file(),
                "missing aggregation credential metrics/{file}"
            );
        }
        return Ok(());
    }
    let tmp = pki.join(format!("metrics-{}", std::process::id()));
    fs::create_dir(&tmp)?;
    let ca = Authority::new(&tmp, "ca")?;
    ca.issue(
        "server",
        subject("winkube-metrics", &["winkube-metrics.kube-system.svc"])?,
        &[Usage::ServerAuth],
    )?;
    ca.issue(
        "proxy",
        subject("winkube-metrics-proxy", &[])?,
        &[Usage::ClientAuth],
    )?;
    fs::rename(tmp, dir)?;
    Ok(())
}

// This trust root is private to the API server and the cluster egress listener.
// A proxy client cannot use this certificate to authenticate to the API or a node.
fn egress(pki: &Path) -> Result<()> {
    let dir = pki.join("egress");
    if dir.is_dir() {
        return Ok(());
    }
    let tmp = pki.join(format!("issuing-egress-{}", std::process::id()));
    fs::create_dir(&tmp)?;
    let ca = Authority::new(&tmp, "ca")?;
    ca.issue(
        "server",
        subject("winkube-egress", &["127.0.0.1"])?,
        &[Usage::ServerAuth],
    )?;
    ca.issue(
        "client",
        subject("winkube-egress-client", &[])?,
        &[Usage::ClientAuth],
    )?;
    fs::rename(tmp, dir)?;
    Ok(())
}

/// The API server authenticates to kubelets with a client-only identity.
/// Its issuer cannot authorize a node to use the Kubernetes API.
pub(crate) fn linux_control(pki: &Path) -> Result<()> {
    let dir = pki.join("linux");
    let ca = Authority::new(&dir, "kubelet-clients")?;
    ca.issue(
        "proxy",
        subject("winkube-linux-api", &[])?,
        &[Usage::ClientAuth],
    )?;
    egress(pki)
}

/// Give each node independent issuers so removing one enrollment revokes
/// both clients and the serving identity without rotating its peers.
pub(crate) fn linux_node(dir: &Path, node: &crate::linux::Node) -> Result<()> {
    let clients = Authority::new(dir, "client-ca")?;
    let mut id = subject(&format!("system:node:{}", node.name), &[])?;
    id.distinguished_name
        .push(DnType::OrganizationName, "system:nodes");
    clients.issue("kubelet", id, &[Usage::ClientAuth])?;
    clients.issue(
        "proxy",
        subject("system:kube-proxy", &[])?,
        &[Usage::ClientAuth],
    )?;
    Authority::new(dir, "server-ca")?.issue(
        "server",
        subject(&node.name, &[&node.name, &node.address.to_string()])?,
        &[Usage::ServerAuth],
    )
}

/// Each extra worker has a distinct node identity and serving key. Rebuild
/// trust bundles from configured nodes without persisting a signing key.
pub fn worker_group(pki: &Path, count: u32) -> Result<()> {
    anyhow::ensure!(
        (1..0x00ff_ffff).contains(&count),
        "not enough loopback addresses"
    );
    worker(pki)?;
    egress(pki)?;
    let mut clients = fs::read_to_string(pki.join("provisioner/clients.crt"))?;
    let mut servers = fs::read_to_string(pki.join("worker/ca.crt"))?;
    for index in 2..=count {
        let name = crate::nodes::name(index);
        let dir = pki.join(format!("worker-{index}"));
        if !dir.is_dir() {
            let tmp = pki.join(format!("issuing-{index}-{}", std::process::id()));
            fs::create_dir(&tmp)?;
            let ca = Authority::new(&tmp, "ca")?;
            let mut node = subject(&format!("system:node:{name}"), &[])?;
            node.distinguished_name
                .push(DnType::OrganizationName, "system:nodes");
            ca.issue("node", node, &[Usage::ClientAuth])?;
            ca.issue(
                "server",
                subject(
                    &name,
                    &[&std::net::Ipv4Addr::from(0x7f00_0000 + index).to_string()],
                )?,
                &[Usage::ServerAuth],
            )?;
            fs::rename(tmp, &dir)?;
        }
        let cert = fs::read_to_string(dir.join("ca.crt"))?;
        clients.push('\n');
        clients.push_str(&cert);
        servers.push('\n');
        servers.push_str(&cert);
    }
    // The stream identity is independent of the provider's current node IP.
    // Older profiles have only a loopback serving certificate. Keep their
    // client credentials and add the DNS identity in a separate directory.
    for index in 1..=count {
        let name = crate::nodes::name(index);
        let dir = pki.join(format!("stream-{index}"));
        if !dir.is_dir() {
            let tmp = pki.join(format!("issuing-stream-{index}-{}", std::process::id()));
            fs::create_dir(&tmp)?;
            let ca = Authority::new(&tmp, "ca")?;
            let ip = std::net::Ipv4Addr::from(0x7f00_0000 + index).to_string();
            ca.issue(
                "server",
                subject(&name, &[&name, &ip])?,
                &[Usage::ServerAuth],
            )?;
            fs::rename(tmp, &dir)?;
        }
        servers.push('\n');
        servers.push_str(&fs::read_to_string(dir.join("ca.crt"))?);
    }
    for peer in enrolled(pki)? {
        use base64::{Engine, engine::general_purpose::STANDARD};
        let pem = String::from_utf8(STANDARD.decode(peer.authority)?)?;
        clients.push_str(&format!("\n{pem}"));
        servers.push_str(&format!("\n{pem}"));
    }
    fs::write(pki.join("node-clients.crt"), clients)?;
    fs::write(pki.join("node-servers.crt"), servers)?;
    Ok(())
}

#[derive(serde::Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Peer {
    pub name: String,
    authority: String,
}

/// Read only public approvals. The Go issuer discards the CA key after signing.
pub(crate) fn enrolled(pki: &Path) -> Result<Vec<Peer>> {
    let dir = pki.join("enrolled");
    let mut peers = Vec::new();
    if dir.try_exists()? {
        for entry in fs::read_dir(dir)? {
            let path = entry?.path();
            let peer: Peer = serde_json::from_slice(&fs::read(&path)?)?;
            anyhow::ensure!(
                path.file_stem() == Some(std::ffi::OsStr::new(&peer.name))
                    && peer.name.starts_with("wk-"),
                "invalid peer"
            );
            peers.push(peer);
        }
    }
    Ok(peers)
}

/// Returns the Service CIDR and the first Service address for this API port.
/// The adjacent subnet remains available for workload traffic.
pub fn service_range(port: u16) -> (String, String) {
    let slot = port % 16384;
    let prefix = format!("10.{}.{}", 128 + slot / 128, (slot % 128) * 2);
    (format!("{prefix}.0/24"), format!("{prefix}.1"))
}

#[cfg(test)]
mod network_tests {
    use super::service_range;
    #[test]
    fn node_keys_are_distinct_and_stable() -> anyhow::Result<()> {
        use std::fs;
        let temp = tempfile::tempdir()?;
        let pki = temp.path();
        super::generate(pki, crate::components::API)?;
        super::worker_group(pki, 3)?;
        let key = fs::read(pki.join("worker-2/node.key"))?;
        assert_ne!(key, fs::read(pki.join("worker/node.key"))?);
        assert_ne!(key, fs::read(pki.join("worker-3/node.key"))?);
        assert!(!pki.join("worker-2/ca.key").exists());
        let ca = fs::read_to_string(pki.join("worker-3/ca.crt"))?;
        assert!(fs::read_to_string(pki.join("node-servers.crt"))?.contains(&ca));
        super::worker_group(pki, 2)?;
        assert_eq!(key, fs::read(pki.join("worker-2/node.key"))?);
        assert!(!fs::read_to_string(pki.join("node-clients.crt"))?.contains(&ca));
        Ok(())
    }

    #[test]
    fn aggregation_survives_runtime_changes() -> anyhow::Result<()> {
        use std::fs;
        let temp = tempfile::tempdir()?;
        let pki = temp.path();
        super::generate(pki, crate::components::API)?;
        let admin = fs::read(pki.join("admin.key"))?;
        super::aggregation(pki)?;
        let ca = fs::read_to_string(pki.join("metrics/ca.crt"))?;
        let key = fs::read(pki.join("metrics/proxy.key"))?;
        assert!(!pki.join("metrics/ca.key").exists());
        assert!(!pki.join("worker").exists());
        assert!(!pki.join("egress").exists());
        super::worker_group(pki, 1)?;
        super::aggregation(pki)?;
        assert_eq!(admin, fs::read(pki.join("admin.key"))?);
        assert_eq!(key, fs::read(pki.join("metrics/proxy.key"))?);
        assert_eq!(ca, fs::read_to_string(pki.join("metrics/ca.crt"))?);
        for path in [
            "ca.crt",
            "etcd-ca.crt",
            "node-clients.crt",
            "node-servers.crt",
        ] {
            assert!(!fs::read_to_string(pki.join(path))?.contains(&ca));
        }
        fs::remove_file(pki.join("metrics/proxy.key"))?;
        assert!(super::aggregation(pki).is_err());
        assert_eq!(ca, fs::read_to_string(pki.join("metrics/ca.crt"))?);
        Ok(())
    }

    #[test]
    fn egress_ca_is_private_to_the_lab_connection() -> anyhow::Result<()> {
        let temp = tempfile::tempdir()?;
        let pki = temp.path();
        super::generate(pki, crate::components::API)?;
        assert!(!pki.join("egress").exists());
        super::aggregation(pki)?;
        super::worker_group(pki, 1)?;
        let ca = std::fs::read_to_string(pki.join("egress/ca.crt"))?;
        assert!(!pki.join("egress/ca.key").exists());
        for path in [
            "node-clients.crt",
            "node-servers.crt",
            "ca.crt",
            "metrics/ca.crt",
        ] {
            assert!(!std::fs::read_to_string(pki.join(path))?.contains(&ca));
        }
        super::worker_group(pki, 1)?;
        assert_eq!(ca, std::fs::read_to_string(pki.join("egress/ca.crt"))?);
        Ok(())
    }

    #[test]
    fn profile_ips_do_not_overlap() {
        let (cidr, api) = service_range(16443);
        assert_eq!(cidr, "10.128.118.0/24");
        assert_eq!(api, "10.128.118.1");
        assert_eq!(super::api_relay(&cidr).unwrap(), "10.128.119.2");
        assert_eq!(super::api_relay("10.96.0.0/12").unwrap(), "10.111.255.2");
        assert!(super::api_relay("10.128.119.0/24").is_err());
        assert_ne!(service_range(16444).0, cidr);
        assert_eq!(service_range(16383).0, "10.255.254.0/24");
    }
}

/// Check the dates of locally issued credentials. Peer approvals have an
/// independent lifetime. An expired peer must not prevent local recovery.
pub fn check(dir: &Path) -> Result<()> {
    let now = OffsetDateTime::now_utc();
    let expiry = valid_until(dir, now)?;
    if expiry - now <= Duration::days(30) {
        eprintln!(
            "Local certificates expire on {}. Stop the lab and run winkube renew --yes.",
            expiry.date()
        );
    }
    Ok(())
}

fn valid_until(dir: &Path, now: OffsetDateTime) -> Result<OffsetDateTime> {
    use anyhow::{Context, ensure};
    use rustls::pki_types::{CertificateDer, pem::PemObject};
    fn visit(path: &Path, now: OffsetDateTime, end: &mut Option<OffsetDateTime>) -> Result<()> {
        for file in fs::read_dir(path)? {
            let file = file?;
            let p = file.path();
            if file.file_type()?.is_dir() {
                if file.file_name() != "enrolled" {
                    visit(&p, now, end)?;
                }
                continue;
            }
            if p.extension() != Some(std::ffi::OsStr::new("crt"))
                || matches!(
                    p.file_name().and_then(|n| n.to_str()),
                    Some("node-clients.crt" | "node-servers.crt" | "clients.crt")
                )
            {
                continue;
            }
            let cert = CertificateDer::from_pem_file(&p)?;
            let (start, expiry) = crate::windows::certificate_dates(cert.as_ref())?;
            ensure!(
                now >= start,
                "certificate not valid yet. Check the system clock"
            );
            ensure!(
                now < expiry,
                "local certificate expired. Stop the lab and run winkube renew --yes"
            );
            *end = Some(end.map_or(expiry, |old| old.min(expiry)));
        }
        Ok(())
    }
    for file in [
        "api.crt",
        "admin.crt",
        "etcd.crt",
        "ca.crt",
        "etcd-ca.crt",
        "controller.crt",
        "scheduler.crt",
        "storage.crt",
    ] {
        ensure!(dir.join(file).is_file(), "missing local certificate {file}");
    }
    let mut end = None;
    visit(dir, now, &mut end)?;
    end.context("missing local certificates")
}

#[cfg(test)]
mod date_tests {
    use super::*;
    #[test]
    fn certificate_lifetime_uses_test_clock() -> Result<()> {
        let tmp = tempfile::tempdir()?;
        generate(tmp.path(), crate::components::API)?;
        let now = OffsetDateTime::now_utc();
        let end = valid_until(tmp.path(), now)?;
        assert!((end - now).whole_days() >= 364);
        assert!(valid_until(tmp.path(), now + Duration::days(366)).is_err());
        assert!(valid_until(tmp.path(), now - Duration::days(1)).is_err());
        Ok(())
    }
}
