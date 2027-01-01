# winKube

winKube is an open-source Kubernetes control plane that runs directly on Windows. Deploy applications with kubectl and connect them by Service name.

## Requirements

Use Windows 11 x64. Allow 1 GiB free for a fresh install and keep local TCP ports `16443`, `12379` and `12380` free for the default lab. The package includes kubectl.

The control plane runs without a VM. For local Linux Pods, use Docker Desktop in Linux container mode or a [compatible CRI v1 runtime](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/external-cri.md). Allow extra disk space for container images and lab data.

## Start the control plane

After installation, open a new PowerShell window. Run `winkube up` and then `winkube kubectl get namespaces`. For a portable installation, open PowerShell in the extracted folder and use `.\winkube.exe`.

To run Pods on dedicated Linux machines, follow the [Linux worker guide](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/linux/README.md). You need the Windows OpenSSH client and a private network. Each Linux host runs kubelet, kube-proxy and a compatible CRI runtime. Stop the control plane before you enroll a node. Run `winkube up` to reconnect enrolled workers.

## Upgrade or repair

Stop joined workers and labs with the old build before upgrading. Run the new installer again to repair missing or changed files. Use this version of setup for rollback or removal. Read the [upgrade guide](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/quick-start.md#upgrade-an-older-lab) and [certificate renewal instructions](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/security.md#renew-local-certificates).

## Package contents

Keep all the files together, including `winkube-netd`. For NuGet, use the tools directory. See the [networking guide](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/networking.md).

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

See [multi-container Pods and persistent volumes](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/pods.md) to share files across containers. Deleting a claim removes its data by default.

## Test worker enrollment

Use the [worker enrollment guide](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/worker-enrollment.md) to run a worker from the same installation. Separate physical hosts remain unverified.

## Run two nodes on one PC

Use `winkube create lab --nodes 2`, then run `winkube --cluster lab up --engine docker`. See [local nodes](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/nodes.md) to spread replicas across the nodes and drain a worker. The nodes share one computer and container engine.

## Restrict Pod traffic

Use a [NetworkPolicy](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/network-policy.md) to allow selected clients to reach a Service. The Docker worker also applies the policy to direct Pod traffic. Start with trusted Linux x64 images.

## Measure CPU and memory

Run `kubectl top nodes` or `kubectl top pods --containers` with the worker running. Allow two samples after a container starts. Try the [autoscaling example](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/metrics.md) to see a Deployment grow under load and shrink when it becomes idle.

## Check scheduling capacity

Run `winkube resources` with the worker running. The report shows how much CPU and memory the scheduler can still assign. Use the [scheduling lab](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/scheduling.md) to see why a Pod stays Pending and how to release its reservation.

## Diagnose a restart

Run `winkube diagnose` to check the selected lab. See [logs and events](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/logging.md) to inspect the previous container attempt.

## Scope

Run init containers before your application. Containers in a Pod share an IP address and can mount the same local claim. The Docker worker supports IPv4 Pod traffic, ClusterIP, headless Services and local NodePort access. Use [node storage](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/volumes.md#use-a-node-directory) for a logical node path. The Docker worker does not support Windows host mounts, privileged containers or cloud load balancers.

For the Windows worker, [SELinux process labels](https://github.com/JoelShajan/winKube/blob/v0.9.21/docs/security.md#selinux) require an external CRI service that guarantees enforcement through the winKube condition. The Docker provider rejects these requests.
