//! Resolve per-user profiles and validate their loopback ports and resource limits.

use crate::{cluster::Cluster, components::PORTS};
use anyhow::{Context, Result, bail, ensure};
use serde::{Deserialize, Serialize};
use std::{
    env, fs,
    path::{Path, PathBuf},
};

/// Optional scheduler ceilings. The worker bounds these against provider capacity.
#[derive(Debug, Clone, Copy, Default, PartialEq, Serialize, Deserialize, clap::Args)]
#[serde(deny_unknown_fields)]
pub struct NodeBudget {
    /// Local worker count. The default is one.
    #[arg(long,value_parser=clap::value_parser!(u32).range(1..))]
    pub nodes: Option<u32>,
    /// Maximum allocatable CPU in millicores (1000 is one CPU).
    #[arg(long,value_parser=clap::value_parser!(u32).range(1..))]
    pub node_cpu_millis: Option<u32>,
    /// Maximum allocatable workload memory in MiB.
    #[arg(long,value_parser=clap::value_parser!(u32).range(1..))]
    pub node_memory_mib: Option<u32>,
    /// Maximum Pods per node. Docker defaults to 110.
    #[arg(long,value_parser=clap::value_parser!(u32).range(1..))]
    pub max_pods: Option<u32>,
    /// Limit Pod slots by each node's CPU budget. Zero disables this limit.
    #[arg(long)]
    pub pods_per_core: Option<u32>,
}

impl NodeBudget {
    /// Returns the configured local worker count, defaulting to one.
    pub fn count(self) -> u32 {
        self.nodes.unwrap_or(1)
    }

    fn is_default(&self) -> bool {
        *self == Self::default()
    }

    /// Builds worker flags from the supplied scheduling limits.
    pub fn arguments(self) -> impl Iterator<Item = String> {
        [
            ("nodes", self.nodes),
            ("node-cpu-millis", self.node_cpu_millis),
            ("node-memory-mib", self.node_memory_mib),
            ("max-pods", self.max_pods),
            ("pods-per-core", self.pods_per_core),
        ]
        .into_iter()
        .filter_map(|(name, value)| value.map(|n| format!("--{name}={n}")))
    }
}

/// Per-worker settings. An omitted value uses the worker's default.
#[derive(Debug, Clone, Copy, Default, PartialEq, Serialize, Deserialize, clap::Args)]
#[serde(deny_unknown_fields)]
pub struct WorkerSettings {
    /// Network provider. Omit to select the compatible provider for the engine.
    #[arg(long, value_enum)]
    pub network: Option<crate::worker::Network>,
    /// Sustained API requests per second per client (default 50).
    #[arg(long, value_parser = clap::value_parser!(i32).range(1..))]
    pub kube_api_qps: Option<i32>,
    /// API client burst capacity (default 100).
    #[arg(long, value_parser = clap::value_parser!(i32).range(1..))]
    pub kube_api_burst: Option<i32>,
    /// Docker log files per container, including the active file (default 5).
    #[arg(long, value_parser = clap::value_parser!(i32).range(1..))]
    pub log_files: Option<i32>,
    /// PID limit per Docker workload container. Omit to inherit engine policy.
    #[arg(long, value_parser = clap::value_parser!(i32).range(1..))]
    pub docker_pids_limit: Option<i32>,
}

impl WorkerSettings {
    fn is_default(&self) -> bool {
        *self == Self::default()
    }

    /// Options used for both node operations and read-only resource reports.
    pub fn api_arguments(self) -> impl Iterator<Item = String> {
        [
            ("kube-api-qps", self.kube_api_qps),
            ("kube-api-burst", self.kube_api_burst),
        ]
        .into_iter()
        .filter_map(|(name, value)| value.map(|n| format!("--{name}={n}")))
    }

    /// Reject settings that the selected runtime cannot enforce.
    pub fn arguments(self, engine: crate::worker::Backend) -> Result<Vec<String>> {
        self.validate()?;
        ensure!(
            engine == crate::worker::Backend::Docker
                || (self.log_files.is_none() && self.docker_pids_limit.is_none()),
            "--log-files and --docker-pids-limit require Docker. Configure these policies in the external runtime."
        );
        let network = self.network.map(|name| name.argument(engine)).transpose()?;
        Ok(self
            .api_arguments()
            .chain(network)
            .chain(
                [
                    ("log-files", self.log_files),
                    ("docker-pids-limit", self.docker_pids_limit),
                ]
                .into_iter()
                .filter_map(|(name, value)| value.map(|n| format!("--{name}={n}"))),
            )
            .collect())
    }

