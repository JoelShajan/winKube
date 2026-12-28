# Troubleshooting

These commands target the default lab. Run them in PowerShell with the installed CLI. For the portable ZIP, use `.\winkube.exe` and `.\kubectl.exe` in the extracted folder.

## Check the target first

```powershell
winkube list
winkube --cluster default status
winkube --cluster default doctor
$env:KUBECONFIG = Join-Path $env:LOCALAPPDATA 'winKube/pki/admin.conf'
kubectl cluster-info
kubectl get nodes
```

The default API address is `https://127.0.0.1:16443`. If you use a named lab, substitute its name for `default` and use the kubeconfig path printed at startup.

## Startup fails

| Symptom | Action |
|---|---|
| PowerShell cannot find winKube | Open a new terminal after installation. For the ZIP, run `.\winkube.exe version` from the extracted folder. |
| A binary is missing | Extract the full release into a new folder. Keep executables from the same release together. |
| A loopback port is unavailable | Check the port owner with the command below. Use a separate named lab if another application needs the port. |
| The API does not become ready | Read the API and etcd logs. Check the first error before restarting. |
| External CRI startup fails | Run `winkube --cluster lab capabilities --engine cri` with your CRI profile name in place of `lab`. Check both pipe names, the pipe permissions and the [runtime requirements](external-cri.md). |
| `down` cannot reach the CRI runtime | Restore the original runtime pipe and retry. Keep the profile and its `worker.session` file until cleanup succeeds. |
| The lab reports an invalid worker.session | Restore the original record from a trusted backup. Check the runtime and repeat `down`. Keep the database and session file intact until cleanup succeeds. |
| Local certificates have expired | Stop the lab and follow [offline renewal](security.md#renew-local-certificates). |
| Restored state is rejected | Check the owner and [private access rules](security.md#restoring-a-lab) before starting the lab. |
| The worker cannot reach Docker | Start Docker Desktop in Linux mode. Use `docker context show` to confirm the selected context. Check the server with `docker version`. |

```powershell
Get-NetTCPConnection -State Listen -LocalPort 16443,12379,12380 |
    Select-Object LocalAddress,LocalPort,OwningProcess
winkube --cluster default logs kube-apiserver --tail 30
winkube --cluster default logs etcd --tail 30
```

## A Pod does not start

Enter a Pod name from the list when PowerShell prompts you.

```powershell
kubectl get pods -o wide
$podName = Read-Host 'Pod name'
kubectl describe pod $podName
kubectl logs $podName --tail=30
winkube --cluster default logs winkube-worker --tail 30
```

Check the container state and the Events section. Logs become available when the container starts. If it restarts, read the [previous attempt and warning events](logging.md). Run `winkube --cluster default diagnose` to check the lab without collecting application output.

| Observation | What to check |
|---|---|
| No nodes | Start the worker with `winkube --cluster default up --engine docker`. The `hello` command only runs a one-use test. |
| `FailedScheduling` | Compare the [effective request](scheduling.md) with `winkube --cluster default resources`. Check the Pod slot count, node selectors, affinity and taints. |
| `FailedAdmission` | The assigned Pod could not fit. Check for a direct `spec.nodeName` assignment. Adjust the request or free capacity and recreate the Pod. |
| Node shows Maintenance | Run `winkube --cluster default node list`. To resume scheduling, run `winkube --cluster default node start <name>` with the stopped node's name. A deliberate stop survives a cluster restart. |
| Drain did not complete | Read the kubectl error. Check unmanaged Pods, local scratch data and disruption budgets. A failed drain can leave the node cordoned. |
| ReadWriteOnce claim in use | Check assignments with `kubectl get pods -o wide`. The new node must wait for the existing user of the volume to release it. |
| Node is NotReady | Find the affected node with `kubectl get nodes`. Run `kubectl describe node <name>` and check the worker log. Verify engine availability and support for CPU quotas, shares and memory limits. |
| Image pull failure | Check the exact tag or digest, credentials and registry connectivity. For `Never`, run `docker image inspect <image>` in the selected context. |
| Missing ConfigMap or Secret | Verify the object name, namespace and referenced key. Use `kubectl get configmaps,secrets` to list names. |
| Pod stays in Init | Run `kubectl describe pod <name>`. Check `kubectl logs <name> -c <init-name>` for the first incomplete step. |
| Claim stays Pending | Check `kubectl describe pvc <name>`. Use `storageClassName: winkube-local` and `ReadWriteOnce` with the Docker worker running. |
| FailedMount | Check the bound claim and PV. Verify the original Docker engine still has the volume. The worker refuses to replace missing data with an empty volume. |
| Container exits immediately | Check the exit code, command and arguments. For a process that exits successfully by design, use a Job. |
| Running but not Ready | Check the probe port and path. The process must listen on the container interface. |
| Unsupported feature | Check the worker log and remove the unsupported field. See [workload scope](workloads.md#scope). |

## A policy blocks a connection

Run `kubectl get networkpolicy -A`. Check the source Pod's egress and the destination Pod's ingress. Verify namespace labels and the destination container port. If the IP works but the name fails, check DNS egress on TCP and UDP port 53. For `FailedPrecondition`, check worker logs and Linux engine support for nftables in private network namespaces. See [NetworkPolicy](network-policy.md).

## No metrics or HPA target

Check `kubectl get apiservice v1.metrics.k8s.io v1beta1.metrics.k8s.io`. Start a worker and wait for two fresh samples. For percentage targets, verify that each application container has a matching resource request. See [metrics and autoscaling](metrics.md).

## Logs during an update

During a rolling update, `kubectl logs deployment/NAME` can select a Pod that is terminating. Run `kubectl get pods` and request the new Pod by name. For a script, wait for deletion of the old Pod before reading logs from the Deployment.

## Service DNS or traffic fails

Run `kubectl get pods -o wide` and `kubectl get endpointslices`. A Service needs a matching selector, a ready backend and a valid target port. Query DNS from a Pod. Windows does not use the lab DNS server. Check the worker log for subnet collisions, missing `winkube-netd` or an occupied NodePort. If two older clusters use the same Service range, stop one and create a new named profile.

## Port forwarding fails

1. Check that the Pod is running.
2. Verify the application listens on the declared TCP port. A listener bound only to the container's loopback interface cannot accept forwarded traffic from Docker.
3. Select a free local port. For example, use `kubectl port-forward deployment/wk-web 18081:8000`.
4. Keep that PowerShell window open. Restart forwarding if the selected Pod changes.

## Stop or reset a lab

`winkube --cluster default down` stops the lab and keeps its database. If cleanup fails, reconnect to the original runtime and repeat the command.

Use `winkube --cluster default reset --yes` only to start over. Back up any persistent data first. Remove unwanted claims while the worker is running and check the [storage retention rules](pods.md#storage-limits). Then stop the lab. Reset archives the previous database in the state directory. It can leave Docker volumes behind. The next start uses an empty database.

Keep kubeconfig files and cluster keys private. Remove credentials and application data from diagnostic output before sharing it.
