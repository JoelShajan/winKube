//! Transfer only the selected worker's credentials over authenticated SSH.
//! Trust becomes active after the remote installation completes successfully.
use super::{Inventory, Node};
use crate::{cluster::Cluster, lifecycle::Lab};
use anyhow::{Context, Result, ensure};
use base64::{Engine, engine::general_purpose::STANDARD};
use serde_json::json;
use std::{
    fs,
    io::Write,
    path::{Path, PathBuf},
    process::Stdio,
};

fn enrollment<'a>(lab: &'a Lab, name: &str) -> Result<(&'a Inventory, &'a Node, PathBuf)> {
    let plan = lab
        .profile
        .linux
        .as_ref()
        .context("requires an external Linux profile")?;
    let node = plan.node(name)?;
    Ok((
        plan,
        node,
        lab.dir.join("pki/linux").join(format!("node-{name}")),
    ))
}

pub(super) fn bundle(lab: &Lab, plan: &Inventory, node: &Node, stage: &Path) -> Result<Vec<u8>> {
    let pki = lab.dir.join("pki");
    let api = format!(
        "https://{}:{}",
        plan.node(&plan.gateway)?.address,
        lab.profile.api_port
    );
    let mut files = std::collections::BTreeMap::new();
    // Preserve the original public cluster identity when certificates rotate.
    let owner = if pki.join("runtime-owner.pem").try_exists()? {
        "runtime-owner.pem"
    } else {
        "ca.crt"
    };
    files.insert(
        "owner.crt".to_owned(),
        STANDARD.encode(fs::read(pki.join(owner))?),
    );
    for (src, dst) in [
        ("ca.crt", "ca.crt"),
        ("linux/kubelet-clients.crt", "kubelet-clients.crt"),
    ] {
        files.insert(dst.to_owned(), STANDARD.encode(fs::read(pki.join(src))?));
    }
    for id in ["server", "kubelet", "proxy"] {
        for ext in ["crt", "key"] {
            let filename = format!("{id}.{ext}");
            files.insert(
                filename.clone(),
                STANDARD.encode(fs::read(stage.join(&filename))?),
            );
        }
        if id != "server" {
            let config = json!({
                "apiVersion":"v1","kind":"Config","current-context":"linux",
                "clusters":[{"name":"linux","cluster":{"server":api,"certificate-authority":"ca.crt"}}],
                "contexts":[{"name":"linux","context":{"cluster":"linux","user":id}}],
                "users":[{"name":id,"user":{"client-certificate":format!("{id}.crt"),"client-key":format!("{id}.key")}}]
            });
            files.insert(format!("{id}.conf"), STANDARD.encode(config.to_string()));
        }
    }
    let gateway = if node.name == plan.gateway {
        Some(STANDARD.encode(fs::read(lab.bin.join("winkube-netd"))?))
    } else {
        None
    };
    let data = json!({"name":node.name,"address":node.address,"dns":plan.dns,"pods":plan.pod_network,
                    "runtime":node.runtime_endpoint,"files":files,"gateway":gateway});
    Ok(serde_json::to_vec(&data)?)
}

/// Enroll one dedicated host. Keep the cluster stopped until its trust is published.
pub fn join(lab: &Lab, name: &str) -> Result<()> {
    let _command = lab.lock_command()?;
    let _cluster = Cluster::open(lab.dir.clone()).context("stop the cluster before joining")?;
    let (plan, node, target) = enrollment(lab, name)?;
    ensure!(
        !target.try_exists()?,
        "node already enrolled. Revoke its old credentials first"
    );
    let pki = lab.dir.join("pki");
    crate::credentials::check(&pki)?;
    let tmp = pki.join("linux").join(format!(
        "issuing-{}",
        time::OffsetDateTime::now_utc().unix_timestamp_nanos()
    ));
    fs::create_dir(&tmp)?;
    let payload = (|| {
        crate::credentials::linux_node(&tmp, node)?;
        bundle(lab, plan, node, &tmp)
    })();
    // Do not keep worker private keys on the control plane.
    for key in ["server.key", "proxy.key", "kubelet.key"] {
        if tmp.join(key).try_exists()? {
            fs::remove_file(tmp.join(key))?;
        }
    }
    let payload = payload?;
    let mut child = plan
        .ssh(lab, node)?
        .arg(node.ssh.ip().to_string())
        // Only the public installer is in argv. Credential data travels on stdin.
        .arg(format!(
            "sudo -n python3 -c \"import base64; exec(base64.b64decode('{}'))\"",
            STANDARD.encode(include_bytes!("install.py"))
        ))
        .stdin(Stdio::piped())
        .spawn()
        .context("start Windows OpenSSH")?;
    let sent = child
        .stdin
        .take()
        .context("missing SSH input")?
        .write_all(&payload);
    let status = child.wait()?;
    sent?;
    ensure!(
        status.success(),
        "Linux enrollment failed. Check the pinned host key and prerequisites"
    );
    fs::rename(tmp, target)?;
    println!("Enrolled {name}. Start the cluster with winkube up.");
    Ok(())
}

/// Retire public enrollment material. Do not operate on the disconnected host.
pub fn revoke(lab: &Lab, name: &str) -> Result<()> {
    let _command = lab.lock_command()?;
    let _cluster = Cluster::open(lab.dir.clone()).context("stop the cluster before revoking")?;
    let (_, _, target) = enrollment(lab, name)?;
    ensure!(target.is_dir(), "node is not enrolled");
    fs::rename(
        target,
        lab.dir.join(format!(
            "retired-linux-{}",
            time::OffsetDateTime::now_utc().unix_timestamp_nanos()
        )),
    )?;
    println!("Removed trust for {name}. Stop its services before reusing the node name.");
    Ok(())
}

/// Rebuild trust from enrolled nodes only. Never reuse a bundle from a previous start.
pub(super) fn trust(plan: &Inventory, pki: &Path) -> Result<()> {
    let mut clients = fs::read_to_string(pki.join("ca.crt"))?;
    let mut servers = String::new();
    for node in &plan.nodes {
        let dir = pki.join("linux").join(format!("node-{}", node.name));
        if !dir.try_exists()? {
            ensure!(
                node.name != plan.gateway,
                "enroll the gateway with winkube node join {}",
                plan.gateway
            );
            continue;
        }
        clients.push_str(&fs::read_to_string(dir.join("client-ca.crt"))?);
        servers.push_str(&fs::read_to_string(dir.join("server-ca.crt"))?);
    }
    fs::write(pki.join("node-clients.crt"), clients)?;
    fs::write(pki.join("node-servers.crt"), servers)?;
    Ok(())
}