    fn validate(&self) -> Result<()> {
        ensure!(
            [
                self.kube_api_qps,
                self.kube_api_burst,
                self.log_files,
                self.docker_pids_limit
            ]
            .into_iter()
            .flatten()
            .all(|v| v > 0),
            "API client rates, PID limits and log file counts must be positive"
        );
        Ok(())
    }
}

/// Profile creation options shared by argument parsing and validation.
#[derive(clap::Args)]
pub struct Create {
    name: String,
    /// Use the external Linux kubelets listed in a TOML inventory.
    #[arg(long,requires="linux_config",value_parser=["external"])]
    workers: Option<String>,
    /// Read and pin the SSH host keys and cluster network for external workers.
    #[arg(long, requires = "workers")]
    linux_config: Option<PathBuf>,
    #[arg(long)]
    api_port: Option<u16>,
    /// CPU cap for native Windows processes, in percent.
    #[arg(long)]
    cpu_percent: Option<u32>,
    /// Commit limit for native Windows processes, in MiB.
    #[arg(long)]
    memory_mib: Option<usize>,
    /// Maximum size per component log and retained container attempt.
    #[arg(long,default_value_t=10,value_parser=clap::value_parser!(u64).range(1..=256))]
    log_mib: u64,
    /// Maximum concurrent health probes across local nodes (default 16).
    #[arg(long, value_parser = clap::value_parser!(i64).range(1..))]
    probe_concurrency: Option<i64>,
    /// Record API mutation metadata in the private lab directory.
    #[arg(long)]
    audit: bool,
    #[command(flatten)]
    node: NodeBudget,
    #[command(flatten)]
    worker: WorkerSettings,

    #[command(flatten)]
    cri: crate::worker::CriConfig,
}

/// Persistent lab settings. An existing profile must agree with the API
/// address in its administrator kubeconfig.
#[derive(Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Profile {
    pub linux: Option<crate::linux::Inventory>,
    pub api_port: u16,
    pub etcd_port: u16,
    pub peer_port: u16,
    pub cpu_percent: Option<u32>,
    pub memory_mib: Option<usize>,
    pub log_mib: u64,
    pub probe_concurrency: Option<i64>,
    #[serde(default)]
    pub audit: bool,
    #[serde(default, skip_serializing_if = "NodeBudget::is_default")]
    pub node: NodeBudget,
    #[serde(default, skip_serializing_if = "WorkerSettings::is_default")]
    pub worker: WorkerSettings,
    #[serde(default, skip_serializing_if = "crate::worker::CriConfig::empty")]
    pub cri: crate::worker::CriConfig,
}

impl Default for Profile {
    fn default() -> Self {
        Self {
            linux: None,
            api_port: PORTS[0],
            etcd_port: PORTS[1],
            peer_port: PORTS[2],
            cpu_percent: None,
            memory_mib: None,
            log_mib: 10,
            probe_concurrency: None,
            audit: false,
            node: NodeBudget::default(),
            worker: WorkerSettings::default(),
            cri: Default::default(),
        }
    }
}

impl Profile {
    /// Returns ports in the same order as the default component port table.
    pub fn ports(&self) -> [u16; 3] {
        [self.api_port, self.etcd_port, self.peer_port]
    }
    /// Returns the HTTPS loopback address used in this profile’s kubeconfigs.
    pub fn endpoint(&self) -> String {
        format!("https://127.0.0.1:{}", self.api_port)
    }

