# winKube

winKube is an open-source Kubernetes control plane that runs directly on Windows. Use it to learn Kubernetes or test manifests with a local API server. You can follow a Deployment as it creates a ReplicaSet and Pods.

The control plane runs as native Windows processes. You do not need Docker, WSL or a virtual machine.

[Download for Windows x64](https://github.com/JoelShajan/winKube/releases/tag/v0.3.0) · [Build from source](CONTRIBUTING.md) · [Apache License 2.0](LICENSE)

## Install on Windows 11 x64

Download [the offline installer](https://github.com/JoelShajan/winKube/releases/download/v0.3.0/winKube-0.3.0-windows-x64-setup.exe). Check the SHA-256 value against the release. Run it from PowerShell.

```powershell
.\winKube-0.3.0-windows-x64-setup.exe
```

Open a new terminal and run `winkube up`. If PATH has not refreshed, sign out and back in. On a clean profile, `kubectl cluster-info` connects to winKube. If you already have a kubeconfig, use `winkube kubectl cluster-info` to keep your current context.

To upgrade, stop winKube and run the new installer. Use the installer with `--rollback` to switch back one version or `--uninstall` to remove the programs from your user account. Both commands retain cluster data and kubeconfig files.

## Portable ZIP

1. Download `winKube-0.3.0-windows-x64.zip` on Windows 11 x64.
2. Extract the ZIP and open PowerShell in the extracted folder.
3. Start the control plane.

```powershell
.\winkube.exe up
```

When the API is ready, run this command in the same window.

```powershell
.\winkube.exe kubectl get --raw=/readyz
```

The API returns `ok`. The bundled client uses the lab configuration. Your default kubeconfig stays unchanged.

## Inspect a Deployment

```powershell
.\winkube.exe kubectl create deployment demo --image=nginx:alpine
.\winkube.exe kubectl get deployment,replicaset,pod
.\winkube.exe kubectl describe pod -l app=demo
```

The Pod stays **Pending**. This preview has no worker node to run containers. Check the Events section for the scheduler's explanation.

Remove the example when you finish.

```powershell
.\winkube.exe kubectl delete deployment demo
```

## Manage the cluster

| Command | Effect |
|---|---|
| `winkube up` | Start in the background. Use `--foreground` for a console session. |
| `winkube status` | Check the API and list the processes. |
| `winkube restart` | Restart with the current database. |
| `winkube down` | Stop and retain the data. |
| `winkube doctor` | Check the installation and port availability. |
| `winkube logs kube-apiserver --tail 20` | Show recent API logs. |
| `winkube reset --yes` | Archive a stopped database in the state folder. The next start creates an empty cluster. |

Use `.\winkube.exe` in the extracted folder if winKube is outside your PATH.

winKube stores cluster data, logs and administrator keys in `%LOCALAPPDATA%\winKube`. Keep this folder private. For a separate lab, use `--state` with a new directory and use the kubeconfig path printed at startup.

If startup fails, check that loopback ports `16443`, `12379` and `12380` are free. Only one instance can run at a time.

## Compatibility

The Windows x64 preview includes Kubernetes and kubectl v1.37.4 with etcd v3.7.0. Use it for local development. Upstream [Kubernetes supports Linux control planes](https://kubernetes.io/docs/concepts/windows/intro/).
