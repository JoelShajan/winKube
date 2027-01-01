# winKube

winKube runs the Kubernetes control plane directly on Windows 11 x64. Use the standard `kubectl` client to deploy applications and see how Kubernetes responds when a Pod stops.

The API server, controller manager, scheduler and etcd run as Windows processes. You can use the control plane without Docker, WSL or a virtual machine.

[Download v0.9.4](https://github.com/JoelShajan/winKube/releases/tag/v0.9.4) · [Website](https://joelshajan.github.io/winKube/) · [Documentation](docs/README.md) · [Contributing](CONTRIBUTING.md) · [Apache License 2.0](LICENSE)

## Requirements

- Use Windows 11 x64. The installer includes kubectl. The examples use PowerShell.
- Allow 1 GiB of free space for a fresh install, plus space for lab data and container images.
- Keep local TCP ports `16443`, `12379` and `12380` free for the default lab.
- To run Pods locally, use Docker Desktop in Linux container mode or [connect a compatible CRI v1 runtime](docs/external-cri.md).
- With the v0.9.21 build, you can [join dedicated Linux workers](docs/linux/README.md) over SSH. Each Linux host runs its own kubelet and runtime.

The Windows control plane with Linux workers passed [all 462 Kubernetes v1.37.4 conformance cases](conformance.md). The report separates full runs, retests and the local Docker configuration. winKube has no Kubernetes conformance certification.

See [setup and resource notes](docs/quick-start.md#requirements) for disk usage, memory measurements and port selection.

## Install

Download the [offline installer](https://github.com/JoelShajan/winKube/releases/download/v0.9.4/winKube-0.9.4-windows-x64-setup.exe) or extract [`winKube-0.9.4-windows-x64.zip`](https://github.com/JoelShajan/winKube/releases/download/v0.9.4/winKube-0.9.4-windows-x64.zip). Compare the file hash with [SHA256SUMS](https://github.com/JoelShajan/winKube/releases/download/v0.9.4/SHA256SUMS). The [release candidate](docs/candidate.md) is unsigned. Use trusted images and test data in a single-user lab.

For an upgrade, [stop the previous workers and control plane](docs/quick-start.md#upgrade-an-older-lab) first. Keep `winkube-netd` with the other files when you extract the ZIP.

## Start the control plane

Run the installer once, then open a new PowerShell window. The installer adds `winkube` and `kubectl` to your user `PATH`. Use `winkube up` to start the selected lab.

The following example uses a stopped default lab.

For the portable ZIP, open PowerShell in the extracted folder. Use `.\winkube.exe` and `.\kubectl.exe` in place of `winkube` and `kubectl` below.

```powershell
winkube --cluster default up
Get-Process kube-apiserver,kube-controller-manager,kube-scheduler,etcd
winkube --cluster default kubectl get namespaces
winkube --cluster default down
```

Look for four native processes and the default Kubernetes namespaces. This example runs without a worker. To run Pods, use the example below.

## Connect two applications

Start Docker Desktop in Linux container mode. Use a lab where the names `web` and `client` are free. The commands below set `KUBECONFIG` for this PowerShell session.

Deploy two Nginx replicas. Give them a stable Service address.

```powershell
winkube --cluster default up --engine docker
$env:KUBECONFIG = Join-Path $env:LOCALAPPDATA 'winKube/pki/admin.conf'
kubectl create deployment web --image=nginx:alpine --replicas=2 --port=80
kubectl rollout status deployment/web
kubectl expose deployment web --port=8081 --target-port=80
```

Send an HTTP request from a separate Pod.

```powershell
kubectl run client --image=busybox:1.37 --restart=Never --command -- sleep 3600
kubectl wait pod/client --for=condition=Ready --timeout=120s
kubectl exec client -- wget -qO- http://web:8081
```

Look for **Welcome to nginx!** The client resolves `web` through cluster DNS. The Service routes port 8081 to port 80 on a ready Pod.

```powershell
kubectl get pods -o wide
kubectl get service web
kubectl get endpointslices -l kubernetes.io/service-name=web
```

The Service keeps its address when Pods change. To open the site from Windows, run `kubectl port-forward service/web 8080:8081`. Visit [localhost:8080](http://localhost:8080) and press Ctrl+C to stop forwarding.

Remove the example and stop the cluster.

```powershell
kubectl delete service web
kubectl delete pod client
kubectl delete deployment web
winkube --cluster default down
```

Close the PowerShell window to clear the session setting. Cluster data and keys stay in `%LOCALAPPDATA%\winKube`. Keep this folder private.

## Explore the cluster

| Task | Guide |
|---|---|
| Run a web server and forward a port | [Workloads](docs/workloads.md) |
| Share a directory on one logical node | [Node storage](docs/volumes.md#use-a-node-directory) |
| Check privileges, SELinux support and Pod sysctls | [Isolation](docs/security.md#container-privileges) |
| Update mounted configuration in a running Pod | [Volume projections](docs/volumes.md) |
| Give a Pod access to the Kubernetes API | [Workload identity](docs/identity.md) |
| Start a sidecar or debug a running Pod | [Container lifecycle](docs/pods.md#container-lifecycle) |
| Share files and keep data when a Pod restarts | [Pods and storage](docs/pods.md) |
| Test enrollment with a separate worker process | [Worker enrollment](docs/worker-enrollment.md) |
| Move workloads between local nodes | [Node lifecycle](docs/nodes.md) |
| Change CPU and memory on a running Pod | [In-place resize](docs/scheduling.md#resize-a-running-pod) |
| Find out why a Pod stays Pending | [Scheduling](docs/scheduling.md) |
| Reach an application through a node port or host port | [Node networking](docs/networking.md#access-a-nodeport) |
| Check network support and connect Pods | [Services and DNS](docs/networking.md) |
| Reach a Pod or Service through the API server | [API proxy](docs/networking.md#use-the-api-proxy) |
| Restrict communication between Pods | [NetworkPolicy](docs/network-policy.md) |
| Scale a Deployment under load | [Metrics and autoscaling](docs/metrics.md) |
| Inspect a failed container | [Logs and events](docs/logging.md) |

## Scope

This release includes Kubernetes and kubectl v1.37.4 with etcd v3.7.0. Local nodes share one PC. Worker enrollment is experimental. Separate Windows hosts remain unverified. Docker Desktop runs Linux containers in its Linux environment. The [external CRI provider](docs/external-cri.md#supported-features) supports one worker and has a smaller feature set.

See [Kubernetes conformance results](conformance.md) for the v0.9.19 development build. The [v0.9.4 compatibility report](docs/compatibility.md) covers the linked download.

See [troubleshooting](docs/troubleshooting.md) for common problems. Read the [security policy](SECURITY.md) before reporting a vulnerability.