    /// Loads and validates an existing profile. Labs without a profile file use
    /// the original default settings.
    pub fn load(dir: &Path) -> Result<Self> {
        let path = dir.join("cluster.toml");
        if !path.try_exists()? {
            ensure!(
                !dir.join("pki/linux").try_exists()?,
                "missing external profile. Restore cluster.toml"
            );
            return Ok(Self::default());
        }
        crate::private::validate_lab(dir)?;
        crate::renewal::recover(dir)?;
        let cfg: Self = toml::from_str(&fs::read_to_string(&path)?)
            .with_context(|| format!("read {}", path.display()))?;
        cfg.validate()?;
        if let Some(plan) = &cfg.linux {
            plan.verify(&dir.join("pki"))?;
        } else {
            ensure!(
                !dir.join("pki/linux").try_exists()?,
                "missing Linux inventory"
            );
        }
        let admin: serde_json::Value =
            serde_json::from_slice(&fs::read(dir.join("pki/admin.conf"))?)?;
        ensure!(
            admin["clusters"][0]["cluster"]["server"] == cfg.endpoint(),
            "API port changed. Restore the original port or create another cluster."
        );
        Ok(cfg)
    }

    fn validate(&self) -> Result<()> {
        ensure!(
            ![
                self.node.node_cpu_millis,
                self.node.node_memory_mib,
                self.node.max_pods
            ]
            .contains(&Some(0)),
            "node scheduling limits must be greater than zero"
        );
        ensure!(self.node.count() > 0, "nodes must be positive");
        if let Some(plan) = &self.linux {
            ensure!(
                self.worker.is_default()
                    && self.node.is_default()
                    && self.cri.empty()
                    && self.probe_concurrency.is_none(),
                "configure external worker resources and runtime on Linux"
            );
            plan.validate(self.api_port)?;
        }
        self.worker.validate()?;
        ensure!(
            [self.node.max_pods, self.node.pods_per_core]
                .into_iter()
                .flatten()
                .all(|n| i32::try_from(n).is_ok()),
            "Pod counts must fit a Kubernetes int32"
        );
        ensure!(
            self.probe_concurrency.is_none_or(|n| n > 0),
            "probe_concurrency must be positive"
        );
        self.cri.validate(&self.node)?;
        let mut ports = self.ports();
        ports.sort();
        ensure!(
            ports[0] >= 1024 && ports[0] != ports[1] && ports[1] != ports[2],
            "choose three distinct ports above 1023"
        );
        ensure!(
            (1..=100).contains(&self.cpu_percent.unwrap_or(100)),
            "cpu_percent must be 1 to 100"
        );
        ensure!(
            (1024..=1048576).contains(&self.memory_mib.unwrap_or(1024)),
            "memory_mib must be 1024 to 1048576"
        );
        ensure!(
            (1..=256).contains(&self.log_mib),
            "log_mib must be 1 to 256"
        );
        Ok(())
    }
}

fn local() -> Result<PathBuf> {
    Ok(PathBuf::from(
        env::var_os("LOCALAPPDATA").context("missing LOCALAPPDATA")?,
    ))
}

fn root() -> Result<PathBuf> {
    Ok(local()?.join("winKubeProfiles"))
}

fn valid_name(name: &str) -> Result<()> {
    ensure!(
        !name.is_empty()
            && name.len() <= 40
            && name.starts_with(|c: char| c.is_ascii_lowercase())
            && name
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-'),
        "use 1 to 40 lowercase letters, digits or hyphens, starting with a letter"
    );
    Ok(())
}

fn current() -> Result<String> {
    let path = root()?.join("current");
    if path.try_exists()? {
        Ok(fs::read_to_string(path)?)
    } else {
        Ok("default".into())
    }
}

/// Returns the state path and whether it belongs to the default lab.
/// An explicit name takes precedence over the stored selection.
pub fn resolve(name: Option<String>) -> Result<(PathBuf, bool)> {
    let name = match name {
        Some(v) => v,
        None => current()?,
    };
    valid_name(&name)?;
    if name == "default" {
        return Ok((local()?.join("winKube"), true));
    }
    let path = root()?.join(format!("lab-{name}"));
    ensure!(
        path.join("cluster.toml").is_file(),
        "unknown cluster: {name}"
    );
    Ok((path, false))
}

/// Publishes the selected profile by renaming a completed temporary file.
pub fn select(name: String) -> Result<()> {
    resolve(Some(name.clone()))?;
    let root = root()?;
    fs::create_dir_all(&root)?;
    let tmp = root.join(format!("current-{}", std::process::id()));
    fs::write(&tmp, &name)?;
    fs::rename(tmp, root.join("current"))?;
    println!("Selected {name}. Use winkube kubectl for this cluster.");
    Ok(())
}

