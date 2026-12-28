# winKube

winKube is an open-source Kubernetes control plane that runs directly on Windows. Deploy applications with kubectl and connect them by Service name.

The control plane runs without a VM. Use Docker Desktop to run Linux containers with Service networking. You can also connect one worker to a [local CRI v1 runtime](docs/external-cri.md).

[Download v0.9.2](https://github.com/JoelShajan/winKube/releases/tag/v0.9.2) · [Documentation](docs/README.md) · [Build from source](CONTRIBUTING.md) · [Apache License 2.0](LICENSE)

## Install on Windows 11 x64

Run [the offline installer](https://github.com/JoelShajan/winKube/releases/download/v0.9.2/winKube-0.9.2-windows-x64-setup.exe) or extract `winKube-0.9.2-windows-x64.zip`. Verify the download against SHA256SUMS. The preview binaries are unsigned.

Stop the previous version before upgrading. Keep `winkube-netd` with the other files. The worker uses it to create the lab network.

## Connect two applications

Start Docker Desktop in Linux container mode. Open PowerShell in the extracted folder. For an installed copy, omit the `.\` prefix. Run these commands in a lab where the names `web` and `client` are free.

Deploy two Nginx replicas. Give them a stable Service address.

```powershell
.\winkube.exe --cluster default up --engine docker
$env:KUBECONFIG = Join-Path $env:LOCALAPPDATA 'winKube/pki/admin.conf'
.\kubectl.exe create deployment web --image=nginx:alpine --replicas=2 --port=80
.\kubectl.exe rollout status deployment/web
.\kubectl.exe expose deployment web --port=8081 --target-port=80
```

Send an HTTP request from a separate Pod.

```powershell
.\kubectl.exe run client --image=busybox:1.37 --restart=Never --command -- sleep 3600
.\kubectl.exe wait pod/client --for=condition=Ready --timeout=120s
.\kubectl.exe exec client -- wget -qO- http://web:8081
```

Look for **Welcome to nginx!** The client resolves `web` through cluster DNS. The Service routes port 8081 to port 80 on a ready Pod.

```powershell
.\kubectl.exe get pods -o wide
.\kubectl.exe get service web
.\kubectl.exe get endpointslices -l kubernetes.io/service-name=web
```

The Service keeps its address when Pods change. To open the site from Windows, run `.\kubectl.exe port-forward service/web 8080:8081`. Visit [localhost:8080](http://localhost:8080) and press Ctrl+C to stop forwarding.

Remove the example and stop the cluster.

```powershell
.\kubectl.exe delete service web
.\kubectl.exe delete pod client
.\kubectl.exe delete deployment web
.\winkube.exe --cluster default down
```

Close the PowerShell window to clear the session setting. Cluster data and keys stay in `%LOCALAPPDATA%\winKube`. Keep this folder private.

## Keep files across Pod replacements

Use the [shared storage example](docs/pods.md) to run a web server and an editor in one Pod. Two init containers prepare the files. The `winkube-local` storage class keeps the data when you replace the Pod or stop the cluster. Deleting the claim removes the data by default.

## Run two nodes on one PC

Use `winkube create lab --nodes 2`, then run `winkube --cluster lab up --engine docker`. See [local nodes](docs/nodes.md) to spread replicas across the nodes and drain a worker. The nodes share one computer and container engine.

## Restrict Pod traffic

Use a [NetworkPolicy](docs/network-policy.md) to allow selected clients to reach a Service. The Docker worker also applies the policy to direct Pod traffic. Start with trusted Linux x64 images.

## Measure CPU and memory

Run `kubectl top nodes` or `kubectl top pods --containers` with the worker running. Allow two samples after a container starts. Try the [autoscaling example](docs/metrics.md) to see a Deployment grow under load and shrink when it becomes idle.

## Check scheduling capacity

Run `winkube resources` with the worker running. The report shows how much CPU and memory the scheduler can still assign. Use the [scheduling lab](docs/scheduling.md) to see why a Pod stays Pending and how to release its reservation.

## Diagnose a restart

Use `kubectl logs <pod> -c <container> --previous` to read the last failed attempt. Run `winkube diagnose` for a JSON summary of the selected lab. See [logs and events](docs/logging.md) for examples and retention limits.

## Scope

Run init containers before your application. Containers in a Pod share an IP address and can mount the same local claim. The Docker worker supports IPv4 Pod traffic, ClusterIP, headless Services and local NodePort access. Cloud load balancers and host mounts are unsupported.

See the [networking guide](docs/networking.md) for DNS names and port access. See [workload examples](docs/workloads.md) and [troubleshooting](docs/troubleshooting.md).

This Windows preview includes Kubernetes and kubectl v1.37.4 with etcd v3.7.0. Use it for local development.
