# Native control plane

## Process boundary

winKube runs in the background by default under the current Windows account. Each control plane component has its own process. Control-plane-only mode needs no container engine.

```text
winkube.exe
  ├─ etcd.exe                    TLS client port 12379, peer port 12380
  ├─ kube-apiserver.exe          HTTPS port 16443 → etcd
  ├─ kube-controller-manager.exe → API
  ├─ kube-scheduler.exe          → API
  └─ winkube-worker.exe          → API and local runtime (optional)

kubectl.exe → https://127.0.0.1:16443
```

The supervisor checks the binaries and loopback ports before startup. It opens the cluster directory with an exclusive file lock. On first use it creates credentials in a staging folder. A rename publishes the complete set.

The supervisor configures API aggregation before it starts the API server, including when the lab has no worker. The API server uses a dedicated client certificate to forward user identity to extension servers. Existing profiles retain their aggregation credentials in `pki/metrics`. The local metrics API registers only when a worker supplies a listener.

The supervisor places itself in a Windows Job Object before it starts child processes. Children inherit job membership at creation. The job handle stays in the parent until process exit. Windows terminates remaining members when the final handle closes. This covers an abrupt supervisor exit.

The supervisor starts etcd and the API server. An optional worker prepares the runtime and network at the same time. A native TLS client checks /readyz with the local administrator identity. After that check passes, the supervisor starts the controller manager and scheduler. It verifies the worker grants and signals the worker through a private pipe. The worker waits for this signal before it opens the enrollment gateway or starts reconciliation. If the default account is missing, the launcher requests it through the API and verifies the result. Worker mode also requires its initial reconciliation before the launcher can signal readiness.

The launcher serializes lifecycle changes with a command lock. The supervisor watches for a stop request and stops the worker first. It sends Ctrl+Break to the remaining child groups in reverse order. It allows 16 seconds for the worker to stop and eight seconds for each other component. If a component exits unexpectedly, the supervisor restarts the whole control plane. It permits three recoveries per minute. A new session rotates the last log. Child processes also rotate near the configured size. New profiles default to 10 MiB.

## Source map

See the [source guide](docs/source.md) for the Rust and Go boundary, worker packages and test coverage.

| File | Responsibility |
|---|---|
| `src/readiness.rs` | Check API readiness over mutual TLS. |
| `src/hello.rs` | Submit the sample manifest through kubectl and display its logs. |
| `src/profile.rs` | Select and validate cluster profiles. |
| `src/main.rs` | Parse CLI options and resolve local paths. |
| `src/components.rs` | Define component arguments and ports. |
| `src/private.rs` | Validate restored lab ownership, access rules and credential paths. |
| `src/renewal.rs` | Exchange stopped-lab credentials and recover interrupted directory moves. |
| `src/cluster.rs` | Own the state lock and publish credentials. |
| `src/credentials.rs` | Issue certificates and write kubeconfigs. |
| `src/lifecycle.rs` | Start the supervisor and coordinate user commands. |
| `src/logs.rs` | Capture component output and rotate logs. |
| `src/diagnose.rs` | Summarize local health and Kubernetes status for a diagnostic report. |
| `src/supervisor.rs` | Manage process lifetime and readiness. |
| `src/windows.rs` | Encapsulate Windows ACLs and Job Objects. |
| `upstream/go.mod` | Pin Go source versions for Windows builds. |
| `tests/native.rs` | Exercise the live API in an isolated lab. |

## Trust boundary

The API requires client authentication. It uses Node and RBAC authorization. The dedicated admin config grants full local cluster access. The scheduler and controller manager have separate identities. A separate certificate authority protects etcd. The CA private keys exist only during setup. Each cluster gets fresh random keys.

The Windows directory ACL limits access to the owner and LocalSystem. All processes run as the same user. The job handles cleanup and does not isolate hostile programs. Only use trusted manifests and trusted directories. The database contains plaintext application data.

## Persistent workload worker

