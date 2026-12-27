# winKube

Run a local Kubernetes control plane directly on Windows. A Rust program starts the upstream components as Windows processes. You can use the supplied `kubectl.exe` from PowerShell.

**Project A is experimental.** This build has no worker. The API accepts workloads and controllers can create Pods. Pods stay Pending until a worker exists. Project B, [winELF](https://github.com/JoelShajan/winELF), will address Linux execution separately.

Upstream [Kubernetes supports the control plane on Linux](https://kubernetes.io/docs/concepts/windows/intro/). Use this Windows build only for local development. Keep production credentials and sensitive data out of the lab.

## Build

Use Windows 11 x64 with PowerShell 7. Install stable Rust for the MSVC target with the Visual Studio C++ build tools and Windows SDK. Install Go 1.21 or later with automatic toolchain downloads enabled. The script selects Go 1.26.10.

From the repository root, run this command.

```powershell
./scripts/build.ps1
```

The first build needs network access. It compiles Kubernetes v1.37.4 and etcd v3.7.0 from source. Keep the executables together in `target/native`. The control plane runs without Docker, WSL or a VM.

## Start the control plane

```powershell
./target/native/winkube.exe up
```

Wait for the API readiness message. Leave the terminal open. In a second PowerShell terminal, set the kubeconfig for this session.

```powershell
$env:KUBECONFIG = Join-Path $env:LOCALAPPDATA 'winKube/pki/admin.conf'
$kubectl = './target/native/kubectl.exe'
& $kubectl get --raw=/readyz
& $kubectl get nodes
```

A new cluster has no nodes. To inspect the controller behavior, create a Deployment.

```powershell
& $kubectl create deployment demo --image=example.invalid/demo:1
& $kubectl get deployment,replicaset,pod
& $kubectl describe pod -l app=demo
& $kubectl delete deployment demo
```

The example uses a placeholder image. It does not start a container. Press Ctrl+C in the first terminal to stop the control plane. Close the second terminal to discard its environment change.

## Cluster state

The default directory is `%LOCALAPPDATA%\winKube`. Pass `--state <new-directory>` to create a separate lab. Use a trusted local path with an existing parent. The launcher prints the path to the admin kubeconfig. Keep that directory private. It contains cluster administrator keys and the etcd database.

The supervisor reuses the database on restart. Component logs in the state directory cover the latest run. Certificates have a one-year lifetime. Automatic renewal is outside this milestone. For a new lab, use a new state directory.

Only one local cluster can use the fixed ports at a time. Keep TCP ports 16443, 12379 and 12380 free. winKube leaves your default kubeconfig unchanged.

## Verify a change

```powershell
cargo fmt --check
cargo clippy --locked --all-targets -- -D warnings
cargo test --locked
./scripts/build.ps1
cargo test --locked --test native -- --ignored --nocapture
```

Stop any running winKube instance before the last two commands. The native test uses temporary state. It checks that the API rejects an invalid token. It verifies that a Deployment produces a Pod through a ReplicaSet. The Pod must remain Pending until the test adds a synthetic Node. The test verifies the binding and checks that the Deployment survives supervisor termination.

See [architecture](ARCHITECTURE.md), [decisions](DECISIONS.md) and [development rules](AGENTS.md).

## License

[Apache-2.0](LICENSE). This repository builds third-party programs from source. Their upstream licenses apply.
