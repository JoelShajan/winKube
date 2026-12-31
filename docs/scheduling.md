# Resource requests and scheduling

A Pod can stay Pending even when the computer is idle. Kubernetes checks the resources that Pods request against the node's allocatable capacity. Run `winkube resources` to see the remaining budget for the selected lab.

## Run a one-CPU lab

Start Docker Desktop in Linux mode. Run the commands from the repository root with the installed CLI. For a portable build, use the full paths to `winkube.exe` and `kubectl.exe`. If you have no checkout, save [scheduling.yaml](examples/scheduling.yaml) and [waiting.yaml](examples/waiting.yaml) and use their local paths.

Choose an unused lab name. These commands target only the new lab.

```powershell
winkube create placement --node-cpu-millis 1000 --node-memory-mib 256 --max-pods 3
winkube --cluster placement up --engine docker
$env:KUBECONFIG = Join-Path $env:LOCALAPPDATA 'winKubeProfiles/lab-placement/pki/admin.conf'
winkube --cluster placement resources
kubectl apply -f docs/examples/scheduling.yaml
kubectl wait pod/reserved --for=condition=Ready --timeout=120s
winkube --cluster placement resources
```

The `reserved` Pod has one init container and two application containers. For each resource, Kubernetes uses the larger of the init peak and the sum of the concurrent requests. It also accounts for Pod overhead when present.

| Resource | Init peak | Application total | Pod request | Remaining |
|---|---:|---:|---:|---:|
| CPU | 600m | 400m | 600m | 400m |
| Memory | 32 MiB | 128 MiB | 128 MiB | 128 MiB |
| Pod slots | | | 1 | 2 |

The init step has finished. Its CPU request still counts for the lifetime of the active Pod.

## Reproduce a scheduling failure

```powershell
kubectl apply -f docs/examples/waiting.yaml
kubectl get pods
kubectl describe pod waiting
```

Look for `FailedScheduling` and `Insufficient cpu`. The new Pod requests 500m. Only 400m remains. Release the reservation and watch the scheduler place the waiting Pod.

```powershell
kubectl delete pod reserved
kubectl wait pod/waiting --for=condition=Ready --timeout=90s
winkube --cluster placement resources --json
```

## Resize a running Pod

From winKube v0.9.16, use the Kubernetes `resize` subresource to change the CPU and memory settings of an application container or native sidecar. The following example uses PowerShell 7.4 and the `waiting` Pod from the previous step.

```powershell
$before = kubectl get pod waiting -o jsonpath='{.status.containerStatuses[0].containerID}'
$change = '{"spec":{"containers":[{"name":"app","resources":{"requests":{"cpu":"250m"},"limits":{"cpu":"500m","memory":"128Mi"}}}]}}'
kubectl patch pod waiting --subresource=resize --type=strategic -p $change
kubectl wait pod/waiting '--for=jsonpath={.status.containerStatuses[0].resources.requests.cpu}=250m' --timeout=90s
$pod = kubectl get pod waiting -o json | ConvertFrom-Json
$before -eq $pod.status.containerStatuses[0].containerID
$pod.status.containerStatuses[0].resources
```

Expect `True`. The container kept its ID. If a resource has `resizePolicy.restartPolicy: RestartContainer`, the worker replaces that container when the resource changes. The Pod keeps its UID.

Use `kubectl describe pod waiting` to check a pending resize. The spec shows the request. Container status shows the allocation in `allocatedResources` and the applied requests and limits in `resources`.

| Condition | What to check |
|---|---|
| `PodResizePending` with `Deferred` | Check available node capacity. The worker retries after reservations change. |
| `PodResizePending` with `Infeasible` | Check the node budget and runtime support. The API can also reject an oversized request before the worker receives it. |
| `PodResizeInProgress` | The worker is waiting for confirmation. If the reason is `Error`, check the runtime and current memory use. |

## Advertise an extended resource

From v0.9.16, a node administrator can advertise a whole-number scheduling resource. For example, a test tool can have a single seat. In the placement lab, use the following commands with PowerShell 7.4.

```powershell
kubectl patch node winkube-local --subresource=status --type=merge -p '{"status":{"capacity":{"example.org/seat":"1"}}}'
kubectl wait node/winkube-local '--for=jsonpath={.status.allocatable.example\.org/seat}=1' --timeout=90s
winkube --cluster placement resources
```

Add the following to each container that needs a seat. Kubernetes can schedule one such container on this node. A second Pod waits until the first releases the seat. Priority and preemption still apply.

