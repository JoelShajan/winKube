# Quick start

## Requirements

Use Windows 11 x64. The release includes kubectl and the control-plane binaries. The installer uses Windows PowerShell and installs under your Windows account. You can start the API without a container engine, WSL or a virtual machine.

| Resource | What to plan for |
|---|---|
| Storage | Allow 1 GiB free for a fresh install. The ZIP expands to about 489 MiB. Setup also needs temporary space. An upgrade keeps one previous installation for rollback. Allow extra space for the cluster database, logs, images and volumes. |
| Memory | The four native control-plane processes used about 416 MiB at baseline and 542 MiB at the highest sample in the [v0.9.20 exercise](preview-review.md#control-plane-exercise). These measurements exclude Windows and the workload runtime. A minimum RAM configuration has not been established. |
| Local ports | The default API uses TCP `16443`. The etcd client and peer listeners use TCP `12379` and `12380`. These listeners use loopback. If a port is busy, [create a separate lab](#use-a-separate-lab) with an available port range. |

### To run Linux Pods

The examples use Docker Desktop with a local Linux amd64 engine. Start Docker Desktop in Linux container mode. You need registry access to pull images unless the runtime already has the images and the pull policy permits cached copies.

To run Pods on separate machines, follow the [Linux worker guide](linux/README.md). The worker hosts need Linux, a CRI runtime and a Pod network.

If you already have a [compatible CRI v1 runtime](external-cri.md), use its local Windows named pipe. It must run Linux amd64 containers and write logs to Windows paths. Check the [supported features](external-cri.md#supported-features) before choosing this mode.

## Install

1. Download the Windows x64 installer and `SHA256SUMS` from the [v0.9.21 public preview](https://github.com/JoelShajan/winKube/releases/tag/v0.9.21).
2. Compare the installer SHA-256 value with the matching entry in `SHA256SUMS`. Use `Get-FileHash` in PowerShell.
3. Run the installer under your Windows account.
4. Open a new PowerShell window.
5. Run `winkube version`.

For a portable installation, extract the ZIP. Keep all executables and the extensionless `winkube-netd` helper in the same folder. Open PowerShell in that folder. Use `.\winkube.exe` and `.\kubectl.exe` in place of `winkube` and `kubectl` below.

## Upgrade an older lab

1. Check the active lab with `winkube list`. The examples below use the default lab.
2. While the old lab is running, review its workloads with `winkube --cluster default kubectl get pods -A`. The new worker can run Pods that older versions rejected. Review ServiceAccount permissions. The Docker worker mounts a [bound token](identity.md) by default.
3. Check `winkube --cluster default kubectl get networkpolicy -A`. The Docker worker enforces [NetworkPolicy](network-policy.md).
4. Stop any enrolled workers before the control plane. Use the previous build to finish cleanup. Older workers do not record the endpoint needed for offline cleanup.
5. Stop the old lab with `winkube --cluster default down`. Stop any other running labs before installing the new version.

Upgrades preserve Service addresses and saved log sizes. Each Docker node defaults to 110 Pod slots. Starting with v0.9.10, winKube checks the [Pod address pool](networking.md#pod-address-pools) against other profiles before it starts the control plane. If the request cannot fit, stop the cluster before changing [scheduling limits](scheduling.md#set-limits). Set `max_pods` under `[node]` in `cluster.toml` to the reported limit or lower.

Before a rollback from v0.9.11, run `winkube down` with v0.9.11 for each active cluster. Remove any explicit `network` key under `[worker]` from saved profiles before using an older build.

Before a rollback to v0.9.8, remove the `[worker]` section and `pods_per_core` key from all profiles that use them. The older CLI rejects unknown settings when it lists profiles.

Clusters created with v0.6.0 retain their original Service range and fixed Pod pool. Start only one of those clusters with Docker at a time. Create a new profile for larger pools or concurrent networked clusters.

Run the new installer again to repair a missing or changed program file. Use the new setup executable for `--rollback` and `--uninstall`. Rollback checks both installations. Setup can verify the published v0.9.3 payload and newer installations with a content digest. It cannot offer an unverified legacy copy as a rollback target. Uninstall preserves cluster state and pre-existing PATH entries.

If setup was interrupted, rerun it and check `winkube version`. Before switching versions, keep a backup of your manifests and application data. A binary rollback does not restore database or volume contents. See [certificate renewal](security.md#renew-local-certificates) before rolling back a lab that has replaced its trust roots.

## Choose a startup mode

To inspect the Kubernetes API without running containers, start a stopped lab with the control plane alone.

```powershell
winkube --cluster default up
```

For the [workload examples](workloads.md), start Docker Desktop in Linux container mode. Confirm that it uses a local Docker context. Use only trusted manifests and images. Then start winKube with its worker.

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

With the Docker worker running, try `winkube --cluster default hello`. The command creates a temporary test Pod, prints its logs and deletes it. The first run may need access to the image registry.

See [networking](networking.md) to expose a Service and test DNS from a second Pod.

## Use a separate lab

Each named cluster has its own state and ports. Use an unused name for this example. The commands start and stop a separate lab called `lesson`.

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
