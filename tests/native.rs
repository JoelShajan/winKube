//! Run with cargo test --test native -- --ignored --nocapture after the native build.
use anyhow::{Context, Result, bail, ensure};
use serde_json::{Value, json};
use std::{
    fs,
    io::Write,
    path::{Path, PathBuf},
    process::{Child, Command, Stdio},
    thread::sleep,
    time::{Duration, Instant},
};

struct Lab {
    supervisor: Child,
    state: PathBuf,
    bin: PathBuf,
}

impl Lab {
    fn start(root: &Path) -> Result<Self> {
        let bin = std::env::var_os("WINKUBE_TEST_BIN")
            .map(PathBuf::from)
            .unwrap_or_else(|| PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("target/native"));
        let state = root.join("test cluster");
        if !state.exists() {
            let created = Command::new(env!("CARGO_BIN_EXE_winkube"))
                .env("LOCALAPPDATA", root)
                .args(["create", "native", "--api-port", "18320"])
                .status()?;
            ensure!(created.success(), "create isolated test profile");
            fs::rename(root.join("winKubeProfiles/lab-native"), &state)?;
        }
        let supervisor = Command::new(env!("CARGO_BIN_EXE_winkube"))
            .args(["up", "--foreground"])
            .arg("--bin-dir")
            .arg(&bin)
            .arg("--state")
            .arg(&state)
            .spawn()?;
        let mut lab = Self {
            supervisor,
            state,
            bin,
        };
        lab.wait(&["get", "--raw=/readyz"], |s| s == "ok")
            .inspect_err(|_| lab.diagnostics())?;
        Ok(lab)
    }

    fn check_authentication(&self) -> Result<()> {
        // An empty user prompts interactively. Supply a dummy token so the
        // server actually receives and rejects the request.
        let dir = self.state.join("pki");
        let mut config: Value = serde_json::from_slice(&fs::read(dir.join("admin.conf"))?)?;
        config["users"][0]["user"] = json!({"token":"invalid-test-token"});
        let path = dir.join("unauthenticated.conf");
        fs::write(&path, serde_json::to_vec(&config)?)?;
        let result = Command::new(self.bin.join("kubectl.exe"))
            .arg("--kubeconfig")
            .arg(path)
            .args(["--request-timeout=4s", "get", "--raw=/api/v1/namespaces"])
            .env("NO_PROXY", "127.0.0.1,localhost")
            .stdin(Stdio::null())
            .output()?;
        let message = String::from_utf8_lossy(&result.stderr);
        ensure!(
            !result.status.success()
                && (message.contains("Unauthorized") || message.contains("logged in")),
            "expected an authentication failure, got {result:?}"
        );
        Ok(())
    }

