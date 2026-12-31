# Connect a local CRI runtime

Use this option if you already run a trusted [CRI v1 service](https://kubernetes.io/docs/concepts/containers/cri/) on this PC. The service must run **Linux amd64** containers and accept Windows paths for container logs. A Windows-only container engine cannot run these Pods. For a lab with built-in Services and storage, use the [Docker quick start](quick-start.md).

## Connect a worker

1. Start the runtime and its Pod network. If it uses [CNI](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/network-plugins/), configure the plugins on the runtime host. Check the runtime documentation for its [Windows named pipe](https://kubernetes.io/docs/setup/production-environment/container-runtimes/). Use a pipe restricted to authorized local clients.
2. Replace `my-runtime` below with its pipe name. Set a scheduling budget within the resources available to the runtime. CRI has no portable host capacity query.
3. Create a profile and check its capabilities.

```powershell
winkube create lab --cri-endpoint npipe://./pipe/my-runtime --node-cpu-millis 2000 --node-memory-mib 2048 --max-pods 12
winkube --cluster lab capabilities --engine cri
```

If the image service has a separate pipe, add `--cri-image-endpoint npipe://./pipe/my-images` to the create command. To select a runtime handler, add `--cri-handler NAME`. Otherwise the runtime uses its default handler.

4. Check the returned runtime name and the `network` field. The value `runtime` means the CRI service owns Pod networking. Start the worker and run a Pod. This example disables automatic ServiceAccount token mounting because the external CRI adapter cannot stage projected files.

```powershell
winkube --cluster lab up --engine cri
winkube --cluster lab kubectl get nodes -o wide
winkube --cluster lab kubectl run demo --image=alpine:3.22 --restart=Never --overrides='{"spec":{"automountServiceAccountToken":false}}' --command -- sleep 600
winkube --cluster lab kubectl wait pod/demo --for=condition=Ready --timeout=120s
winkube --cluster lab kubectl exec demo -- uname -m
winkube --cluster lab kubectl delete pod demo
winkube --cluster lab down
```

Keep the runtime available until `down` completes. winKube saves the original endpoint for cleanup. If the pipe disappears, restore the service and run `down` again. The external service keeps running. Use separate profiles for runtimes with different storage or network features.

## Supported features

| Feature | External CRI behavior |
|---|---|
| Node | One local worker. The profile sets CPU, memory and Pod slots for scheduling. Set container limits separately. |
| Workloads | Init containers, native sidecars and application containers share one sandbox. An [ephemeral container](pods.md#container-lifecycle) can join that sandbox. The runtime supplies a Pod IP and resolver. |
| Commands | Exec probes and non-interactive `kubectl exec` use `ExecSync`. Commands have a 60-second timeout. Stdin and terminals are unavailable. |
| Logs | The runtime writes CRI records under the profile's `cri-logs` directory. Configure rotation in the runtime. winKube retains the previous attempt separately. |
| Metrics | Check `ResourceMetrics`. The worker probes `ContainerStats` for a missing ID. It enables metrics on a `NotFound` response. Usage needs two valid samples. |
| Lifecycle | Exec and sleep hooks are available. Log fallback uses CRI logs. The external client does not mount a termination file. A custom termination file path is unsupported. |
| Networking | The runtime manages connectivity. Service routing, cluster DNS, port forwarding, network probes and HTTP hooks are unavailable on this path. A declared container port stays private to the runtime network. The client passes `dnsConfig` to the runtime. It rejects `hostPort`, `hostNetwork` and `hostAliases` on this path. The adapter does not provide `ClusterEgress` for API proxy or Service-backed webhook requests. It rejects `spec.subdomain` because it cannot set the sandbox domain. |
| Resize | The client can submit CRI v1 updates. The runtime must implement `UpdateContainerResources` and report Linux resources in `ContainerStatus`. CRI has no discovery flag for this operation. See [resize conditions](scheduling.md#resize-a-running-pod). |
| Workload identity | Set `spec.automountServiceAccountToken: false` for Pods that need no API token. An automatic or explicit projection produces `UnsupportedSpec`. |
| SELinux | [Process labels](security.md#selinux) require a service that reports the [winKube enforcement condition](runtime.md#selinux-enforcement). Volume relabeling is unavailable. |
| Isolation | The worker forwards the [base safe sysctls](security.md#pod-sysctls) through the Linux Pod sandbox. Privileged containers and host PID or IPC namespaces are unsupported. |
| Policy and storage | Pods that require volumes or match a NetworkPolicy report `UnsupportedSpec`. The worker stops selected containers on reconciliation. Use Docker for policy enforcement. |

The API can store a Service even when the provider cannot route it. Check the features before applying manifests. A policy change can take time to reach the worker. Use a runtime with the isolation you require before you start Pods.

## Check compatibility

The worker checks the pipe owner and calls `Version`, `Status` and `ImageStatus`. Both `RuntimeReady` and `NetworkReady` must be true. The handler must match the advertised list when one is present. Use a local pipe owned by your account, SYSTEM or the built-in Administrators group. Do not put credentials in the URI.

The [integration test](../scripts/test-cri.ps1) runs real Linux containers through a separate Docker-backed CRI server. It exercises the protocol on Windows. Results apply only to that test server. See the [runtime contract](runtime.md) for implementation details.
