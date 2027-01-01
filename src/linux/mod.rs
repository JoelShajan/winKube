//! A fixed inventory of external kubelets. No Windows runtime owns these nodes.
mod enroll;
#[cfg(test)]
mod tests;
mod tunnel;

use anyhow::{Context, Result, ensure};
pub use enroll::{join, revoke};
use serde::{Deserialize, Serialize};
use std::{
    fs,
    net::Ipv4Addr,
    path::{Path, PathBuf},
};
pub use tunnel::Tunnel;

#[derive(Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Inventory {
    pub gateway: String,
    pub identity: PathBuf,
    pub pod_network: String,
    pub dns: Ipv4Addr,
    pub egress_port: u16,
    pub nodes: Vec<Node>,
    #[serde(default)]
    pub isolated_privileged: bool,
}

#[derive(Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Node {
    pub name: String,
    pub address: Ipv4Addr,
    pub ssh: std::net::SocketAddrV4,
    pub user: String,
    pub host_key: String,
    pub runtime_endpoint: String,
}

/// Validate canonical private IPv4 networks without silently masking host bits.
fn range(cidr: &str) -> Result<std::ops::RangeInclusive<u32>> {
    let (base, len) = cidr.split_once('/').context("expected IPv4 CIDR")?;
    let ip: Ipv4Addr = base.parse()?;
    let len: u32 = len.parse()?;
    ensure!(
        len > 0 && len <= Ipv4Addr::BITS && cidr == format!("{ip}/{len}"),
        "invalid IPv4 prefix"
    );
    let mask = u32::MAX >> (len - 1) >> 1;
    let first = u32::from(ip);
    ensure!(
        first & mask == 0
            && ip.is_private()
            && Ipv4Addr::from(first | mask).is_private()
            && ip.octets()[0] == Ipv4Addr::from(first | mask).octets()[0],
        "use a private, network-aligned CIDR"
    );
    Ok(first..=first | mask)
}

impl Inventory {
    /// Load an operator-created inventory without changing the source file.
    pub fn read(path: &Path) -> Result<Self> {
        let plan: Self =
            toml::from_str(&fs::read_to_string(path)?).context("read Linux inventory")?;
        Ok(plan)
    }

    pub fn node(&self, name: &str) -> Result<&Node> {
        self.nodes
            .iter()
            .find(|n| n.name == name)
            .context("node is not in the Linux inventory")
    }

    pub fn validate(&self, port: u16) -> Result<()> {
        use base64::{Engine, engine::general_purpose::STANDARD};
        let (service, api) = crate::credentials::service_range(port);
        let services = range(&service)?;
        let pods = range(&self.pod_network)?;
        ensure!(
            services.end() < pods.start() || pods.end() < services.start(),
            "Pod and Service networks overlap"
        );
        let dns = u32::from(self.dns);
        ensure!(
            dns > u32::from(api.parse::<Ipv4Addr>()?) && dns < *services.end(),
            "DNS must be a usable Service IP in {service}"
        );
        ensure!(
            self.identity.is_absolute(),
            "use an absolute SSH identity path"
        );
        ensure!(
            self.egress_port >= 1024 && self.egress_port != port,
            "choose a separate unprivileged egress port"
        );
        ensure!(
            self.node(&self.gateway)?.address.to_string()
                == crate::credentials::api_relay(&service)?,
            "gateway must use {} for this profile",
            crate::credentials::api_relay(&service)?
        );
        for (idx, node) in self.nodes.iter().enumerate() {
            let name = &node.name;
            // Keep names to a single RFC 1123 label. Prefix directory names for Windows.
            ensure!(
                !name.is_empty()
                    && name.len() <= 63
                    && !name.starts_with('-')
                    && !name.ends_with('-')
                    && name
                        .bytes()
                        .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-'),
                "invalid Linux node name"
            );
            ensure!(
                !node.user.is_empty()
                    && !node.user.starts_with('-')
                    && node
                        .user
                        .bytes()
                        .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_'),
                "invalid SSH user"
            );
            ensure!(
                node.ssh.port() != 0 && (node.ssh.ip().is_loopback() || node.ssh.ip().is_private()),
                "use private or loopback SSH"
            );
            let address = u32::from(node.address);
            ensure!(
                node.address.is_private()
                    && !pods.contains(&address)
                    && !services.contains(&address),
                "invalid node address"
            );
            let key = STANDARD
                .decode(&node.host_key)
                .context("expected a base64 OpenSSH Ed25519 host key")?;
            // RFC 8709 section 4 and RFC 4251 string framing.
            ensure!(
                key.strip_prefix(b"\0\0\0\x0bssh-ed25519\0\0\0\x20")
                    .is_some_and(|v| v.len() == 32),
                "expected an Ed25519 host key"
            );
            ensure!(
                self.nodes[..idx].iter().all(|p| p.name != *name
                    && p.address != node.address
                    && p.ssh != node.ssh
                    && p.host_key != node.host_key),
                "duplicate Linux worker identity"
            );
            ensure!(
                node.runtime_endpoint.starts_with("unix:///")
                    && node.runtime_endpoint.len() > "unix:///".len()
                    && !node.runtime_endpoint.chars().any(char::is_whitespace),
                "expected a local CRI Unix socket"
            );
        }
        Ok(())
    }

    /// Pin the inventory to the credentials created with the profile.
    pub fn initialize(&self, pki: &Path) -> Result<()> {
        fs::create_dir(pki.join("linux"))?;
        fs::write(pki.join("linux/inventory.json"), serde_json::to_vec(self)?)?;
        fs::write(pki.join("linux/hosts"), self.known_hosts())?;
        crate::credentials::linux_control(pki)
    }

    fn known_hosts(&self) -> String {
        self.nodes
            .iter()
            .map(|n| format!("{} ssh-ed25519 {}\n", n.name, n.host_key))
            .collect()
    }

    /// Reject edits to the saved policy or the SSH host file before connecting.
    pub fn verify(&self, pki: &Path) -> Result<()> {
        ensure!(
            serde_json::from_slice::<Self>(&fs::read(pki.join("linux/inventory.json"))?)? == *self
                && fs::read_to_string(pki.join("linux/hosts"))? == self.known_hosts(),
            "Linux inventory has changed. Restore cluster.toml or create a new cluster"
        );
        Ok(())
    }

    fn ssh(&self, lab: &crate::lifecycle::Lab, node: &Node) -> Result<std::process::Command> {
        let mut ssh = std::process::Command::new(
            PathBuf::from(
                std::env::var_os("SystemRoot").context("missing Windows system directory")?,
            )
            .join("System32/OpenSSH/ssh.exe"),
        );
        ensure!(self.identity.is_file(), "missing SSH identity");
        ssh.current_dir(&lab.dir)
            .args([
                "-F",
                "NUL",
                "-T",
                "-o",
                "BatchMode=yes",
                "-o",
                "IdentitiesOnly=yes",
                "-o",
                "StrictHostKeyChecking=yes",
                "-o",
                "HostKeyAlgorithms=ssh-ed25519",
                "-o",
                "UserKnownHostsFile=pki/linux/hosts",
                "-o",
                "GlobalKnownHostsFile=NUL",
                "-o",
                "UpdateHostKeys=no",
                "-o",
                &format!("HostKeyAlias={}", node.name),
                "-i",
            ])
            .arg(&self.identity)
            .args(["-p", &node.ssh.port().to_string(), "-l", &node.user]);
        Ok(ssh)
    }
}
