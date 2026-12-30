# Share files in a Pod

Use [pod.yaml](examples/pod.yaml) to serve a page from a persistent volume. The `editor` container can change the file. The `web` container can only read it. Both containers use the same Pod IP.

Start the Docker worker and connect kubectl as shown in the [quick start](quick-start.md). Run these commands from the repository root in a lab where `wk-pair` and `wk-data` are free. If you downloaded only the manifest, use its local path.

## Start the Pod

```powershell
kubectl apply -f docs/examples/pod.yaml
kubectl wait pod/wk-pair --for=condition=Ready --timeout=180s
kubectl get pod/wk-pair pvc/wk-data
kubectl logs wk-pair -c check
```

Look for `2/2` ready containers and a `Bound` claim. The first init container creates the page if the file is absent. It writes a marker to an `emptyDir`. The second checks the marker and prints `verified`. Each step must finish successfully before the next can start.

## Change the page

```powershell
kubectl exec wk-pair -c editor -- wget -qO- http://127.0.0.1:8080/
kubectl exec wk-pair -c editor -- sh -c 'echo saved > /data/index.html'
kubectl exec wk-pair -c editor -- wget -qO- http://127.0.0.1:8080/
```

The editor connects to the server over Pod loopback. The second request returns `saved`. Use `-c` to select a container for logs or commands.

## Replace the Pod

```powershell
kubectl delete pod wk-pair
kubectl apply -f docs/examples/pod.yaml
kubectl wait pod/wk-pair --for=condition=Ready --timeout=180s
kubectl exec wk-pair -c editor -- wget -qO- http://127.0.0.1:8080/
```

The new Pod returns `saved`. The init containers run again with a fresh `emptyDir`. The persistent claim still points to the original volume.

## Remove the example

**Deleting the claim deletes its data by default.** Copy any files you want to keep first. Leave the worker running until the PV disappears.

```powershell
$pv = kubectl get pvc wk-data -o jsonpath='{.spec.volumeName}'
kubectl delete pod wk-pair
kubectl delete pvc wk-data
kubectl wait "pv/$pv" --for=delete --timeout=60s
```

## Storage limits

The provisioner records the claim identity and finalizer in Kubernetes before requesting a disk. A Pod waits for the provider to confirm the disk. A pending volume can be retried after interruption. Do not remove the pending annotation or finalizer manually.

- Set `storageClassName: winkube-local` explicitly. Use a filesystem with `ReadWriteOnce`. Several Pods on the same node can mount the claim in its namespace. In a [multi-node lab](nodes.md), another node waits for the first node to release the claim. Use `readOnly: true` on mounts that need no write access.
- The requested size is used for binding. Docker stores the files in a local named volume without a size quota. Check free space in Docker Desktop. Back up data separately from the cluster database.
- A normal shutdown keeps persistent data. Delete unwanted claims before resetting the cluster. A reset archives the database and can leave volumes in Docker. A new claim with the same name gets a new volume.
- To keep the backing volume after claim deletion, set the bound PV's reclaim policy to `Retain` before deleting the claim. The PV enters `Released`. You must manage retained data yourself.
- Use ordinary init containers. With `restartPolicy: Never`, a failed step fails the Pod. Other Pod policies retry failed steps. Use a regular container for a long-running companion. Restartable init containers and ephemeral debug containers are unsupported.
- Use [file projections](volumes.md) for configuration and `emptyDir` for scratch space. A memory-backed `emptyDir` uses tmpfs in the Docker engine.
- The local class supports new empty claims. Volume expansion, snapshots, raw block devices and host directory mounts are outside its scope.
