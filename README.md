# winKube

winKube is an open-source Kubernetes control plane that runs directly on Windows. Use kubectl to deploy Nginx, watch the scheduler assign Pods and scale the Deployment.

The optional Docker worker runs Linux containers through Docker Desktop. The Kubernetes control plane runs as native Windows processes. You can start it without Docker with `winkube up`.

[Download for Windows x64](https://github.com/JoelShajan/winKube/releases/tag/v0.5.0) · [Build from source](CONTRIBUTING.md) · [Apache License 2.0](LICENSE)

## Install on Windows 11 x64

Download [the offline installer](https://github.com/JoelShajan/winKube/releases/download/v0.5.0/winKube-0.5.0-windows-x64-setup.exe) or extract `winKube-0.5.0-windows-x64.zip`. Verify the download against SHA256SUMS. The preview binaries are unsigned.

Stop any older instance before upgrading. The installer adds winKube to your user PATH. Open a new terminal after installation. Use the installer with `--rollback` to restore the previous version or `--uninstall` to remove the programs. Both commands retain cluster data.

## Deploy Nginx

Start Docker Desktop in Linux container mode. Select the local Docker context. The first run needs access to Docker Hub. The commands below use the portable ZIP. Open PowerShell in the extracted folder. For an installed copy, omit the `.\` prefix.

```powershell
.\winkube.exe --cluster default up --engine docker
$env:KUBECONFIG = Join-Path $env:LOCALAPPDATA 'winKube/pki/admin.conf'
.\kubectl.exe create deployment nginx --image=nginx:alpine
.\kubectl.exe rollout status deployment/nginx
```

Forward the Pod's HTTP port to your computer.

```powershell
.\kubectl.exe port-forward deployment/nginx 8080:80
```

Open [http://localhost:8080](http://localhost:8080). When you see the Nginx welcome page, press Ctrl+C in PowerShell to stop forwarding. The Deployment continues running.

```powershell
.\kubectl.exe logs deployment/nginx --tail=20
.\kubectl.exe scale deployment/nginx --replicas=3
.\kubectl.exe rollout status deployment/nginx
.\kubectl.exe get pods
```

Expect three ready Pods. To remove the Deployment and stop the cluster, run these commands.

```powershell
.\kubectl.exe delete deployment nginx
.\winkube.exe --cluster default down
```

Close this PowerShell window to discard the session's kubeconfig setting.

## What the preview supports

The worker supports a single stock `nginx:alpine` container per Pod on TCP port 80. It uses a pinned image digest. Kubernetes manages the Deployment and ReplicaSet. The worker checks HTTP readiness and replaces failed containers.

Use port forwarding to reach Nginx. This preview has no Service network, volume support, shell access or general-purpose kubelet. A Pod with an unsupported image or custom command stays Pending with `UnsupportedSpec`. Check `winkube logs winkube-worker` for worker diagnostics.

Use `winkube hello` for a separate one-use Docker smoke test.

## Manage the cluster

| Command | Effect |
|---|---|
| `winkube up` | Start in the background. Use `--foreground` for a console session. |
| `winkube status` | Check the API and list the processes. |
| `winkube restart` | Restart with the current database and active worker. |
| `winkube down` | Remove managed containers and stop. Cluster data stays on disk. |
| `winkube doctor` | Check the installation and port availability. |
| `winkube logs kube-apiserver --tail 20` | Show recent API logs. |
| `winkube reset --yes` | Archive a stopped database in the state folder. The next start creates an empty cluster. |

Use `.\winkube.exe` in the extracted folder if winKube is outside your PATH.

Use `up --engine docker` again after `down`. Switching a running control-plane-only cluster to Docker restarts it.

winKube stores cluster data, logs and administrator keys in `%LOCALAPPDATA%\winKube`. Keep this folder private. For a separate lab, use `--state` with a new directory and use the kubeconfig path printed at startup.

If startup fails, check that loopback ports `16443`, `12379` and `12380` are free. Named profiles can run on different ports.

## Separate labs

Each named cluster has its own database and certificates. To run two clusters at once, give them different ports. winKube assigns the next available range in its profile list unless you specify one.

```powershell
winkube create lesson --api-port 18001 --cpu-percent 50 --memory-mib 2048
winkube use lesson
winkube up
winkube list
winkube kubectl cluster-info
winkube down
winkube use default
```

`use` selects a cluster for winKube commands. It leaves your external kubectl context unchanged. Use `winkube --cluster lesson status` to check another cluster without switching.

The profile is in `%LOCALAPPDATA%\winKubeProfiles\lab-lesson\cluster.toml`. Keep the three port values fixed. Stop the lab before changing `cpu_percent`, `memory_mib` or `log_mib`. The resource caps apply to the Windows control plane. Docker controls container resources separately. Start each named cluster with `--engine docker` to enable the worker.

## Compatibility

The Windows x64 preview includes Kubernetes and kubectl v1.37.4 with etcd v3.7.0. Use it for local development. Upstream [Kubernetes supports Linux control planes](https://kubernetes.io/docs/concepts/windows/intro/).