fn profiles() -> Result<Vec<(String, Profile)>> {
    let mut all = vec![("default".to_owned(), Profile::default())];
    if root()?.try_exists()? {
        for entry in fs::read_dir(root()?)? {
            let entry = entry?;
            if let Some(name) = entry.file_name().to_string_lossy().strip_prefix("lab-")
                && entry.path().join("cluster.toml").is_file()
            {
                all.push((name.to_owned(), Profile::load(&entry.path())?));
            }
        }
    }
    all.sort_by(|a, b| a.0.cmp(&b.0));
    Ok(all)
}

/// Find the other saved Service address with the longest common prefix.
/// Any aligned IPv4 subnet that excludes this address excludes all others.
/// Use the state path so a detached supervisor sees the same registry.
pub(crate) fn nearest_service(dir: &Path) -> Result<Option<(String, std::net::Ipv4Addr)>> {
    let Some(parent) = dir.parent() else {
        return Ok(None);
    };
    let folder = dir.file_name().and_then(|s| s.to_str()).unwrap_or("");
    let (registry, current) = if folder.eq_ignore_ascii_case("winkube") {
        (parent.join("winKubeProfiles"), "default")
    } else if let Some(name) = folder.strip_prefix("lab-")
        && parent
            .file_name()
            .is_some_and(|v| v.eq_ignore_ascii_case("winKubeProfiles"))
    {
        (parent.to_owned(), name)
    } else {
        return Ok(None);
    };
    if !registry.try_exists()? {
        return Ok(None);
    }
    let Some(address) = saved_service(dir)? else {
        return Ok(None);
    };
    let mut others = Vec::new();
    if current != "default"
        && let Some(root) = registry.parent()
        && let Some(default) = saved_service(&root.join("winKube"))?
    {
        others.push(("default".to_owned(), default));
    }
    for entry in fs::read_dir(registry)? {
        let entry = entry?;
        let file = entry.file_name();
        let Some(name) = file.to_str().and_then(|s| s.strip_prefix("lab-")) else {
            continue;
        };
        if name.eq_ignore_ascii_case(current)
            || !entry.file_type()?.is_dir()
            || !entry.path().join("cluster.toml").try_exists()?
        {
            continue;
        }
        valid_name(name)?;
        if let Some(other) = saved_service(&entry.path())? {
            others.push((name.to_owned(), other));
        }
    }
    Ok(others
        .into_iter()
        .min_by_key(|(_, ip)| u32::from(*ip) ^ u32::from(address)))
}

fn parse_service(value: &str) -> Result<std::net::Ipv4Addr> {
    let (ip, _) = value
        .trim()
        .split_once('/')
        .context("invalid Service range")?;
    Ok(ip.parse()?)
}

fn saved_service(dir: &Path) -> Result<Option<std::net::Ipv4Addr>> {
    let path = dir.join("pki/service-cidr");
    if !path.try_exists()? {
        return Ok(None);
    }
    parse_service(&fs::read_to_string(path)?).map(Some)
}

/// Lists available profiles and marks the current selection.
pub fn list() -> Result<()> {
    let current = current()?;
    for (name, cfg) in profiles()? {
        let marker = if name == current { "*" } else { " " };
        println!("{marker} {name}   {}", cfg.endpoint());
    }
    Ok(())
}

