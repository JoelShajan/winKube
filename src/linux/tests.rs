use super::*;
use base64::{Engine, engine::general_purpose::STANDARD};

fn inventory() -> Inventory {
    let make = |name: &str, ip: &str, ssh: &str, byte: u8| Node {
        name: name.into(),
        address: ip.parse().unwrap(),
        ssh: ssh.parse().unwrap(),
        user: "fedora".into(),
        host_key: STANDARD
            .encode([b"\0\0\0\x0bssh-ed25519\0\0\0\x20".as_slice(), &[byte; 32]].concat()),
        runtime_endpoint: "unix:///run/containerd/containerd.sock".into(),
    };
    Inventory {
        gateway: "wk-a".into(),
        identity: r"C:\keys\id".into(),
        pod_network: "10.244.0.0/16".into(),
        dns: "10.152.8.10".parse().unwrap(),
        egress_port: 19440,
        isolated_privileged: false,
        nodes: vec![
            make("wk-a", "10.152.9.2", "10.152.9.2:22", 1),
            make("wk-b", "10.152.9.3", "10.152.9.3:22", 2),
        ],
    }
}

#[test]
fn rejects_ambiguous_peers_and_invalid_routes() -> Result<()> {
    let mut plan = inventory();
    plan.validate(19460)?;
    plan.nodes[1].host_key = plan.nodes[0].host_key.clone();
    assert!(plan.validate(19460).is_err());
    for cidr in [
        "10.152.8.0/24",
        "10.152.9.0/24",
        "0.0.0.0/0",
        "10.244.1.0/16",
        "10.244.0.0/33",
    ] {
        let mut plan = inventory();
        plan.pod_network = cidr.into();
        assert!(plan.validate(19460).is_err());
    }
    for name in ["..", "-a", "a/../b", "a\nb", ""] {
        let mut plan = inventory();
        plan.nodes[1].name = name.into();
        assert!(plan.validate(19460).is_err());
    }
    Ok(())
}

#[test]
fn independent_trust_and_pinned_isolation() -> Result<()> {
    let temp = tempfile::tempdir()?;
    let pki = temp.path();
    let mut plan = inventory();
    crate::credentials::generate(pki, "https://127.0.0.1:19460")?;
    plan.initialize(pki)?;
    plan.verify(pki)?;
    assert!(enroll::trust(&plan, pki).is_err());
    for node in &plan.nodes {
        let dir = pki.join("linux").join(format!("node-{}", node.name));
        fs::create_dir(&dir)?;
        crate::credentials::linux_node(&dir, node)?;
        assert!(!dir.join("client-ca.key").exists());
    }
    enroll::trust(&plan, pki)?;
    let old = fs::read_to_string(pki.join("linux/node-wk-b/client-ca.crt"))?;
    let serving = fs::read_to_string(pki.join("linux/node-wk-b/server-ca.crt"))?;
    let clients = fs::read_to_string(pki.join("node-clients.crt"))?;
    assert!(clients.contains(&old) && !clients.contains(&serving));
    fs::rename(pki.join("linux/node-wk-b"), pki.join("retired"))?;
    enroll::trust(&plan, pki)?;
    assert!(!fs::read_to_string(pki.join("node-clients.crt"))?.contains(&old));
    assert!(!fs::read_to_string(pki.join("node-servers.crt"))?.contains(&serving));
    plan.isolated_privileged = true;
    assert!(plan.verify(pki).is_err());
    Ok(())
}

#[test]
fn bundle_is_scoped_to_one_peer() -> Result<()> {
    use crate::{cluster::Cluster, lifecycle::Lab, profile::Profile};
    let dir = tempfile::tempdir()?;
    let lab = Lab {
        bin: dir.path().into(),
        dir: dir.path().join("cluster"),
        backend: None,
        profile: Profile {
            linux: Some(inventory()),
            api_port: 19460,
            ..Profile::default()
        },
    };
    let _cluster = Cluster::open_at(lab.dir.clone(), &lab.profile.endpoint())?;
    let pki = lab.dir.join("pki");
    let plan = lab.profile.linux.as_ref().unwrap();
    plan.initialize(&pki)?;
    let peer = plan.node("wk-b")?;
    let stage = pki.join("linux/node-wk-b");
    fs::create_dir(&stage)?;
    crate::credentials::linux_node(&stage, peer)?;
    let data: serde_json::Value =
        serde_json::from_slice(&enroll::bundle(&lab, plan, peer, &stage)?)?;
    assert!(data["gateway"].is_null());
    let files = data["files"].as_object().unwrap();
    let keys: Vec<_> = files
        .keys()
        .filter(|k| k.ends_with(".key"))
        .map(String::as_str)
        .collect();
    assert_eq!(keys, ["kubelet.key", "proxy.key", "server.key"]);
    for key in keys {
        assert_eq!(
            STANDARD.decode(files[key].as_str().unwrap())?,
            fs::read(stage.join(key))?
        );
    }
    let cfg: serde_json::Value =
        serde_json::from_slice(&STANDARD.decode(files["kubelet.conf"].as_str().unwrap())?)?;
    assert_eq!(
        cfg["clusters"][0]["cluster"]["server"],
        "https://10.152.9.2:19460"
    );
    assert_eq!(data["runtime"], peer.runtime_endpoint);
    fs::write(pki.join("linux/hosts"), "")?;
    assert!(plan.verify(&pki).is_err());
    Ok(())
}

#[test]
fn default_and_external_profiles_do_not_mix() -> Result<()> {
    let mut profile = crate::profile::Profile {
        api_port: 19460,
        linux: Some(inventory()),
        ..Default::default()
    };
    let encoded = toml::to_string_pretty(&profile)?;
    let roundtrip: crate::profile::Profile = toml::from_str(&encoded)?;
    assert_eq!(roundtrip.linux, profile.linux);
    assert!(!profile.linux.as_ref().unwrap().isolated_privileged);
    let tmp = tempfile::tempdir()?;
    let dir = tmp.path().join("lab");
    drop(crate::cluster::Cluster::open_at(
        dir.clone(),
        &profile.endpoint(),
    )?);
    profile
        .linux
        .as_ref()
        .unwrap()
        .initialize(&dir.join("pki"))?;
    assert!(crate::profile::Profile::load(&dir).is_err());
    fs::write(dir.join("cluster.toml"), encoded)?;
    crate::profile::Profile::load(&dir)?;
    profile.node.nodes = Some(1);
    fs::write(dir.join("cluster.toml"), toml::to_string_pretty(&profile)?)?;
    assert!(crate::profile::Profile::load(&dir).is_err());
    Ok(())
}
