# Quick start

Use winKube on Windows 11 x64. The control plane needs no container engine. This guide uses Docker Desktop's Linux engine to run applications. If you already have a compatible runtime, see [External CRI](external-cri.md).

## Install

1. Download the Windows x64 installer and `SHA256SUMS` from [Releases](https://github.com/JoelShajan/winKube/releases).
2. Compare the installer SHA-256 value with the matching entry in `SHA256SUMS`. Use `Get-FileHash` in PowerShell.
3. Run the installer under your Windows account.
4. Open a new PowerShell window.
5. Run `winkube version`.

For a portable installation, extract the ZIP. Keep all executables and the extensionless `winkube-netd` helper in the same folder. Open PowerShell in that folder. Use `.\winkube.exe` and `.\kubectl.exe` in place of `winkube` and `kubectl` below.

## Upgrade an older lab

Check `kubectl get networkpolicy -A` before upgrading an existing lab. The Docker worker now enforces [NetworkPolicy](network-policy.md). Stop the old cluster before installing the new version. Review its Pods and controllers before enabling the worker. The worker can run images that older versions rejected. A v0.6.0 lab retains its original Service range. Older labs share that range and cannot use overlapping bridges at the same time. Create new profiles for concurrent networked labs. Only run trusted manifests and images in a local lab.

Use the installer with `--rollback` to switch back one installed version or `--uninstall` to remove the executables. Both operations keep cluster state. A rollback cannot add support for new manifests to an older worker.

## Choose a startup mode

To inspect the Kubernetes API without running containers, start the control plane alone.

```powershell
winkube --cluster default up
```

For the [workload examples](workloads.md), start Docker Desktop in Linux container mode. Confirm that it uses a local Docker context. Then start winKube with its worker.

```powershell
docker context show
docker version --format '{{.Server.Os}}/{{.Server.Arch}}'
winkube --cluster default up --engine docker
```

Expect `linux/amd64` from the Docker server. If the control plane is already running alone, attaching the worker restarts it. After a full stop, specify `--engine docker` again to run containers.

## Connect kubectl

Wait for `API ready`. Set the kubeconfig for this PowerShell session only.

```powershell
$env:KUBECONFIG = Join-Path $env:LOCALAPPDATA 'winKube/pki/admin.conf'
kubectl get --raw=/readyz
kubectl get nodes
```

The API returns `ok`. With Docker enabled, wait for `winkube-local` to show `Ready`. An empty node list is expected in control-plane-only mode.

To keep the current shell's kubeconfig unchanged, use the bundled client through winKube instead.

```powershell
winkube --cluster default kubectl get nodes
```

For a [multi-node lab on one PC](nodes.md), use `--nodes` when creating a named profile. The default is one node.

With the worker running, use `winkube --cluster default resources` to see capacity and assigned requests. The [scheduling lab](scheduling.md) uses a separate profile with a smaller budget.

With an active Docker worker, run `winkube --cluster default hello` to submit a temporary test Pod. The command prints its logs and deletes the Pod. The old standalone Podman demo is no longer available.

See [networking](networking.md) to expose a Service and test DNS from a second Pod.

## Use a separate lab

Each named cluster has its own state and ports. To create a lab called `lesson`, run these commands.

```powershell
winkube create lesson
winkube --cluster lesson up --engine docker
winkube --cluster lesson kubectl cluster-info
winkube --cluster lesson down
```

`winkube use lesson` selects the lab for subsequent winKube commands. Standalone kubectl still uses its own kubeconfig. To change that client, set `$env:KUBECONFIG` to the path printed by `up`.

## Stop the default cluster

```powershell
winkube --cluster default down
winkube --cluster default status
```

Expect `Stopped`. The cluster database and administrator keys stay in `%LOCALAPPDATA%\winKube`. Keep that folder private. Close the PowerShell window to discard the session setting.