`up --engine docker` enables a Windows worker for the session. The supervisor starts it after the API is ready. It uses a separate certificate authority under `pki/worker`. The API applies Node authorization and NodeRestriction admission. Existing lab credentials remain valid. Each local node uses a distinct `system:node:<name>` client certificate. The worker accepts HTTPS log, exec and port-forward requests only from the authenticated API proxy on loopback.

The worker reads assigned Pods and compares their UIDs with the local provider inventory. Kubernetes controllers own Deployments and Jobs. The worker handles individual container lifecycle, health checks and Pod status. A failed list operation cannot authorize cleanup.

The worker checks security settings across all init and application containers before starting a Pod. The provider checks the translated Linux settings at the CRI boundary. When the Downward API needs the Pod IP, the worker reserves the sandbox first and verifies its identity. Local Service variables come from the last network snapshot applied by the provider.

The [runtime contract](docs/runtime.md) uses Kubernetes CRI v1 clients. The Docker provider implements the required service methods over in-process gRPC. Its Windows named pipe stays inside the Docker package. The [external provider](upstream/internal/external) opens local Windows pipes to existing runtime and image services. The same worker handles both providers. The supervisor records the selected endpoint for cleanup. It never starts or stops the external service.

The worker reads the external Pod IP from `PodSandboxStatus`. It sends no host port bindings. It maps non-interactive exec to `ExecSync` and reads [CRI records](upstream/internal/crilog) from the profile. The runtime can supply container usage. The profile supplies the scheduling budget for one node.

The external client has no Service or storage extension. It checks NetworkPolicy selectors before admission and retires selected containers. See [external CRI](docs/external-cri.md) for feature limits.

The Rust supervisor has no image handling or Pod lifecycle policy. A separate client command, `hello`, submits a sample Pod and reads the result through kubectl. It uses the same worker as any other workload.

The [worker](upstream/cmd/winkube-worker/hooks.go) delegates hook dispatch to the pinned Kubernetes lifecycle runner. CRI ExecSync targets the current container. HTTP actions and gRPC health checks use the provider's connection to that instance. A pending start or stop runs outside the main reconciliation loop.

All local nodes in a cluster share one probe pool. The default is 16 active calls. The top-level `probe_concurrency` setting in `cluster.toml` sets the pool capacity for the worker process. Each container attempt has a separate result channel for each probe type. Only the reconciliation loop applies results to Pod status. It discards results from replaced attempts.

If a container loses its sandbox between the two CRI inventory reads, the worker repeats both reads once. An incomplete second snapshot blocks cleanup and stream access.

For Docker, a [provider-owned file](upstream/internal/docker/termination.go) carries the termination message. The provider mounts one file from a fresh volume for each attempt. A stopped helper reads the file after exit. The worker bounds the result before putting it in Pod status.

See [startup measurements](docs/startup.md) for the latency comparison and method.

## Local worker group

One native [worker process](upstream/cmd/winkube-worker/nodes.go) manages the logical nodes in a lab. Preflight checks the requested count against provider CPU, memory, Pod slots and the available loopback address range. Each node owns a Kubernetes client, Pod state and a mutually authenticated streaming endpoint on its own loopback address. The Docker provider assigns each local node a private IPv4 address on the lab bridge. The worker reports this address as Node InternalIP and Pod hostIP. The API server selects the node hostname for streaming. The egress gateway maps the registered hostname and port to the corresponding loopback listener. Each listener has a serving certificate for its node name. The first node retains its original client keys. The supervisor builds trust bundles from the configured issuers at startup. The API proxy authenticates to each endpoint with its dedicated client certificate.

The [inventory coordinator](upstream/cmd/winkube-worker/ownership.go) reads assigned Pods through each node identity. It checks ownership before distributing containers to node controllers. A failed list stops that pass before orphan cleanup or network changes. The primary identity reads Services and EndpointSlices. The provider receives one combined plan. A single storage controller provisions volumes. The group reserves ReadWriteOnce claims until the previous node releases them.

