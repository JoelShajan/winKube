# winKube

winKube is an open-source Kubernetes control plane that runs directly on Windows. Use it to learn Kubernetes or test manifests with a local API server. You can follow a Deployment as it creates a ReplicaSet and Pods.

The control plane runs as native Windows processes. You do not need Docker, WSL or a virtual machine.

[Download for Windows x64](https://github.com/JoelShajan/winKube/releases/tag/v0.1.0) · [Build from source](CONTRIBUTING.md) · [Apache License 2.0](LICENSE)

## Get started

1. Download `winKube-0.1.0-windows-x64.zip` on Windows 11 x64.
2. Extract the ZIP and open PowerShell in the extracted folder.
3. Start the control plane.

```powershell
.\winkube.exe up
```

Wait for `API ready`. Open a second PowerShell window in the same folder. Connect the included kubectl to the local cluster.

```powershell
$env:KUBECONFIG = Join-Path $env:LOCALAPPDATA 'winKube/pki/admin.conf'
.\kubectl.exe get --raw=/readyz
```

The API returns `ok`. Your default kubeconfig stays unchanged.

## Inspect a Deployment

```powershell
.\kubectl.exe create deployment demo --image=nginx:alpine
.\kubectl.exe get deployment,replicaset,pod
.\kubectl.exe describe pod -l app=demo
```

The Pod stays **Pending**. This preview has no worker node to run containers. Check the Events section for the scheduler's explanation.

Remove the example when you finish.

```powershell
.\kubectl.exe delete deployment demo
```

## Stop and restart

Press Ctrl+C in the first window. Run `.\winkube.exe up` again to reopen the same cluster. Close the second window to clear the session setting.

winKube stores cluster data, logs and administrator keys in `%LOCALAPPDATA%\winKube`. Keep this folder private. For a separate lab, use `--state` with a new directory and use the kubeconfig path printed at startup.

If startup fails, check that loopback ports `16443`, `12379` and `12380` are free. Only one instance can run at a time.

## Compatibility

The Windows x64 preview includes Kubernetes and kubectl v1.37.4 with etcd v3.7.0. Use it for local development. Upstream [Kubernetes supports Linux control planes](https://kubernetes.io/docs/concepts/windows/intro/).
