# Runtime integration

winKube uses a native Windows worker for Pod lifecycle. The control plane runs independently. Select the built-in Docker provider or connect to an [external CRI v1 service](external-cri.md).

An [external Linux profile](linux/README.md) uses stock Linux kubelets in place of the Windows worker. Each kubelet connects to its own Linux CRI socket. The Windows supervisor manages the control plane and the SSH gateway. A Linux profile cannot attach a local engine.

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

The worker uses generated [CRI v1](https://kubernetes.io/docs/concepts/containers/cri/) clients for a subset of the protocol. The [contract package](../upstream/internal/contract/provider.go) connects the Docker services over an in-memory listener. The external client dials one or two local Windows pipes. No external gRPC port is open. The worker uses one sandbox per Pod UID. The provider must keep the Pod network available for later [ephemeral containers](pods.md#container-lifecycle). The worker requires `MultiContainer` for a debugger and both `MultiContainer` and `InitContainers` for sidecars. A debugger that requests stdin or a terminal also requires `ContainerTTY`. Honor the CRI input and terminal flags and supply the corresponding log format. Once the Pod finishes and its members have exited, the worker calls `StopPodSandbox` to release networking. It defers `RemovePodSandbox` and container removal until deletion.

The provider reports scheduling capacity. Providers that support peer routing also report the active Pod address range. The worker verifies peer addresses against that range. Docker leaves the engine PID policy unchanged unless the user sets `--docker-pids-limit`. This limit applies to each workload container. An external runtime retains responsibility for its own PID policy and container log rotation. A provider must describe which scope and resource it enforces before exposing a portable limit.

| Owner | Responsibilities |
|---|---|
| Rust launcher | Process supervision, cluster identity and startup checks |
| [Worker](../upstream/cmd/winkube-worker) | Pod translation, restart policy, probes, scheduling status and Kubernetes streaming endpoints |
| [External client](../upstream/internal/external) | Pipe validation, image references, sandbox IPs and CRI log files |
| [Docker runtime](../upstream/internal/docker/client.go) | Image handling, container operations and Docker volumes |
| [Docker network adapter](../upstream/internal/docker/network.go) | Bridge lifecycle, DNS and forwarding, Pod connections and traffic filters |

The worker calls Version and Status, ImageStatus and PullImage, sandbox run/list/stop/remove, container create/start/list/status/stop/remove and ExecSync. Unused RPCs return Unimplemented. This subset cannot act as a drop-in runtime for an arbitrary kubelet.

The external client reads the assigned CRI log file and uses `ExecSync` for commands without stdin or a terminal. It reads `PodSandboxStatus` for the Pod IP. Interactive sessions and volume staging require runtime extensions. TCP forwarding requires a network dialer. The Kubernetes API proxy authenticates to the worker with a separate client certificate.

## Control-plane connections

The network binding supplies [ClusterDialer](../upstream/internal/network/binding.go) independently of CRI. Advertise `ClusterEgress` when the network provider can reach both Pod addresses and TCP Service listeners. A runtime IP alone does not establish this capability.

The worker accepts destinations from a successfully applied network plan. A Pod connection carries a UID and the observed sandbox attachment. The provider must verify that the attempt still owns that address. For a Service, verify the listener and use the provider's normal Service routing. Honor connection cancellation and keep the path private to the lab.

A provider with `PodDomain` must honor the computed `io.winkube.pod-domain` sandbox annotation. Use the same hosts entry for all containers that share a Pod network namespace.

The Docker bridge uses HTTP/2 streams over a private Docker exec session. The helper does not listen for these connections on a network port. Other providers can implement the same interface with their own transport.

## Node capacity

Implement `contract.CapacityProvider` and advertise `NodeCapacity` before registering a worker. Return positive CPU millicores, memory bytes and a Pod slot ceiling. Use the total pool available to this provider. The scheduler tracks assigned requests separately. Honor cancellation and return an error when the figures are unavailable.

The worker reads capacity at preflight and each heartbeat. A failed refresh closes admission until the provider recovers. The `Resources` capability covers container resource settings separately. Only enable `Resources` when the provider can honor the translated settings.

Enable `ContainerResize` for the CRI v1 live update path. Return the running container's ID and Linux resource settings from `ContainerStatus`. Apply changes synchronously through `UpdateContainerResources`. Return `Unimplemented` for an unsupported operation. The worker checks CPU shares, quota, period and memory limit on the same attempt after an update. Memory requests and extended resources affect admission. They do not grant additional runtime access.

See [scheduling](scheduling.md) for the profile options and [resource tests](../upstream/cmd/winkube-worker/resources_test.go) for a provider that uses the generated CRI clients without Docker.

## SELinux enforcement

The worker uses [Kubernetes security context precedence](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/securitycontext/util.go). It sends the Pod label in `LinuxSandboxSecurityContext.selinux_options` and the effective member label in `LinuxContainerSecurityContext.selinux_options`. Preserve both when the runtime handler configures namespaces.

[CRI v1](https://github.com/kubernetes/kubernetes/blob/v1.37.4/staging/src/k8s.io/cri-api/pkg/apis/runtime/v1/api.proto) permits optional runtime conditions. The following condition is specific to winKube.

```json
{"type":"winkube.local/SELinuxEnforcing","status":true}
```

Return this condition once in `StatusResponse.status.conditions` only when every handler, including the default, enforces requested labels. Omit it when SELinux is permissive or disabled. Reject an operation if enforcement becomes unavailable. The client checks the condition on connection and again for labeled requests, including container start. The runtime remains responsible for enforcement between checks and during execution.

A provider that implements `SELinuxRelabel` must honor the CRI mount flag `selinux_relabel` on private volumes and preserve labels when files change. Neither current adapter advertises this capability. The external adapter cannot stage volumes. The Docker adapter refuses label and relabel requests before it creates a sandbox or workload.

## Pod fields and security

When a container reads its Pod IP at startup, `PodSandboxStatus` must return the current ready sandbox, its Pod UID and the cluster and node labels supplied by the worker. The worker uses the sandbox IPv4 address before it expands command arguments. A missing address or identity mismatch blocks that container.

`RuntimeDefaultSeccomp` describes support for an explicit CRI runtime-default profile. The Docker capability listing describes the adapter. The running worker checks the Linux engine during capacity discovery and again at container creation. External runtimes must enforce the profile or refuse creation. See [security settings](security.md#runtimedefault-seccomp).

## Resource metrics

Set `ResourceMetrics` only when the provider implements CRI v1 `ContainerStats`. Authorize each runtime ID and return the same ID in `attributes.id`. Supply timestamped cumulative `cpu.usage_core_nano_seconds` and `memory.working_set_bytes`. Use distinct IDs when a container restarts. The [collector](../upstream/internal/metrics/collector.go) computes the CPU rate and publishes only complete Pod samples.

The [Docker adapter](../upstream/internal/docker/stats.go) uses a single engine statistics read per sample. It subtracts inactive file cache when available. Follow the [resource metrics pipeline](https://kubernetes.io/docs/tasks/debug/debug-cluster/resource-metrics-pipeline/) for measurement semantics.

## Local multi-node support

Advertise `MultiNode` only if the provider can keep Pods on distinct logical nodes in the same runtime. Preserve `contract.Node` on created containers and report the label during inventory. A missing node label identifies a legacy container from the original node. A conflicting assignment prevents reconciliation.

The [worker group](../upstream/cmd/winkube-worker/nodes.go) reads the provider pool once per heartbeat. It divides capacity before applying node ceilings. The group combines all local Pods for DNS and Service planning. Keep a single shared network and one provisioner per lab.

The [local claim table](../upstream/cmd/winkube-worker/claims.go) reserves a Pod's claims together. More than one Pod can hold a claim on the same node. A Pod on another node waits for release. Each mount still requires a valid PVC and PV binding. The table only coordinates workers in this process.

## Container output

The worker uses CRI `ExecSync` for exec hooks. HTTP actions and gRPC probes use the network dialer for the selected instance. A sleep hook runs in the worker and honors cancellation.

The optional `TerminationFile` capability requires a [termination reader](../upstream/internal/contract/termination.go). The worker passes the destination inside the container. The provider supplies a fresh file for each attempt and reads it by container ID after exit. Log fallback uses the same attempt's output. See [termination messages](workloads.md#termination-messages).

Implement `Logs` with the [provider contract](../upstream/internal/contract/provider.go). Authorize the instance ID. Send timestamped stdout and stderr fragments to the sink in order. Include the original newline when present. Keep each fragment within one line. The worker can copy the data before the callback returns.

Use `Tail = -1` for all retained output. Zero starts at the end. Honor the start time and follow flag. Stop on context cancellation or the first sink error. A byte limit can end a follow request even when the container keeps running. Make completed output available until container removal.

The worker writes CRI records for the previous attempt. It owns retention and log selection.

## Network provider

The worker [selects a network](../upstream/cmd/winkube-worker/network_binding.go) before it opens the runtime. The [binding](../upstream/internal/network/binding.go) gives the worker an optional network provider and a separate Pod dialer. The worker reports the capabilities of the selected pair. A cluster can use the runtime's Pod network without a winKube Service provider.

The runtime owns the sandbox attachment. An external runtime can invoke [CNI plugins](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/network-plugins/) on its host. winKube reads the sandbox address through CRI. It never invokes the same attachment chain again. The runtime adapter supplies the verified address in the internal `network.PodAddress` annotation.

A local network provider can implement `network.NodeProvider` to supply a private IPv4 address for each logical node. Keep the address stable during the session. Apply `Plan.NodeListeners` to the corresponding node namespace. Use the listener's bind address, protocol and port as its identity. Remove retired listeners when the plan changes.

Only enable `NodeNetwork` when the runtime can join that exact private namespace. `HostPort` requires support for CRI port mappings and the local node network. Pass the sandbox DNS configuration through CRI when `CustomDNS` is enabled. Providers that replace configured nameservers can request a read-only resolver projection with `ResolverFiles`. Host aliases require read-only file subpaths.

Implement [network.Provider](../upstream/internal/network/plan.go) to manage cluster networking. Return the DNS server from `OpenNetwork`. Use `ApplyNetwork` to replace routes and records, including deletions. A provider can implement `ServiceStager` to defer new listener addresses. It must retain current addresses that still exist and process removals on every pass. The worker rebuilds deferred entries from the API before the next pass. Each revision identifies one full snapshot within a coordinator session. Reject stale handles and retry a failed update from fresh inventory. `CloseNetwork` removes only resources owned by this cluster and must tolerate a repeated call.

The dialer connects a verified container attempt to a Pod port for TCP forwarding, probes and HTTP hooks. The Docker implementation uses the bundled Linux helper. The external CRI client leaves the dialer unavailable.

## Pod and storage capabilities

The optional features `MultiContainer`, `InitContainers` and `PersistentVolumes` are independent. With multiple members, preserve the sandbox address and loopback across individual container exits. The worker sets the `contract.SharedSandbox` annotation when several members need the same namespaces. Report every member with its CRI metadata name, attempt and Pod UID. Include stopped init containers until sandbox removal so their logs remain available.

Implement `contract.PersistentStorage` to support local claims. Scope each claim UID to the cluster. Make provisioning and reclamation safe to repeat. Return an opaque mount source from `Prepare`. Refuse a missing backing volume during mount. A read-only claim must stay read-only. Only reclaim persistent storage on an explicit controller request. Sandbox cleanup removes ephemeral data.

### Mounted files

Advertise `Files` and `LiveFiles` together for file projections. Implement [ProjectionUpdater](../upstream/internal/contract/provider.go) to replace a volume on the specified sandbox and container attempt. Reject stale identities. Keep the previous generation on a source read failure. An optional `ProjectionBatcher` can prepare several independent volumes for one attempt. Return one opaque source per volume and discard unpublished mounts on failure.

Enable `IdentityFiles` only with live file support. Keep each `Sensitive` volume in memory from staging through removal. Mount it read-only in the workload. Accept the entire generation, including other sources in the same volume. Never write the payload to a host file or a container layer. The worker requests credentials with the assigned node identity. The provider receives only the files for that mount.

The worker sends relative subpaths by container destination. Enable `SubPath` only when the provider can confine the mount to its volume. The provider must keep the original subpath binding during file updates. `MemoryEmptyDir` requires a shared memory filesystem that survives individual container exits. `FileGroup` adds the requested group to the container and applies group ownership to supported ephemeral volumes.

For `HostPath`, resolve a canonical Linux path below the assigned node's private filesystem. Never pass the requested string as an engine bind source. Use the prepared mount handle and authorize each destination and read-only requirement. Implement `NodeStorage` to release these files at cluster shutdown. A worker replacement must be able to recover the same node storage.

The worker checks `Sysctls` before creating a sandbox. Apply them once in the Pod namespaces through `LinuxPodSandboxConfig`. The provider must verify the values it receives against its current support and reject network settings in a shared network namespace.

For `ImageVolume`, the worker resolves the reference with the CRI image service and supplies the resolved ID in the read-only CRI mount. Image volumes have no Windows host path. Check the installed engine and its image store before using this feature.

## Network policies

The worker translates Kubernetes policies to [provider-neutral rules](../upstream/internal/network/policy.go). Each selected Pod has separate ingress and egress directions. An isolated direction allows new connections only if a rule matches. Ports refer to the final destination. The Service plan includes permitted destinations for each original source IP.

A provider must advertise `NetworkPolicy` only when it can enforce direct Pod traffic and Service traffic. Apply the desired rules before starting a selected Pod. Reconcile label changes and policy removal for running Pods. Do not start an affected workload when a required filter cannot be installed.

## Connect a CRI service

Implement the calls above and retain the labels sent with each request. Return the sandbox UID and cluster label on discovery. Accept a Windows `log_directory` and a relative `log_path`. Use `stdout` and `stderr` records with CRI `P` and `F` flags. Apply the Linux security context, including the runtime default seccomp profile. Reject settings the runtime cannot enforce. The [test server](../upstream/test/cripipe) shows the protocol used by the local integration test.

Use distinct IDs for different attempts. Return `NotFound` from `ContainerStats` for an unknown ID when the runtime supports statistics. Return `Unimplemented` to omit metrics. See [external capabilities](external-cri.md#supported-features).

## Provider extensions

`contract.Provider` supplies the runtime and image clients. The worker checks the combined runtime and network features before creating containers. Optional features are disabled by default. Run `winkube capabilities --engine docker` to inspect the bundled pair.

The provider scopes inventory and cleanup to objects it owns. It preserves the cluster and Pod UID labels, attempt numbers and Pod storage across container restarts. Provider-specific paths and engine handles stay outside the Pod translator. The [worker tests](../upstream/cmd/winkube-worker/worker_test.go) cover this boundary.

The external client needs no additional provider registration. Install and manage the runtime separately.