The [lifecycle commands](src/nodes.rs) use kubectl and the existing lab credentials. A successful stop records a local maintenance marker after drain. The worker uses it when reporting Ready and allocatable capacity. A start clears the marker before waiting for readiness. Cluster shutdown removes the managed registrations. Node keys and explicit stop markers survive shutdown.

All logical nodes share a host and worker process. [Enrolled workers](docs/worker-enrollment.md) run in separate processes. The tests used a single host.

## Enrolled workers

The [host commands](src/hosts.rs) use the same installation on both PCs. The joining PC creates its key in a private directory. The control plane checks the request against an explicit Node name, IPv4 address and SHA-256 fingerprint. An ephemeral per-enrollment issuer signs the Node client and serving certificates. Its private key is discarded. The operator accepts the public response on the joining PC using a second fingerprint.

Enrollment and revocation require a stopped control plane. The supervisor rebuilds the API client and worker server trust bundles on startup. A lab without approvals has no enrollment listener. For a lab with an approved peer, the [gateway](upstream/internal/enrollment/gateway.go) accepts mutual TLS at the configured address. It checks the client certificate against the address assignment. It forwards only to this lab's loopback API. The inner Kubernetes TLS session preserves Node authorization and NodeRestriction. Neither etcd nor the runtime socket is forwarded.

Each worker uses the [upstream Lease controller](upstream/cmd/winkube-worker/lease.go) and kubelet's Node owner-reference helper. The Lease records liveness separately from the capacity and Ready updates. Kubernetes handles the transition to Unknown when heartbeats stop. Each joined process publishes its own Node status, capacity and stream endpoint. The worker authenticates before opening the runtime. Its client certificate fingerprint scopes container ownership, so replacing a credential cannot transfer cleanup rights. The worker process belongs to the joining CLI's Windows job. Its lifetime is independent of the control-plane supervisor.

For Docker, the coordinating worker runs the Service and DNS helpers. The [peer inventory](upstream/cmd/winkube-worker/peers.go) uses authenticated worker endpoints and expires stale addresses. The coordinator checks EndpointSlice membership against the remote Pod UID and address. Remote addresses never become local cleanup targets. Docker membership requires a shared network. External CRI providers supply their own networking.

## Node resources and scheduling

A worker provider implements [capacity discovery](upstream/internal/contract/provider.go). The Docker adapter reads CPU and memory from the local engine and reserves 110 Pod slots per local node by default. Peer address reservations do not add compute capacity. The [worker](upstream/cmd/winkube-worker/capacity.go) splits the provider pool across configured nodes, applies optional per-node ceilings and publishes Node capacity and allocatable resources through a status update. This preserves labels, taints and the cordon setting. The worker refreshes capacity with its heartbeat. A failure after registration marks the node NotReady, sets allocatable values to zero and suspends new admissions until recovery.

The upstream scheduler selects a node and tracks assigned Pod requests. The worker performs a [final fit check](upstream/cmd/winkube-worker/admission.go) for new bindings, including Pods that specify a node directly. It accounts for running workloads before considering new assignments. It leaves existing workloads in place if capacity drops. Controller-managed taint eviction and scheduler preemption remain upstream responsibilities.

The [allocation logic](upstream/cmd/winkube-worker/allocation.go) separates the requested Pod spec from its admitted settings. It reserves increases before starting runtime work and retains earlier requests until a decrease takes effect. The [worker](upstream/cmd/winkube-worker/resize.go) sends live changes through CRI v1 and checks the same container ID before reporting the result. An explicit restart policy uses the existing shutdown and log paths.

The worker preserves [extended resources](upstream/cmd/winkube-worker/extended.go) advertised in Node status. It checks current node counters before admitting new requests. These counters have no associated host device access.