```yaml
resources:
  requests:
    example.org/seat: "1"
  limits:
    example.org/seat: "1"
```

Use matching requests and limits. To change the number of seats, patch both capacity and allocatable. To retire the resource, delete the test Pods and remove both entries.

```powershell
kubectl patch node winkube-local --subresource=status --type=merge -p '{"status":{"capacity":{"example.org/seat":null},"allocatable":{"example.org/seat":null}}}'
```

The counter affects placement only. It cannot attach a device or provide a licence. Node deletion removes the advertisement.

## Try a taint

```powershell
kubectl taint nodes winkube-local dedicated=lab:NoSchedule
kubectl apply -f docs/examples/scheduling.yaml
kubectl delete pod waiting
kubectl describe pod reserved
```

The taint blocks new Pods without a matching toleration. The taint still blocks placement after you delete `waiting`. Remove the taint and clean up.

```powershell
kubectl taint nodes winkube-local dedicated-
kubectl wait pod/reserved --for=condition=Ready --timeout=90s
kubectl delete pod reserved
winkube --cluster placement down
```

Close the PowerShell session to clear its kubeconfig override. The stopped lab retains its profile.

## Read the report

| Field | Meaning |
|---|---|
| Capacity | The node's share of CPU and memory, its Pod slot ceiling and advertised scalar resources. |
| Allocatable | The node budget after profile limits and operator reservations. |
| Requests | Effective reservations of assigned Pods, including terminating Pods until they finish or disappear. |
| Limits | Combined declared limits, including extended resources. A zero total means no positive limit was declared. |
| Remaining | Allocatable minus requests, with a minimum of zero. Other scheduling rules can still block a Pod. |

CPU uses cores or millicores. One core is 1000m. Memory uses Kubernetes quantities such as `Ki`, `Mi` and `Gi`. A Pod with several containers consumes one slot. Unassigned, Succeeded and Failed Pods consume no reservation in this report.

## Set limits

Docker defaults to 110 Pods per node. Set `--max-pods` to change that ceiling. CPU and memory requests can prevent placement before the node fills its Pod slots. A container without a request can still consume resources.

Set `--pods-per-core` to limit placement by the node's available CPU budget. The default is zero, which disables this extra limit. For example, a node with 750 millicores and 10 Pods per core can accept up to seven Pods. The worker rounds down and refuses a configuration that leaves any node without a slot.

For an existing named cluster, stop it before editing `cluster.toml`. Use positive CPU, memory and Pod limits. This example limits each node to three Pods.

```toml
[node]
node_cpu_millis = 1000
node_memory_mib = 256
max_pods = 3
```

These values constrain scheduling. To limit a running application, set CPU and memory limits on each container. Use `--cpu-percent` and `--memory-mib` for the native Windows processes. Docker Desktop runs workloads outside that Windows job.

## Scope

- The Docker provider reads the Linux engine's capacity. Several clusters can share the same engine. Each scheduler sees only its own reservations. Set CPU and memory budgets if another cluster uses the same engine.
- In a [multi-node lab](nodes.md), each node receives a share of the engine capacity. The configured ceilings apply to each share. A drain evicts eligible Pods. In a one-node lab, replacements wait until the node is schedulable again. An untolerated `NoExecute` taint can evict a running Pod.
- Use per-container CPU and memory settings. Pod-level resource budgets, volume resizing and device plugins are outside this scope. Docker cannot clear a running memory limit. To decrease it, first reduce memory use below the new limit.
- The report is a snapshot. It does not measure CPU utilization, free RAM or node pressure. Use [kubectl top](metrics.md) for sampled CPU and memory usage. Pressure-based eviction is outside this release.

## Worker settings

Each worker API client defaults to 50 requests per second with a burst of 100. Use `--kube-api-qps` and `--kube-api-burst` to change these values. More local nodes can increase aggregate API traffic. Smaller limits can delay status updates.

By default, Docker decides how many processes and threads a workload container may start. The engine may have no limit. Use `--docker-pids-limit` to set a positive cap per container. This does not change Docker daemon settings or apply a combined Pod limit. The following optional settings restore the earlier client rates and workload cap.

```toml
[worker]
kube_api_qps = 30
kube_api_burst = 60
docker_pids_limit = 512
```

Remove `docker_pids_limit` to inherit engine policy. With an external CRI endpoint, configure process limits and log rotation in that runtime.

See the Kubernetes guides to [resource management](https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/), [affinity](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/) and [taints](https://kubernetes.io/docs/concepts/scheduling-eviction/taint-and-toleration/).
