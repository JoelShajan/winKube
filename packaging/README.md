# winKube

winKube is an open-source Kubernetes control plane that runs directly on Windows. Use standard kubectl to deploy a web server, scale replicas or run a batch Job.

The control plane runs without a VM. The optional Docker worker runs Linux x64 images in Docker Desktop. Use one application container per Pod.

Keep all seven executables together. For NuGet, use the tools folder. See the [user guide](https://github.com/JoelShajan/winKube/tree/v0.6.0/docs) for setup and workload examples.

## Start a Deployment

Start Docker Desktop in Linux container mode. Open PowerShell in the extracted folder. For an installed copy, omit the `.\` prefix.

```powershell
.\winkube.exe --cluster default up --engine docker
$env:KUBECONFIG = Join-Path $env:LOCALAPPDATA 'winKube/pki/admin.conf'
.\kubectl.exe create deployment web --image=httpd:alpine
.\kubectl.exe rollout status deployment/web
```

Forward a local port to the application.

```powershell
.\kubectl.exe port-forward deployment/web 8080:80
```

Open [localhost:8080](http://localhost:8080). Press Ctrl+C to stop forwarding. The Deployment continues running.

```powershell
.\kubectl.exe logs deployment/web --tail=20
.\kubectl.exe scale deployment/web --replicas=3
.\kubectl.exe rollout status deployment/web
.\kubectl.exe get pods
```

Expect three ready Pods. Remove the example and stop the cluster.

```powershell
.\kubectl.exe delete deployment web
.\winkube.exe --cluster default down
```

Close the window to clear the session setting. Cluster data and keys stay in `%LOCALAPPDATA%\winKube`. Keep this folder private.

## Use your own image

Specify a local image, registry tag or digest. Declare the TCP ports you want to forward. For a local build, set `imagePullPolicy: Never`. Use `winkube capabilities` to check provider features.

Use trusted images and disposable data. The worker supports ordinary single-container Pods. It does not provide Service routing, cluster DNS, persistent volumes, privileged workloads or host mounts.