The [resource report](upstream/cmd/winkube-worker/resources.go) reads the Node and assigned Pods with the worker certificate. It uses upstream helpers to calculate effective requests and limits. The launcher invokes this read-only command without connecting it to an engine. See the [scheduling guide](docs/scheduling.md) for a worked example.

## Resource metrics and autoscaling

The worker sends the [collector](upstream/internal/metrics/collector.go) a snapshot of active application container IDs and labels. The collector samples CRI ContainerStats every five seconds with a bounded number of concurrent reads. CPU uses the change in the cumulative core time divided by the measurement interval. Memory uses the working set. Incomplete Pods and expired readings are omitted. A logical node reports the sum of its assigned application containers.

The supervisor registers `metrics.k8s.io` v1 and v1beta1 through Kubernetes API aggregation. A private ExternalName Service points to localhost. Each APIService uses the active listener port and the lab's metrics CA. The aggregation proxy and extension authenticate each other. Registration remains with the supervisor. The worker receives no authority to modify APIServices. Starting the lab without a metrics provider removes winKube's registrations.

The extension serves read-only JSON and Kubernetes protobuf. The Kubernetes controller manager runs the standard [HorizontalPodAutoscaler](docs/metrics.md). The worker has no scaling loop.

## Host isolation

The native API server explicitly disables privileged containers. The worker checks container security before starting any Pod member. Both adapters check the translated Linux security context. The worker uses the upstream kubelet sysctl admission rules with the provider's safe list. Only the sandbox owner sets sysctls. The Docker provider uses the engine kernel release for Linux version gates.

