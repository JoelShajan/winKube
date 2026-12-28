# Run multiple nodes on one Windows PC

Use a local cluster to practise placement and maintenance. Kubernetes sees a separate Node for each worker identity. All nodes share one Windows process, one lab network and the same container engine. A failure of that process or PC affects the whole lab. Other computers cannot join this release.

## Create two nodes

Start Docker Desktop in Linux mode. Use an unused profile name. Run these commands in PowerShell with the installed CLI. For a portable build, use the full path to each executable.

```powershell
winkube create lab --nodes 2
winkube --cluster lab up --engine docker
$env:KUBECONFIG = Join-Path $env:LOCALAPPDATA 'winKubeProfiles/lab-lab/pki/admin.conf'
winkube --cluster lab node list
winkube --cluster lab resources
```

Look for `winkube-local` and `winkube-local-2` in the Ready state. The first node keeps the original name. Additional nodes use sequential suffixes starting at `-2`. Select the count when you create a profile. The default is one. Use a separate profile for a different node count.

The worker checks the count against the provider's available Pod slots, CPU and memory before issuing node credentials. Each node needs a positive share and at least one Pod slot. Larger groups increase startup and API work. Each node gets a share of the runtime capacity. With two nodes on a 12-CPU engine, each reports 6 CPUs. Profile limits apply to each share. Stopping one node leaves the other node's share unchanged.

```powershell
winkube --cluster lab resources --node winkube-local-2 --json
```

The JSON report contains one object for a single node and an array when you request several nodes.

## Spread replicas

Run the commands from the repository root. If you downloaded [nodes.yaml](examples/nodes.yaml) separately, substitute its local path.

```powershell
kubectl apply -f docs/examples/nodes.yaml
kubectl rollout status deployment/wk-spread --timeout=120s
kubectl get pods -l app=wk-spread -o wide
kubectl logs -l app=wk-spread --prefix
```

The Deployment requires different hostnames for its replicas. The NODE column shows each assignment. The server in each Pod prints its node name. Request the Service from one of the Pods.

```powershell
kubectl exec deployment/wk-spread -- wget -qO- http://wk-spread/
kubectl delete -f docs/examples/nodes.yaml --cascade=foreground
```

## Move a workload

The next Deployment has no anti-affinity rule. Cordon the first node so that the initial replica starts on the second node.

```powershell
winkube --cluster lab node cordon winkube-local
kubectl create deployment move --image=nginx:alpine
kubectl rollout status deployment/move --timeout=120s
kubectl get pods -l app=move -o wide
winkube --cluster lab node uncordon winkube-local
winkube --cluster lab node stop winkube-local-2
kubectl rollout status deployment/move --timeout=120s
kubectl get pods -l app=move -o wide
winkube --cluster lab node list
```

The Deployment creates a replacement Pod on the first node. Its UID changes. An eligible replacement can mount a local ReadWriteOnce claim after the previous holder releases it. The data stays on the same PC.

| Command after `winkube --cluster lab node` | Effect |
|---|---|
| `list` | Show managed Nodes and their addresses. |
| `cordon NAME` | Prevent new scheduler placements. Existing Pods continue to run. |
| `uncordon NAME` | Allow placement on a running node. |
| `drain NAME` | Cordon the node and ask Kubernetes to evict eligible Pods. |
| `stop NAME` | Drain first. Then suspend local workload processing and report NotReady with zero allocatable resources. |
| `start NAME` | Resume processing, wait for Ready and uncordon the node. |

Drain uses kubectl with a 60-second timeout. It respects disruption budgets. It does not force deletion of unmanaged Pods or discard emptyDir data. A failed drain can leave the node cordoned. Check `kubectl describe node NAME` before retrying.

A deliberate stop survives a lab restart. A cordon alone lasts for the current Node registration. Deleting a Node object triggers registration again. Use `node stop` for maintenance.

## Finish

```powershell
winkube --cluster lab node start winkube-local-2
kubectl delete deployment move --cascade=foreground
winkube --cluster lab down
```

Close the PowerShell window to clear the kubeconfig override. The profile and credentials remain on disk.