/// Initializes a named lab and its credentials without changing the selection.
pub fn create(options: &Create) -> Result<()> {
    let name = &options.name;
    valid_name(name)?;
    ensure!(name != "default", "default is reserved");
    let root = root()?;
    fs::create_dir_all(&root)?;
    let lock = fs::OpenOptions::new()
        .create(true)
        .truncate(false)
        .write(true)
        .open(root.join("profiles.lock"))?;
    lock.try_lock()
        .context("another cluster is being created")?;
    let path = root.join(format!("lab-{name}"));
    ensure!(!path.try_exists()?, "cluster {name} already exists");
    let existing = profiles()?;
    let used: Vec<_> = existing.iter().flat_map(|(_, p)| p.ports()).collect();
    let available = |base: u16| {
        (1024..=65533).contains(&base)
            && (base..=base + 2).all(|p| !used.contains(&p))
            && existing
                .iter()
                .all(|(_, p)| p.api_port % 16384 != base % 16384)
    };
    let base = match options.api_port {
        Some(v) if available(v) => v,
        Some(_) => bail!("choose three consecutive free ports and a distinct network slot"),
        // Prefer a Service range with the shortest shared prefix. This
        // leaves room for growth without assuming a provider's pool size.
        None => (17000..49000)
            .step_by(3)
            .filter(|p| available(*p))
            .min_by_key(|p| {
                existing
                    .iter()
                    .map(|(_, cfg)| ((cfg.api_port % 16384) ^ (*p % 16384)).leading_zeros())
                    .max()
            })
            .context("no available port range")?,
    };
    let cfg = Profile {
        linux: options
            .linux_config
            .as_deref()
            .map(crate::linux::Inventory::read)
            .transpose()?,
        api_port: base,
        etcd_port: base + 1,
        peer_port: base + 2,
        cpu_percent: options.cpu_percent,
        memory_mib: options.memory_mib,
        log_mib: options.log_mib,
        probe_concurrency: options.probe_concurrency,
        audit: options.audit,
        node: options.node,
        worker: options.worker,
        cri: options.cri.clone(),
    };
    cfg.validate()?;
    let staging = root.join(format!(
        "new-{}",
        time::OffsetDateTime::now_utc().unix_timestamp_nanos()
    ));
    let cluster = Cluster::open_at(staging.clone(), &cfg.endpoint())?;
    if let Some(plan) = &cfg.linux {
        plan.initialize(&staging.join("pki"))?;
    }
    fs::write(staging.join("cluster.toml"), toml::to_string_pretty(&cfg)?)?;
    drop(cluster);
    fs::rename(staging, &path)?;
    println!(
        "Created {name} at {}. Run winkube use {name}.",
        path.display()
    );
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn closest_saved_service_is_independent_of_start_order() -> Result<()> {
        let temp = tempfile::tempdir()?;
        let registry = temp.path().join("winKubeProfiles");
        for (name, port) in [("left", 17000), ("right", 17003), ("far", 19870)] {
            let dir = registry.join(format!("lab-{name}"));
            fs::create_dir_all(dir.join("pki"))?;
            fs::write(dir.join("cluster.toml"), "")?;
            fs::write(
                dir.join("pki/service-cidr"),
                crate::credentials::service_range(port).0,
            )?;
        }
        for (name, other) in [("left", "right"), ("right", "left")] {
            let dir = registry.join(format!("lab-{name}"));
            assert_eq!(nearest_service(&dir)?.unwrap().0, other);
        }
        assert!(nearest_service(temp.path())?.is_none());
        fs::remove_file(registry.join("lab-left/cluster.toml"))?;
        fs::remove_file(registry.join("lab-right/cluster.toml"))?;
        assert!(nearest_service(&registry.join("lab-far"))?.is_none());
        fs::create_dir_all(temp.path().join("winKube/pki"))?;
        fs::write(
            temp.path().join("winKube/pki/service-cidr"),
            crate::credentials::service_range(PORTS[0]).0,
        )?;
        assert_eq!(
            nearest_service(&registry.join("lab-far"))?.unwrap().0,
            "default"
        );
        Ok(())
    }

    #[test]
    fn reject_ambiguous_paths() {
        for name in ["", "..", "C:", "a/b", "a\\b", "White", "-ab"] {
            assert!(valid_name(name).is_err());
        }
        assert!(valid_name("lab-2").is_ok());
    }
    #[test]
    fn unknown_options_fail_closed() {
        let doc = toml::to_string(&Profile::default()).unwrap();
        assert!(toml::from_str::<Profile>(&format!("{doc}\nmemry_mib=1024")).is_err());
    }

    #[test]
    fn earlier_profiles_keep_auditing_off() {
        let old = "api_port=16443\netcd_port=12379\npeer_port=12380\nlog_mib=4";
        let profile: Profile = toml::from_str(old).unwrap();
        assert!(!profile.audit);
        assert_eq!(profile.log_mib, 4);
        assert_eq!(profile.probe_concurrency, None);
        assert_eq!(profile.worker, WorkerSettings::default());
        assert_eq!(profile.node.pods_per_core, None);
        assert_eq!(Profile::default().log_mib, 10);
    }

    #[test]
    fn worker_limits_preserve_runtime_ownership() {
        use crate::worker::Backend;
        let old = "api_port=16443\netcd_port=12379\npeer_port=12380\nlog_mib=4";
        let options = format!(
            "{old}\n[node]\nmax_pods=220\npods_per_core=3\n[worker]\nkube_api_qps=30\nkube_api_burst=60\nlog_files=2\ndocker_pids_limit=512"
        );
        let cfg: Profile = toml::from_str(&options).unwrap();
        cfg.validate().unwrap();
        assert_eq!(
            cfg.node.arguments().collect::<Vec<_>>(),
            ["--max-pods=220", "--pods-per-core=3"]
        );
        assert_eq!(
            cfg.worker.arguments(Backend::Docker).unwrap(),
            [
                "--kube-api-qps=30",
                "--kube-api-burst=60",
                "--log-files=2",
                "--docker-pids-limit=512"
            ]
        );
        assert!(cfg.worker.arguments(Backend::Cri).is_err());
        let shared = WorkerSettings {
            log_files: None,
            docker_pids_limit: None,
            ..cfg.worker
        };
        assert_eq!(
            shared.arguments(Backend::Cri).unwrap(),
            ["--kube-api-qps=30", "--kube-api-burst=60"]
        );
        for name in [
            "kube_api_qps",
            "kube_api_burst",
            "log_files",
            "docker_pids_limit",
        ] {
            let bad: Profile = toml::from_str(&format!("{old}\n[worker]\n{name}=0")).unwrap();
            assert!(bad.validate().is_err(), "{name}");
        }
    }

    #[test]
    fn probe_concurrency_is_a_positive_cluster_setting() {
        use crate::{lifecycle::Lab, worker::Backend};
        use clap::Parser;

        let mut lab = Lab {
            profile: Profile::default(),
            backend: None,
            bin: PathBuf::new(),
            dir: PathBuf::new(),
        };
        assert!(lab.runtime_arguments(Backend::Docker).unwrap().is_empty());
        for limit in [-1, 0, 1, 16, 64, i64::MAX] {
            let value = limit.to_string();
            let parsed = crate::Cli::try_parse_from([
                "winkube",
                "create",
                "dev",
                "--probe-concurrency",
                &value,
            ]);
            assert_eq!(parsed.is_ok(), limit > 0);
            lab.profile.probe_concurrency = Some(limit);
            let doc = toml::to_string(&lab.profile).unwrap();
            lab.profile = toml::from_str(&doc).unwrap();
            assert_eq!(lab.profile.validate().is_ok(), limit > 0);
            if limit > 0 {
                assert_eq!(
                    lab.runtime_arguments(Backend::Docker).unwrap(),
                    [format!("--probe-concurrency={limit}")]
                );
            }
        }
    }

    #[test]
    fn node_budget_round_trip() {
        let mut config = Profile::default();
        assert_eq!(config.node.arguments().count(), 0);
        assert!(!toml::to_string(&config).unwrap().contains("[node]"));
        config.node = NodeBudget {
            nodes: None,
            node_cpu_millis: Some(750),
            node_memory_mib: Some(256),
            max_pods: Some(3),
            pods_per_core: None,
        };
        let saved: Profile = toml::from_str(&toml::to_string(&config).unwrap()).unwrap();
        assert_eq!(
            saved.node.arguments().collect::<Vec<_>>(),
            [
                "--node-cpu-millis=750",
                "--node-memory-mib=256",
                "--max-pods=3"
            ]
        );
        assert!(saved.cpu_percent.is_none() && saved.memory_mib.is_none());
        config.node.max_pods = Some(0);
        assert!(config.validate().is_err());
    }

    #[test]
    fn worker_count_is_checked() {
        let mut config = Profile::default();
        assert_eq!(config.node.count(), 1);
        for n in [0, 1, 2, 8, 9, 256] {
            config.node.nodes = Some(n);
            assert_eq!(config.validate().is_ok(), n > 0);
        }
    }

    #[test]
    fn limits_and_ports_are_checked() {
        let mut cfg = Profile::default();
        assert!(cfg.validate().is_ok());
        cfg.cpu_percent = Some(0);
        assert!(cfg.validate().is_err());
        cfg.cpu_percent = Some(10);
        cfg.memory_mib = Some(64);
        assert!(cfg.validate().is_err());
        cfg.memory_mib = None;
        cfg.etcd_port = cfg.api_port;
        assert!(cfg.validate().is_err());
    }
}