    fn kubectl(&self, args: &[&str], input: Option<Value>) -> Result<String> {
        let mut child = Command::new(self.bin.join("kubectl.exe"))
            .arg("--kubeconfig")
            .arg(self.state.join("pki/admin.conf"))
            .arg("--cache-dir")
            .arg(self.state.join("cache"))
            .arg("--request-timeout=4s")
            .args(args)
            .env("NO_PROXY", "127.0.0.1,localhost")
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()?;
        if let Some(value) = input {
            child
                .stdin
                .take()
                .context("kubectl stdin")?
                .write_all(&serde_json::to_vec(&value)?)?;
        }
        let output = child.wait_with_output()?;
        ensure!(
            output.status.success(),
            "kubectl {args:?}: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        Ok(String::from_utf8(output.stdout)?.trim().to_owned())
    }

    fn wait(&mut self, args: &[&str], ready: impl Fn(&str) -> bool) -> Result<String> {
        let deadline = Instant::now() + Duration::from_secs(150);
        loop {
            if let Some(status) = self.supervisor.try_wait()? {
                bail!("supervisor exited with {status}");
            }
            let result = self.kubectl(args, None);
            if let Ok(value) = &result
                && ready(value)
            {
                return Ok(value.clone());
            }
            ensure!(Instant::now() < deadline, "timeout {args:?}: {result:?}");
            sleep(Duration::from_millis(500));
        }
    }

    fn diagnostics(&self) {
        for name in [
            "etcd",
            "kube-apiserver",
            "kube-controller-manager",
            "kube-scheduler",
        ] {
            if let Ok(text) = fs::read_to_string(self.state.join(format!("{name}.log"))) {
                eprintln!("--- {name} ---");
                for line in text
                    .lines()
                    .rev()
                    .take(10)
                    .collect::<Vec<_>>()
                    .into_iter()
                    .rev()
                {
                    eprintln!("{line}");
                }
            }
        }
    }
}

impl Drop for Lab {
    fn drop(&mut self) {
        // Simulate a crash. The Windows job must release all child processes.
        let _ = self.supervisor.kill();
        let _ = self.supervisor.wait();
        if !std::thread::panicking() {
            sleep(Duration::from_millis(500));
        }
    }
}

#[test]
#[ignore = "requires native binaries and exclusive use of the local cluster ports"]
fn native_control_plane() -> Result<()> {
    let root = tempfile::tempdir()?;
    let mut lab = Lab::start(root.path())?;
    if let Err(error) = exercise(&mut lab) {
        lab.diagnostics();
        return Err(error);
    }
    let proxy = fs::read(lab.state.join("pki/metrics/proxy.crt"))?;
    drop(lab);
    let mut restarted = Lab::start(root.path())?;
    ensure!(
        proxy == fs::read(restarted.state.join("pki/metrics/proxy.crt"))?,
        "restart replaced the aggregation client"
    );
    restarted.wait(&["get", "deployment/probe", "-o", "name"], |s| {
        s == "deployment.apps/probe"
    })?;
    drop(restarted);
    root.close()?;
    Ok(())
}

fn exercise(lab: &mut Lab) -> Result<()> {
    lab.check_authentication()?;
    let version = lab.kubectl(&["get", "--raw=/version"], None)?;
    ensure!(
        serde_json::from_str::<Value>(&version)?["gitVersion"] == "v1.37.4",
        "{version}"
    );
    lab.wait(&["get", "sa/default"], |s| s.contains("default"))?;
    // Extension servers read this ConfigMap even when no local worker exists.
    let auth = lab.wait(
        &[
            "get",
            "configmap/extension-apiserver-authentication",
            "-n",
            "kube-system",
            "-o",
            "json",
        ],
        |s| s.contains("requestheader-client-ca-file"),
    )?;
    let data = &serde_json::from_str::<Value>(&auth)?["data"];
    let ca = fs::read_to_string(lab.state.join("pki/metrics/ca.crt"))?;
    // The API server normalizes PEM line endings when it publishes the CA.
    let published = data["requestheader-client-ca-file"]
        .as_str()
        .context("missing proxy CA")?;
    ensure!(published.lines().eq(ca.lines()), "wrong aggregation CA");
    let names: Vec<String> = serde_json::from_str(
        data["requestheader-allowed-names"]
            .as_str()
            .context("missing proxy names")?,
    )?;
    ensure!(
        names == ["winkube-metrics-proxy"],
        "wrong aggregation client"
    );
    let clients = data["client-ca-file"]
        .as_str()
        .context("missing client CA")?;
    ensure!(
        !clients.lines().eq(ca.lines()),
        "shared API client and proxy CA"
    );
    ensure!(
        lab.kubectl(&["get", "nodes", "-o", "name"], None)?
            .is_empty(),
        "unexpected node"
    );
    lab.kubectl(
        &[
            "create",
            "deployment",
            "probe",
            "--image=example.invalid/probe:1",
        ],
        None,
    )?;
    let pod = lab.wait(&["get", "pods", "-l", "app=probe", "-o", "name"], |s| {
        s.starts_with("pod/")
    })?;
    let object: Value = serde_json::from_str(&lab.kubectl(&["get", &pod, "-o", "json"], None)?)?;
    ensure!(
        object["metadata"]["ownerReferences"][0]["kind"] == "ReplicaSet",
        "pod must be owned by a ReplicaSet"
    );
    ensure!(
        object["status"]["phase"] == "Pending" && object["spec"]["nodeName"].is_null(),
        "pod must remain unscheduled without a worker"
    );
    // Only this disposable cluster has a synthetic Node. It has no kubelet.
    lab.kubectl(
        &["create", "-f", "-"],
        Some(json!({
            "apiVersion":"v1", "kind":"Node", "metadata":{"name":"fixture"}
        })),
    )?;
    let capacity = json!({"cpu":"2","memory":"2Gi","pods":"10"});
    let status = json!({"status":{
        "capacity":capacity, "allocatable":capacity,
        "conditions":[{"type":"Ready","status":"True","reason":"TestOnly"}]
    }});
    lab.kubectl(
        &[
            "patch",
            "node/fixture",
            "--subresource=status",
            "--type=merge",
            "-p",
            &status.to_string(),
        ],
        None,
    )?;
    lab.wait(&["get", &pod, "-o", "jsonpath={.spec.nodeName}"], |s| {
        s == "fixture"
    })?;
    println!("The upstream scheduler bound {pod} to the fixture.");
    Ok(())
}
