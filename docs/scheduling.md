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

## Try a taint

```powershell
kubectl taint nodes winkube-local dedicated=lab:NoSchedule
kubectl apply -f docs/examples/scheduling.yaml
kubectl delete pod waiting
kubectl describe pod reserved
```

The taint blocks new Pods without a matching toleration. After `waiting` exits, the CPU request fits but the taint still blocks placement. Remove the taint and clean up.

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
| Capacity | CPU and memory reported by the runtime, plus its Pod slot ceiling. |
| Allocatable | The smaller of each provider value and the corresponding profile limit. |
| Requests | Effective reservations of assigned Pods, including terminating Pods until they finish or disappear. |
| Limits | Combined declared CPU and memory limits. A zero total means no positive limit was declared. |
| Remaining | Allocatable minus requests, with a minimum of zero. Other scheduling rules can still block a Pod. |

CPU uses cores or millicores. One core is 1000m. Memory uses Kubernetes quantities such as `Ki`, `Mi` and `Gi`. A Pod with several containers consumes one slot. Unassigned, Succeeded and Failed Pods consume no reservation in this report.

## Set limits

Use `--node-cpu-millis`, `--node-memory-mib` and `--max-pods` when you create a lab. Omit an option to use provider capacity. For an existing named lab, stop it before editing the `[node]` section of `cluster.toml`. Use positive integers.

```toml
[node]
node_cpu_millis = 1000
node_memory_mib = 256
max_pods = 3
```

These values constrain scheduling. To limit a running application, set CPU and memory limits on each container. Use `--cpu-percent` and `--memory-mib` for the native Windows processes. Docker Desktop runs workloads outside that Windows job.

## Scope

- The Docker provider reads the Linux engine's capacity. Its 110-slot ceiling leaves address space for network helpers. Actual workload density depends on available resources. Several labs can share the same engine. Each scheduler sees only its own lab's reservations.
- In a [multi-node lab](nodes.md), each node receives a share of the engine capacity. The configured ceilings apply to each share. A drain evicts eligible Pods. In a one-node lab, replacements wait until the node is schedulable again. An untolerated `NoExecute` taint can evict a running Pod.
- Use per-container CPU and memory requests. Replace Pods to change resource settings. Pod-level resource budgets and in-place resizing are unsupported.
- The report is a snapshot. It does not measure CPU utilization, free RAM or node pressure. Use [kubectl top](metrics.md) for sampled CPU and memory usage. Pressure-based eviction is outside this release.

See the Kubernetes guides to [resource management](https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/), [affinity](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/) and [taints](https://kubernetes.io/docs/concepts/scheduling-eviction/taint-and-toleration/).
