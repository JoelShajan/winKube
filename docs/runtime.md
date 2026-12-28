# Runtime integration

winKube uses a native Windows worker for Pod lifecycle. The control plane runs independently. Select the built-in Docker provider or connect to an [external CRI v1 service](external-cri.md).

The [independent worker](worker-enrollment.md) uses these same clients. Each enrollment has its own runtime ownership scope. Authenticate to the control plane before opening the provider or removing objects. Use the Pod UID and sandbox ID to reconcile local state. The upstream Node authorizer checks access to the API. It cannot validate operations on a local engine.

## Boundary

```text
Kubernetes API ← client-go → Windows worker
                                  │
                       CRI v1 runtime and image clients
                                  │
                     ┌────────────┴────────────┐
             In-process gRPC             Local named pipes
              Docker adapter             External runtime
```

The worker uses generated [CRI v1](https://kubernetes.io/docs/concepts/containers/cri/) clients for a subset of the protocol. The [contract package](../upstream/internal/contract/provider.go) connects the Docker services over an in-memory listener. The external client dials one or two local Windows pipes. No external gRPC port is open. The worker uses one sandbox per Pod UID. The provider supplies shared networking for Pods with multiple members.

| Owner | Responsibilities |
|---|---|
| Rust launcher | Process supervision, cluster identity and startup checks |
| [Worker](../upstream/cmd/winkube-worker) | Pod translation, restart policy, probes, scheduling status and Kubernetes streaming endpoints |
| [External client](../upstream/internal/external) | Pipe validation, image references, sandbox IPs and CRI log files |
| [Docker adapter](../upstream/internal/docker) | Image handling, container operations, Docker volumes and the network data plane |

The worker calls Version and Status, ImageStatus and PullImage, sandbox run/list/stop/remove, container create/start/list/status/stop/remove and ExecSync. Unused RPCs return Unimplemented. This subset cannot act as a drop-in runtime for an arbitrary kubelet.

The external client reads the assigned CRI log file and uses `ExecSync` for commands without stdin or a terminal. It reads `PodSandboxStatus` for the Pod IP. Interactive sessions, TCP forwarding and volume staging require provider extensions. The Kubernetes API proxy authenticates to the worker with a separate client certificate.

## Node capacity

Implement `contract.CapacityProvider` and advertise `NodeCapacity` before registering a worker. Return positive CPU millicores, memory bytes and a Pod slot ceiling. Use the total pool available to this provider. The scheduler tracks assigned requests separately. Honor cancellation and return an error when the figures are unavailable.

The worker reads capacity at preflight and each heartbeat. A failed refresh closes admission until the provider recovers. The `Resources` capability covers container resource settings separately. For a future winELF provider, report the CPU and memory available to its workloads. Only enable `Resources` when the provider can honor the translated settings.

See [scheduling](scheduling.md) for the profile options and [resource tests](../upstream/cmd/winkube-worker/resources_test.go) for a provider that uses the generated CRI clients without Docker.

## Resource metrics

Set `ResourceMetrics` only when the provider implements CRI v1 `ContainerStats`. Authorize each runtime ID and return the same ID in `attributes.id`. Supply timestamped cumulative `cpu.usage_core_nano_seconds` and `memory.working_set_bytes`. Use distinct IDs when a container restarts. The [collector](../upstream/internal/metrics/collector.go) computes the CPU rate and publishes only complete Pod samples.

The [Docker adapter](../upstream/internal/docker/stats.go) uses a single engine statistics read per sample. It subtracts inactive file cache when available. A future provider can report counters from its own process accounting. Follow the [resource metrics pipeline](https://kubernetes.io/docs/tasks/debug/debug-cluster/resource-metrics-pipeline/) for measurement semantics.

## Local multi-node support

Advertise `MultiNode` only if the provider can keep Pods on distinct logical nodes in the same runtime. Preserve `contract.Node` on created containers and report the label during inventory. A missing node label identifies a legacy container from the original node. A conflicting assignment prevents reconciliation.

The [worker group](../upstream/cmd/winkube-worker/nodes.go) reads the provider pool once per heartbeat. It divides capacity before applying node ceilings. The group combines all local Pods for DNS and Service planning. Keep a single shared network and one provisioner per lab. A future winELF adapter can use the same contract.

The [local claim table](../upstream/cmd/winkube-worker/claims.go) reserves a Pod's claims together. More than one Pod can hold a claim on the same node. A Pod on another node waits for release. Each mount still requires a valid PVC and PV binding. The table only coordinates workers in this process. See the [separate-host acceptance plan](distributed-testing.md) for the distributed requirements.

## Container output

Implement `Logs` with the [provider contract](../upstream/internal/contract/provider.go). Authorize the instance ID. Send timestamped stdout and stderr fragments to the sink in order. Include the original newline when present. Keep each fragment within one line. The worker can copy the data before the callback returns.

Use `Tail = -1` for all retained output. Zero starts at the end. Honor the start time and follow flag. Stop on context cancellation or the first sink error. A byte limit can end a follow request even when the container keeps running. Make completed output available until container removal.

The worker writes CRI records for the previous attempt. It owns retention and log selection. A winELF adapter can supply the same records without implementing the Kubernetes HTTP handler or creating Docker log files.

## Network provider

The optional [network.Provider](../upstream/internal/network/plan.go) interface has no Docker dependency. The worker resolves Kubernetes Services and EndpointSlices into a full snapshot. The provider configures Pod networking and returns Pod addresses through CRI container annotations. The worker publishes these addresses in Pod status.

Implement `OpenNetwork` to return the DNS server for a lab. Accept the sandbox DNS settings and attach the workload to the lab. Supply `network.PodAddress` on each live instance. Implement `ApplyNetwork` to replace routes and records, including deletions. Apply a snapshot only after successful discovery. `CloseNetwork` removes only resources owned by this cluster and must tolerate a repeated call.

The Docker implementation uses the bundled Linux helper. A future winELF provider can use its own TCP/IP stack and consume the same plan without running that helper. Report supported features in `Capabilities()`.

## Pod and storage capabilities

The optional features `MultiContainer`, `InitContainers` and `PersistentVolumes` are independent. With multiple members, preserve the sandbox address and loopback across individual container exits. The worker sets the `contract.SharedSandbox` annotation when several members need the same namespaces. Report every member with its CRI metadata name, attempt and Pod UID. Include stopped init containers until sandbox removal so their logs remain available.

Implement `contract.PersistentStorage` to support local claims. Scope each claim UID to the cluster. Make provisioning and reclamation safe to repeat. Return an opaque mount source from `Prepare`. Refuse a missing backing volume during mount. A read-only claim must stay read-only. Only reclaim persistent storage on an explicit controller request. Sandbox cleanup removes ephemeral data.

For winELF, ordinary sockets must support Pod loopback. A shared-memory optimization is optional. The worker has no dependency on the transport.

## Network policies

The worker translates Kubernetes policies to [provider-neutral rules](../upstream/internal/network/policy.go). Each selected Pod has separate ingress and egress directions. An isolated direction allows new connections only if a rule matches. Ports refer to the final destination. The Service plan includes permitted destinations for each original source IP.

A provider must advertise `NetworkPolicy` only when it can enforce direct Pod traffic and Service traffic. Apply the desired rules before starting a selected Pod. Reconcile label changes and policy removal for running Pods. Do not start an affected workload when a required filter cannot be installed. A future winELF provider can enforce this plan in its own network stack.

## Connect a CRI service

A runtime such as winELF can use the existing external client. Implement the calls above and retain the labels sent with each request. Return the sandbox UID and cluster label on discovery. Accept a Windows `log_directory` and a relative `log_path`. Use `stdout` and `stderr` records with CRI `P` and `F` flags. Apply the Linux security context, including the runtime default seccomp profile. Reject settings the runtime cannot enforce. The [test server](../upstream/test/cripipe) shows the protocol used by the local integration test.

Use distinct IDs for different attempts. Return `NotFound` from `ContainerStats` for an unknown ID when the runtime supports statistics. Return `Unimplemented` to omit metrics. See [external capabilities](external-cri.md#supported-features).

## Add a provider with extensions

1. Supply runtime and image clients through `contract.Provider`. For an external process, use an authenticated local transport with access restricted to the user. Keep the in-process transport private.
2. Return the supported features in `Capabilities()`. The zero value disables optional features. The worker rejects requests for unavailable capabilities before container creation. Check `winkube capabilities` for the bundled adapter.
3. Store the cluster and Pod UID labels on owned objects. Scope inventory queries to that cluster. Preserve attempt numbers across discovery. Remove only owned objects. A container restart must retain Pod storage until sandbox removal.
4. Implement supported stream and staging operations. Keep any provider-specific path or engine handle outside the Pod translator. Never interpret a user mount as a host filesystem path.
5. Register the provider in the worker factory. Add its selection to the launcher. Run the [contract tests](../upstream/cmd/winkube-worker/worker_test.go) with the new provider. Test log delivery, exit status and cleanup on real workloads before release.

The external client needs no additional provider registration. Install and manage the runtime separately.