The worker resolves SELinux labels with upstream Kubernetes security context rules. Process labeling and volume relabeling are separate provider capabilities. The external adapter checks the [runtime enforcement condition](docs/runtime.md#selinux-enforcement) before forwarding a labeled request. The Linux runtime owns enforcement.

Each local Docker node has a [private filesystem](upstream/internal/docker/node_storage.go) backed by an owned volume. The [volume writer](upstream/internal/projection/node_files.go) runs without a network and uses a confined filesystem root. It checks the object type and prepares requested files or directories under a lock. The adapter checks node and volume ownership before mounting each subpath. A Pod deletion releases its access. Cluster shutdown releases the volume.

The worker projects a managed hosts file for ordinary Pods. An explicit mount at `/etc/hosts` takes precedence. A local host-network Pod inherits the logical node file unless it requests private aliases.

## Pod sandbox and storage

The worker checks all init and application containers before startup. A Pod slot owns one CRI sandbox. Each container name has its own attempt count, backoff and probes. The [Pod reconciler](upstream/cmd/winkube-worker/pod.go) waits for each ordinary init container to finish and each native sidecar to start. A sidecar readiness probe contributes to Pod readiness. The worker checks each new ephemeral container separately. It reports a rejected debugger in `ephemeralContainerStatuses` and keeps the application running.

The [completion handler](upstream/cmd/winkube-worker/completion.go) stops new attempts when the workload finishes or the Pod exceeds its active deadline. It drains pending starts before stopping live members. Application containers stop before sidecars. All members share the same termination grace period. The worker confirms exits before reporting a terminal phase. It keeps the containers available for logs until deletion.

The worker updates the Pod's stream routes before it writes the status to the API. A client can request logs as soon as a watch reports that a container has finished. Log and exec requests include the container name. Port forwarding selects the shared Pod network.

The Docker adapter uses an unprivileged process from the bundled helper image for each Pod. This lets an ephemeral container join a running application without changing its IP. It holds the network and IPC namespaces until the sandbox stops. After all members exit and the Pod reaches a terminal phase, the worker withdraws its routes and calls CRI `StopPodSandbox`. Container removal and storage cleanup wait for Pod deletion. The adapter keeps its identity separate from application IDs.

The [storage controller](upstream/cmd/winkube-worker/storage.go) runs in the Windows worker when the provider supports persistent storage. Its own client certificate permits claim discovery and PV management. It cannot read Secrets. The node identity checks bindings at mount time. The controller creates prebound PVs for the explicit `winkube-local` class. Kubernetes completes the binding. The CSI source records the driver and claim UID. The worker uses the provider extension for storage operations. There is no external CSI server.

The Docker adapter checks the volume owner, driver and options. It mounts only storage prepared for the selected container. The provider uses separate names for writable scratch storage and each read-only projection. Pod deletion removes scratch data and projections. Storage reclamation requires a separate decision from the PV controller.

The [worker](upstream/cmd/winkube-worker/projection.go) resolves ConfigMaps, Secrets and Downward API fields into relative paths, bytes, modes and optional user IDs. The [refresh loop](upstream/cmd/winkube-worker/refresh.go) serializes updates per container attempt and joins pending work before removal. A provider can batch initial writes. Each volume publishes its own generation.

The [node identity manager](upstream/cmd/winkube-worker/identity.go) uses the assigned node's API client. It requests Pod-bound ServiceAccount tokens. It watches ClusterTrustBundles and limits PodCertificateRequest watches to that node. The upstream issuing manager generates the private key and sends a request to the API. The selected signer runs separately. The worker drops cached credentials when the Pod retires.

A token or private key marks the complete volume as sensitive. The Docker adapter creates a private tmpfs volume for each such mount. A temporary helper keeps the filesystem mounted until the container starts. The control plane has no dependency on the storage provider.

The Docker adapter mounts the new volumes in a disconnected helper. The helper invokes the pinned [Kubernetes atomic writer](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/volume/util/atomic_writer.go) inside the Linux engine. A directory lock serializes writes across worker restarts. The provider rebuilds ownership from container mounts and volume labels. It excludes deletion during helper attachment and termination message reads.

## Logging and events

The [log handler](upstream/cmd/winkube-worker/logs.go) authenticates requests through the same API proxy as exec. Providers supply timestamped stdout and stderr fragments. The worker formats the response and enforces byte limits. The [history store](upstream/cmd/winkube-worker/history.go) saves one previous attempt as CRI records under the private lab directory. Archive keys include Pod UID, container name and the prior runtime ID. The provider never receives a host archive path.

The worker can switch a previous-log request to a complete archive while the runtime removes an attempt. It verifies the previous ID against Pod status and the route table. Once the response contains log data, it cannot switch sources.

The worker copies completed output during restart backoff. It limits the provider read to ten seconds. An archive failure emits a warning and allows the next start. Pod removal and worker cleanup remove the files. An inventory sweep removes orphaned files after interrupted cleanup.

The worker sends lifecycle events through the Kubernetes event broadcaster. It also writes structured lifecycle records to its component log. The diagnostic command summarizes API objects through the bundled client. It selects known reason codes and numeric counts. It does not package raw logs. Optional API auditing records mutation metadata separately.

## Service networking

The worker selects a [network binding](upstream/internal/network/binding.go) separately from its CRI clients. It checks the pair before opening the network. The Rust supervisor records the network choice with the runtime for cleanup. Older sessions use the original network for their engine.

```text
Kubernetes API ── Windows worker
                   ├── CRI runtime ── Pod sandbox and address
                   ├── Network planner ── Service routes, DNS and policy
                   └── Pod dialer ── Network probes, HTTP hooks and port forwarding
```

One runtime owns each sandbox attachment. A CRI runtime can call CNI in its own environment. The worker consumes the reported address. The local Docker adapters share one engine connection. The bridge adapter implements the network plan and the Pod dialer. Only the Docker adapter and Linux helper use the [relay configuration](upstream/internal/relay/config.go).

Kubernetes allocates Service addresses. Its EndpointSlice controller uses the Pod IP and readiness reported by the worker. Before peer validation and DNS planning, the worker checks Service controller references against the current Service UID. During startup, the supervisor grants the node identity list access to Services and EndpointSlices. It does not pass administrator credentials to the provider.

The worker builds a [network plan](upstream/internal/network/plan.go) after successful API and runtime inventory reads. Each endpoint must match a live Pod UID and its address in the selected lab. For a selectorless Service, the planner can resolve a manual address to a unique local Pod in the same namespace. It never infers remote ownership. Each snapshot carries its revision and the local sandbox and container handles. The plan includes DNS records and TCP or UDP destinations. Its types have no dependency on Docker or the Kubernetes client library.

For a [node-local ClusterIP](docs/networking.md#keep-clusterip-traffic-on-the-client-node), the planner intersects allowed destinations with the verified node of each client. NodePort listeners keep their own policy grants. The worker checks shared node addresses against a running Pod, a controller-managed EndpointSlice and the Service target port. These addresses remain outside the Pod proxy inventory.

The [Docker provider](upstream/internal/docker/network.go) derives a bridge from the saved Service range. It sizes the Pod address pool for all local and approved peer slots. If an adjacent profile prevents expansion, the provider can assign local sandbox holders fixed addresses outside the automatic pool. The provider recovers these assignments from owned holder labels and checks them against the attached network. A larger bridge preserves the existing Service range, API certificate and helper addresses. The [network provider](upstream/internal/network/plan.go) reports the active Pod range to the worker. Peer addresses must belong to that range and match a fresh authenticated inventory. See [Pod address pools](docs/networking.md#pod-address-pools).

The Docker provider imports the packaged [network helper](upstream/cmd/winkube-netd) into its Linux engine. DNS and Service helpers run as non-root users with all capabilities dropped. Each reads only a route snapshot. It has no Docker socket or Kubernetes credentials. The DNS helper handles the lab domain and forwards other queries to the Docker resolver. A Service helper owns each virtual address. Docker can [stage new Service listeners](upstream/internal/network/plan.go) across reconciliation passes. Existing listeners and removals stay in every update. DNS and environment variables describe the full Service inventory. Only applied listeners can accept API server traffic. Connections use round robin, or source-IP hashing for ClientIP affinity. A separate frontend maps NodePorts to Windows loopback.

The [node listener planner](upstream/cmd/winkube-worker/node_ports.go) publishes NodePorts on all local node addresses and host ports on the assigned node. The Docker provider keeps a [namespace helper](upstream/internal/docker/node_network.go) alive across listener changes. Each update replaces the forwarding targets and closes removed sockets. A host-network Pod joins the logical node's namespace. Its IPC sandbox stays private to the Pod.

For a local Docker worker, the upstream API server reconciles the Kubernetes Service endpoints. Its advertised address is the in-cluster DNS helper's IP. That helper relays the secure port to the Windows API server without terminating TLS. The Windows API server remains bound to loopback.

Application ports stay unpublished. Port forwarding and probes enter the bridge through a Docker exec stream in the network helper. This prevents Docker's host publication rules from exposing Pod ports to other bridge networks. The bridge is intended for trusted local workloads. The worker enforces [NetworkPolicy](docs/network-policy.md) for supported traffic.

## Control-plane connections

When a worker is enabled, the [supervisor](src/supervisor.rs) reserves a loopback port before starting the API server. It supplies the upstream [egress selector](src/egress.yaml) with a path for cluster traffic. The worker binds that port when it starts. The API server and the [worker listener](upstream/cmd/winkube-worker/egress.go) authenticate each other with certificates from a separate lab issuer. The control plane can still start alone.

```text
kube-apiserver
    │  cluster selector, HTTP CONNECT over mutual TLS
    ▼
Windows worker
    ├── registered node listeners and local metrics
    └── verified Pod and Service routes
                │  ClusterDialer
                ▼
        Network provider
                ├── current Pod attachment
                └── Service listener
```

The [route table](upstream/cmd/winkube-worker/cluster_routes.go) changes after network publication. The worker withdraws it on inventory or network failure. When a known Service route expires, the worker can wait for the next successful publication within the existing connection setup deadline. The new route must have the same Service UID, address and port. A second lookup checks the destination after the dial completes. The provider carries the original connection, including the webhook TLS handshake. No provider needs a Kubernetes administrator credential.

The Docker implementation uses a private HTTP/2 session over the existing network helper's standard streams. It reuses the session across requests and replaces it when the helper changes. The API server publishes the aggregation client CA and allowed name in the standard extension authentication ConfigMap. Extension servers can authenticate forwarded identity separately from workload and node credentials.

## Network isolation

The worker reads NetworkPolicies and namespace labels with the coordinator identity. It compiles selectors and ports to a [runtime-neutral policy](upstream/internal/network/policy.go) for each selected Pod UID. The worker sends the plan before launching new containers. Failed discovery suspends new starts. Cleanup can continue.

The Docker adapter verifies the namespace owner and lab bridge. For an isolated Pod, it sets up the namespace before starting the first container. The one-shot [Linux helper](upstream/cmd/winkube-netd/filter_linux.go) has only NET_ADMIN in that namespace. It atomically replaces the lab's own IPv4 nftables table. Application containers do not inherit that capability.

Service relays start new connections. They select from authorized endpoints for the original source IP. The filter allows the corresponding relay hops. DNS and probe traffic use the trusted network helper. Policy changes converge asynchronously across namespaces and relays.

## Named clusters

Each named profile stores its own TOML configuration and credentials. Its API port selects the first of three consecutive loopback ports. The background supervisor loads the same profile from its explicit state path. A Windows Job Object limits aggregate commit memory and CPU rate when requested. External engines stay outside that job.

## Recovery boundaries

A worker session is absent only when its marker does not exist. Reset requires successful cleanup. The supervisor checks the current worker PID before advertising its metrics endpoint. A joined worker persists its endpoint and identity before runtime changes. The original host can retry cleanup without contacting the control plane.

Certificate replacement runs under the command and cluster locks. The launcher stages new local credentials and records a pending exchange before renaming directories. A subsequent invocation finishes the exchange before loading the profile. Service-account keys, the Service range and the original public CA used for provider ownership survive the change.

The worker verifies the current Pod and attempt before serving streams. A lost sandbox invalidates the cached reference. The local provisioner commits a claim-scoped reservation with a finalizer before requesting storage and clears the pending annotation only after provider confirmation.

## Installation boundary

The setup executable carries the offline ZIP as a trailer. The Rust bootstrapper extracts it to a unique file. Windows PowerShell checks the embedded digest and stages the contents. The installer verifies the installed files against a content digest. It uses a recoverable directory exchange and keeps one verified prior version for rollback. Only the default installation changes the current user's PATH. The state directory stays outside this tree.

On first start from an installed folder, winKube can create a default client configuration. It references keys in the private state directory. It does not overwrite an existing config or change a user-selected KUBECONFIG.

## External Linux workers

An external profile uses the native Windows control plane. A Linux kubelet owns Pod reconciliation and its local CRI connection. Linux kube-proxy and the CNI provider handle Service traffic and Pod connectivity. The Windows worker and its provider adapters remain stopped.

```text
Pod or kubelet → private gateway IP → SSH reverse forward → Windows API on loopback
Windows API → SSH local forward → mTLS CONNECT relay → kubelets, Pods and Services
Linux kubelet → local CRI v1 socket → runtime and CNI
```

The supervisor starts OpenSSH in the Windows job and waits for the remote gateway to bind both listeners. SSH allocates the guest loopback port. The API server advertises the private gateway address from its serving certificate. The gateway forwards the API TLS stream unchanged. It restricts outgoing CONNECT requests to the configured Pod and Service networks and enrolled node addresses. An SSH exit uses the existing supervisor recovery policy.

Each [Linux enrollment](docs/linux/README.md) has separate API client and serving issuers. The profile holds public node certificates. The API server uses a separate client credential for authenticated kubelet requests. A stopped cluster rebuilds trust from its active enrollments on startup. Revocation cannot stop processes or erase data on a disconnected machine.
