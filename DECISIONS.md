# Engineering decisions

The [source guide](docs/source.md) maps these decisions to code and tests.

| Topic | Decisions |
|---|---|
| [Rust and Go](#languages) | 001, 002, 011, 024 |
| Windows processes, profiles and installation | 001–007, 010, 014 |
| Runtime providers and Pod execution | 008, 012–013, 015, 018, 035, 045 |
| Networking and local storage | 016–019, 042 |
| Permissions and isolation | 004, 019–020, 044 |
| [Logs, events and diagnostics](#observability) | 021–023 |
| [Resource accounting and scheduling](#scheduling) | 025–026 |
| [Local and distributed nodes](#nodes) | 027–029, 030, 038 |
| [Metrics and autoscaling](#metrics) | 031–032, 043 |
| [Network isolation](#policy) | 033–034 |
| Distribution and release review | 005, 036–037, 039–040 |
| [Upstream components](#upstream) | 002, 041 |

Decisions 009 and 011 describe the first workload demos. Decisions 013, 015 and 018 replace their execution limits.

## 001 · Run the control plane as Windows processes

Accepted 2026-12-27.

The project requires a Windows-native control plane. Build the upstream Go programs for Windows x64. Keep the orchestration code in Rust. Each component retains its upstream command line and log file. Recovery behavior is defined in decision 006.

Kubernetes lists Linux targets for its [server builds](https://github.com/kubernetes/kubernetes/blob/v1.37.4/hack/lib/golang.sh). Every upstream update requires a Windows integration test.

## 002 · Pin dependencies and test behavior

Accepted 2026-12-27.

Commit Cargo.lock and the Go module checksums. Use matching Kubernetes staging modules because the upstream repository uses local replacements. Build kubectl from the same revision. Keep the upstream packages outside the Rust application.

Determinism means fixed dependency versions and a repeatable acceptance test. Cryptographic key material must stay random. Kubernetes generates object identifiers and timestamps. We do not claim bit-identical binaries.

On 2026-12-27 the initial Windows x64 build and the scripted build produced matching SHA-256 values for the five upstream executables on one machine. Both builds used the local Go cache. This check does not establish cross-machine reproducibility.

## 003 · Separate control-plane startup from workload execution

Accepted 2026-12-27.

The upstream scheduler and controllers start without a runtime. Only an active worker registers a Node during normal startup. Tests can use synthetic Nodes to verify scheduler behavior.

## 004 · Keep state local to one user

Accepted 2026-12-27.

Use a separate kubeconfig. Bind the API and etcd to loopback. Require TLS with distinct trust roots. Keep the cluster directory on local storage. The default cluster uses a fixed port range. See decision 010 for concurrent clusters.

## 005 · Release the same tested binaries in both formats

Use GitHub Releases for distribution. See decision 036 for public candidates. Provide a portable Windows x64 ZIP and a NuGet tools package. Validate the files in each archive against the build output. Only release artifacts from successful main builds. See decision 037 for website hosting.

## 006 · Keep the supervisor in the user's session

A background process owns the Windows job and the state lock. This needs no system service. The launcher uses the kernel lock to detect a live cluster. Only the supervisor sends shutdown signals to its own child groups. The status file is diagnostic. A reset archives the old database so that an operator can recover it.

## 007 · Install for the current user

The native offline installer reuses the verified ZIP and the Windows PowerShell shipped with Windows 11. It keeps the versioned program files separate from persistent lab state. Rollback changes binaries only. No installation step contacts a registry or requires elevation.

## 008 · Keep worker providers optional

The control plane runs without a container engine. The optional worker connects to Docker or a local CRI v1 service. The runtime determines which workload features are available.

## 009 · Restrict the initial worker to Hello World

The first workload test used a one-use worker to verify scheduler binding and Docker container execution. Decision 015 replaced that path with the regular worker.

## 010 · Keep cluster selection local to winKube

Give each named cluster separate state and a port range. Record the active selection in the user's profile. Do not switch an external kubectl context. Apply optional CPU and memory limits to the existing Windows job.

## 011 · Add an optional native worker for Nginx

Use the existing Kubernetes Go module graph for client-go and CRI streaming. Build a Windows executable under the Rust supervisor. Reuse the Kubernetes implementation of port forwarding so a standard kubectl client can connect. Keep Docker access out of the control plane and the scheduler.

The original worker supported a single Nginx container with a pinned image digest. Decision 013 removed that restriction.

## 012 · Keep workload execution behind a runtime contract

The worker needs instance discovery, start, removal, log access and a connection to the workload port. Keep those operations behind the Go Runtime interface. A new provider must support the same Pod UID ownership and cleanup rules. The in-memory tests check recovery and readiness independently of Docker.

## 013 · Use a CRI v1 subset and explicit provider features

This supersedes the Nginx restriction in 011 and the bespoke runtime calls in 012. The worker uses generated Kubernetes runtime and image clients. Run the bundled Docker adapter over an in-memory gRPC transport. Do not expose a Windows runtime listener. Real protocol calls let us test image policies and lifecycle requests with a second provider. The adapter is not a full CRI implementation.

Keep kubelet responsibilities in the worker. The worker negotiates CRI v1 and checks provider capabilities. Docker owns engine access, port bindings and volume storage. Stream data, log reads and volume preparation need extensions. See [the integration guide](docs/runtime.md).

## 014 · Probe readiness directly

Use the existing cluster keys to query the loopback API over verified TLS. The controller and the bootstrap client may race to create the default service account. Both paths require a subsequent successful read. This removes process launch overhead and a long initial wait. Do not skip API or worker readiness to improve the timing.

## 015 · Use the normal worker for the smoke test

Replace the separate Hello World execution path from 009 with a manifest. The old experimental Podman shortcut cannot provide the full worker contract. Require an explicitly enabled worker. Do not start pending user workloads as a side effect of the smoke test.

## 016 · Plan networking in the worker

Use Kubernetes EndpointSlices for Service membership. Check endpoint identities against the provider inventory before routing traffic. Give providers a complete desired network plan.

## 017 · Use explicit IPv4 addresses on a private bridge

Assign real Pod addresses and make the Kubernetes ClusterIP reachable inside the lab. Use separate address blocks for new profiles. Keep the existing Service range for upgrades. This preserves Service addresses but limits concurrent legacy labs.

A published Docker application port allowed traffic across two test bridges. Keep workload ports and ClusterIPs unpublished. Use a separate frontend for NodePort traffic and a provider stream for forwarding and probes. This adds helper processes and keeps administration off the application network.

## 018 · Share one runtime sandbox per Pod

Use one CRI sandbox for all init and application containers. Track retries and probe state by container name within each Pod UID. Keep the Docker namespace holder inside the adapter.

## 019 · Bind local storage to the claim UID

Require an explicit `winkube-local` class. A new claim with the same name must receive fresh storage. Give the provisioner a separate API identity and limit the node to reads for its assigned workloads. Check the PV source and both sides of the binding before mounting. Keep provider handles private.

For the Delete policy, request deletion with UID and resource version preconditions. Hold a finalizer until reclamation succeeds. An interrupted deletion can resume on the next start. The Retain policy leaves the backing data for the user. Never infer permission to reclaim storage from an empty Pod inventory or cluster shutdown.

## 020 · Apply security checks before starting a Pod

Enable NodeRestriction on the API server. Verify existing role rules and bindings before reuse. Check all init and application containers before starting any of them. Disable new privileges and drop NET_RAW for Docker workloads. Use fresh read-only file projections on retries so removed keys cannot persist in the new snapshot.

<a id="observability"></a>

## 021 · Keep previous container output in the worker

Provider cleanup removes the stopped container. Save one bounded CRI log before retrying it. Scope history to the Pod UID and member identity. Keep live output in the provider so idle containers need no extra log stream. Apply the byte limit after formatting for both sources. A failed read must leave the Pod free to restart.

## 022 · Use generated names for Kubernetes events

On Windows, successive worker events for one Pod can have identical timestamps. Timestamp-derived object names caused the API to reject a second event. Ask the API for a unique name on create. Let the upstream broadcaster track that name for aggregation and retries.

## 023 · Restrict diagnostic output

Build reports from an allowlist of known status fields. Treat event messages and container output as private application data. Keep API audit logging optional and exclude request and response bodies. Skip streaming requests that can include commands in the URL.

<a id="languages"></a>

## 024 · Use Rust for the Windows host and Go for Kubernetes integration

**Decision.** Keep the launcher, process supervisor and installer in Rust. Keep Pod reconciliation in the Go worker. Run the upstream Kubernetes components and etcd as separate native Windows executables.

**Reason.** Rust owns the lifetime of Windows handles and the state lock. The Go worker imports the same Kubernetes modules that the build uses for kubectl. This gives the worker the upstream API types, CRI clients and streaming handlers. The event broadcaster also handles retries and aggregation.

**Alternative considered.** A Rust worker would require separate bindings and compatibility checks for exec, port forwarding and events. The upstream components already require a Go toolchain.

**Maintenance cost.** Contributors need both toolchains. Keep each process independent. Use CLI arguments, the Kubernetes API and the [runtime contract](docs/runtime.md) at component boundaries. Keep engine calls in the provider.

<a id="scheduling"></a>

## 025 · Report provider capacity and keep scheduling limits separate

**Decision.** Ask the selected runtime for total CPU, memory and Pod slots. Publish these as Node capacity. Apply optional profile ceilings to compute allocatable resources. Never advertise more than the provider reports.

**Reason.** Windows process limits govern the supervisor job. A workload engine can use a different resource pool. Docker Desktop exposes its Linux engine totals. The scheduler already accounts for assigned requests, so subtracting them from allocatable would count them twice.

**Limits.** Decision 049 replaces the original 110-Pod cluster ceiling. Other clusters and applications can share the same engine. The report describes placement capacity. It cannot guarantee unused physical memory or CPU time.

## 026 · Retain the upstream scheduler and check assigned Pods before startup

**Decision.** Use the upstream resource helpers for both the command-line report and the worker's admission check. Account for ordinary init container peaks and concurrent application containers. Exclude terminal Pods. Resolve simultaneous new assignments in creation order, then by UID.

**Reason.** A direct node assignment can bypass scheduler placement. Reject an oversized assignment before the provider prepares an image, sandbox or mount. Preserve admitted workloads during a capacity decrease. Leave placement decisions, priority preemption and taint eviction to Kubernetes.

**Verification.** The [scheduling suite](scripts/test-scheduling.ps1) compares the report with the provider and tests both successful and blocked placements. It drains a Deployment and verifies that the replacement starts after the node is uncordoned.

<a id="nodes"></a>

## 027 · Support several local Nodes in one lab

Run one native worker process with separate node clients, independent Pod state and node-specific streaming endpoints. Keep the original node name and keys for existing profiles. Divide one provider capacity sample among the configured nodes. Assign any remainder in node order. This prevents the scheduler from counting the host once for each node.

Use the Kubernetes eviction API through kubectl for drain. Respect disruption budgets. Do not force deletion of standalone Pods. Persist a maintenance marker only after a successful drain. A stopped node reports zero allocatable resources. Keep other nodes available.

## 028 · Coordinate shared resources once per lab

Complete all node-scoped assignment reads before removing any orphaned sandbox. Verify the runtime's node label against the assigned Pod. Build one Service and DNS plan for the lab. Reserve ReadWriteOnce claims by namespace and name. Validate the bound claim UID separately at mount time. Allow a replacement on another local node to use the original volume only after release.

## 029 · Distinguish logical nodes from separate hosts

Local nodes share one worker process and one runtime. A process failure can stop every local node. An enrolled worker has its own process, identity and heartbeat. The [enrollment test](scripts/test-join.ps1) used one Docker engine on one PC. It did not establish independent host recovery.

## 030 · Validate node counts against runtime resources

Node count depends on available CPU, memory, Pod slots and loopback addresses. The provider supplies runtime limits. Synthetic Node records exercise the API without running workers. See the [exploratory measurement](docs/preview-review.md#earlier-exploratory-measurement).

<a id="metrics"></a>

## 031 · Measure each container through CRI

Use the runtime's cumulative CPU counter and working set. Keep the conversion from Docker Engine data in the adapter. The collector uses the same CRI call for all providers. Require two valid readings from the same container instance. Never turn a failed measurement into an idle reading. Report only workload totals on each logical node to avoid counting host usage several times.

## 032 · Use API aggregation and the upstream HPA

Configure aggregation in the control plane for every runtime. An extension server needs to authenticate forwarded requests even when winKube runs without a local worker. Keep the proxy issuer separate from the CA that authenticates users and nodes. Preserve the existing certificate paths across upgrades.

Serve the resource metrics API on an authenticated loopback listener. Register both v1 and v1beta1 because the bundled clients use different versions. Verify the serving certificate with a separate issuer. Keep worker and administrator credentials out of the aggregation transport.

Scaling decisions remain with the controller manager. Test the behavior by applying a bounded load and observing the Ready replica count change in both directions. Keep the lab's short stabilization window in the sample manifest.

<a id="policy"></a>

## 033 · Enforce policy inside the Pod network namespace

Direct Pod traffic stays on the bridge and can bypass a Service relay. Use the Linux kernel to filter it. Restrict network administration to a short-lived helper in a verified lab namespace. Keep host networking, runtime sockets and application credentials out of that helper. Replace only the winKube table. The worker selects policies. The provider enforces them.

An isolated container must wait for the filter to succeed before startup. On failure to update an existing filter, request a stop for the affected sandbox and report the failure. Retry through reconciliation. This behavior favors containment over availability.

## 034 · Authorize the original Service connection

The relay's outgoing connection has a different source address. Resolve access for the original client and final backend port. Permit a backend only when both directions allow the connection. Keep authenticated administration and health probes available. For a loopback NodePort, exclude ingress-isolated destinations when the frontend has no original Pod identity.

## 035 · Connect to user-managed CRI v1 services

Keep the generated runtime and image clients from decision 013. Allow an explicit local Windows named pipe for each service. Restrict the connection to a trusted pipe owner. Preserve the original selection in the worker session so that cleanup can reach it after a profile change. The operator manages the service lifetime.

Use one node with an explicit scheduling budget. CRI does not define a portable host capacity query. Check readiness on heartbeat and probe the statistics method before advertising metrics. Read assigned CRI log files under the profile. Use synchronous exec for short commands.

The [runtime contract](docs/runtime.md) separates optional extensions from CRI. Service routing, volume support and policy enforcement depend on provider capabilities. A Pod selected by an unsupported NetworkPolicy must stop.

## 036 · Publish the verified Windows preview

The first public preview was v0.9.2. The release tag and checksums identify the published build. The [candidate report](docs/candidate.md) records the test scope and limitations. Package registry publication is separate from a GitHub release.

## 037 · Publish the tested site on GitHub Pages

Serve the [website](https://joelshajan.github.io/winKube/) from the same repository as the release instructions. The Website workflow stages public files and checks that the PowerShell examples match the README. Only the deployment job on `main` has permission to publish. A pull request can test a change without updating the live site.

Keep the Windows build separate. A website change can deploy without rebuilding Kubernetes or publishing a package.

## 038 · Join a worker from the standard Windows installation

Use `winkube worker` on the joining PC. Keep control-plane startup separate. Each joining PC runs its own worker process with independent credentials and a local runtime. Use the upstream Kubernetes Lease controller and Node owner reference. The Node authorizer limits Kubernetes API access. The provider must independently check which objects it owns in the local runtime. Preserve the existing local worker group for single-PC scheduling labs.

Use offline approval and compare fingerprints over a separate trusted channel. Keep the worker key on its originating machine. Require a new issuer for every enrollment. Scope cleanup to the certificate. Start no remote API gateway until the operator approves a specific peer and listener.

Pin new local volumes to the provisioning computer's logical nodes. A joined worker must refuse a local persistent claim. Separate-host operation remains unverified.

## 039 · Confirm ownership before recovery

Store cleanup intent before a joined worker changes the runtime. Preserve the original endpoint and certificate identity across a failed stop. Require local cleanup to complete before changing providers. A new enrollment cannot clean up the old identity. For a local disk, persist the PV and its finalizer before provisioning. After an uncertain API response, use the next complete inventory to decide whether to retry.

Replace a stopped lab's local certificates under exclusive ownership. Keep the original public CA as a stable runtime identifier. Reject restored credentials with untrusted permissions. Keep the service-account signing key independent of TLS renewal.

## 040 · Require complete evidence before reporting success

Confirm container exit, Pod readiness gates and source timestamps before reporting completion, readiness or resource usage. Bind each stream to the current Pod and container attempt. Invalidate cached policy when the namespace changes. Expire Service routes if reconciliation cannot refresh them.

Check the content of an installation before accepting a same-version repair or rollback. Verify the checksum manifest and both hosted workflows against the intended release commit. Record compiler identities and resolved dependencies in the packaged notices.

<a id="upstream"></a>

## 041 · Use upstream components unchanged

Use verified releases or compile pinned upstream source without changes. Use supported configuration and public interfaces. Keep adapters in winKube. This rule applies to experiments and every shipped build. Do not patch upstream source or executables, carry a fork or apply a build overlay.

If a replacement requires an upstream change, keep the winKube implementation.

## 042 · Keep DNS records in the worker's network plan

The Docker provider uses the worker’s DNS records. The [CoreDNS test](docs/coredns.md) returned an address from a manual EndpointSlice without a matching runtime Pod. The worker requires a matching Pod UID and address.

<a id="metrics-choice"></a>

## 043 · Keep the worker's resource metrics API

The worker serves v1 and v1beta1 and reports zero usage for idle nodes. In the [Windows Metrics Server experiment](docs/metrics-server.md), Metrics Server v0.9.2 supported `kubectl top` and autoscaling with a kubelet-compatible scrape endpoint. It served only v1beta1 and omitted nodes with zero cumulative CPU or memory usage.

## 044 · Verify security profiles and sandbox identity before use

The worker accepts an explicit `RuntimeDefault` seccomp profile only through a provider that supports it. Docker must report the built-in profile. The external client sends the CRI profile to the selected runtime. Unsupported profiles block the Pod before an init container can run.

For Pod IP environment variables, the source is the current sandbox. A previous status value can refer to a replaced sandbox. The worker verifies the returned identity and address before it creates the container.

## 045 · Run container hooks through the selected provider

The worker uses the upstream lifecycle handler and HTTP request builder without modifying Kubernetes. The provider controls the execution target and network path. An exec action cannot invoke a host shell. HTTPS failures cannot trigger a plaintext retry. Hook events report the failure without the command or handler output.

The Docker adapter owns termination files and isolates them by container attempt. A manifest specifies the destination inside the container. It cannot select a Windows file. Providers without file support can supply log fallback through the existing log interface.

## 046 · Keep probe execution separate from status updates

A slow probe must not delay work on other local nodes. Run probes with bounded concurrency and keep one outstanding check per attempt and probe type. A graceful deletion waits for a stop already in progress on that attempt, up to the deletion deadline.

Retry a status conflict only while the Pod identity, generation, node and container attempts still match. Read the latest conditions before retrying. A conflict on one Pod must not prevent a metrics refresh from a validated inventory.

## 047 · Track runtime resources by attempt

A Docker exec command can outlive its request. The Docker provider retains the exec ID after an uncertain exit. Before it repeats the same synchronous command on that container, it checks whether the previous exec has finished. Other providers retain their CRI execution semantics.

An attempt owns its read-only file snapshots. Providers can implement `PreparedVolumeReleaser` to discard private snapshots after a failed start. Once the provider creates the container, it owns those snapshots until removal. Pod scratch storage and persistent claims follow their own lifetimes.

## 048 · Make probe concurrency configurable

Keep the existing default of 16 active probe calls per worker process for compatibility with existing clusters. The owner approved this default as a starting point. No benchmark establishes it as optimal. The [upstream kubelet](https://github.com/kubernetes/kubernetes/blob/master/pkg/kubelet/prober/prober_manager.go) runs a worker for each configured probe. winKube shares a provider across local nodes, so concurrent checks compete for the same runtime.

Use a positive `probe_concurrency` value to tune this limit. A lower value can delay health results. A higher value can increase load on the runtime. CPU thread count alone does not measure runtime or network capacity. The Pod's `periodSeconds` still controls the interval.

For future discretionary numeric settings, obtain owner approval before implementation. Record the source, alternatives, trade-offs and evidence for the selected value. Identify inherited upstream defaults and required platform constraints separately.

## 049 · Use upstream defaults when the resource model matches

Use the pinned Kubernetes release as the starting point for defaults. Document the source and any difference in scope. A local deviation requires an operational reason and owner approval.

The [kubelet defaults](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubelet/apis/config/v1beta1/defaults.go) set 110 Pods per node, 50 API requests per second per client, a burst of 100 and five log files of 10 MiB each. The worker uses the standard [restart backoff](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#container-restarts) of 10 seconds, doubling to five minutes. This reduces repeated starts of failed workloads. Existing profiles retain their saved log size.

Local nodes share the real CPU and memory of one engine. The Docker provider sizes its Pod pool for the sum of local and approved remote slots. A per-core limit is optional. winKube rounds fractional CPU budgets down to whole Pod slots. External runtimes continue to supply their own capacity and logging policy.

Kubernetes [PID limits](https://kubernetes.io/docs/concepts/policy/pid-limiting/) apply to a Pod. Docker applies a limit to an individual container. Leave the Docker field unset by default so the operator's engine policy applies. The owner can set an explicit workload cap. The separate limits on winKube's own helpers remain in force.

## 050 · Keep network ownership tied to object identity

A Service name can refer to a new object between two API reads. Check the controller reference on each Service-owned EndpointSlice against the current Service UID before using the slice for peer routing or DNS. Keep support for manually managed slices.

After the last member exits, withdraw the terminal Pod from the network plan. Use the [CRI sandbox lifecycle](https://github.com/kubernetes/kubernetes/blob/v1.37.4/staging/src/k8s.io/cri-api/pkg/apis/runtime/v1/api.proto) to release networking separately from removing containers. This permits address reuse while the Pod still has logs.

Preserve the Service range in each saved profile. The supervisor passes the nearest reserved Service address to the Docker worker. The provider calculates how far the bridge can grow without covering that address. Include approved peer slots in the startup check. Keep the Kubernetes default of 110 Pods per node. When expansion would overlap a saved profile, use [Docker fixed addresses](https://docs.docker.com/reference/cli/docker/network/connect/#network-implications-of-stopping-pausing-or-restarting-containers) for the local shortfall. Reserve only the gateway, DNS and NodePort addresses beside the Service range. Keep remote addresses within the automatic pool so the coordinator can verify their origin. Each extra address requires a namespace holder. This avoids a larger bridge without reducing scheduling capacity. If the reservation does not fit, report the available per-node capacity before startup. Changing the scheduling budget automatically can cause a previously admitted Pod to fail after a restart.

## 051 · Preserve Kubernetes behavior across providers

A runtime change must preserve the meaning of a Kubernetes resource. A provider can implement the behavior directly or supply an equivalent path. Verify the observable result with upstream tests. Report unsupported behavior explicitly when neither path is available.

Bind Service routing and Pod connections separately from CRI. The worker plans Services, DNS and policy from the same verified inventory. A manual EndpointSlice for a selectorless Service can omit a Pod reference. Resolve the supplied address only when it belongs to a unique live local Pod in the same namespace. Check explicit references and remote membership separately.

The runtime owns sandbox attachment and release. Kubernetes [assigns CNI management to the container runtime](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/network-plugins/). A second attachment can duplicate address allocation and leave resources behind on failure. Use the runtime's CRI status and sandbox lifecycle. Keep Docker relay configuration inside the bridge adapter and its helper.

Save the network identity for local cleanup. Existing sessions retain their original defaults. Reject an incompatible selection before replacing an active worker.

## 052 · Publish mounted files by volume and container attempt

Resolve Kubernetes sources in the worker. Pass a complete set of relative file paths, contents and permissions to the provider. Use the pinned [AtomicWriter](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/volume/util/atomic_writer.go) inside the Linux helper. One helper can stage multiple independent volumes before the container starts. A running attempt receives updates to its own read-only directories. An open file or subpath keeps its original binding.

Use the [upstream one-minute sync frequency](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubelet/apis/config/v1beta1/defaults.go) as the normal refresh interval and the I/O budget for a pass. A Pod update can trigger an earlier check. Skip unchanged snapshots. Cancel and join an outstanding refresh before retiring the attempt. The helper accepts data on stdin without a network connection. Only explicit file ownership changes require the CHOWN capability.

Follow Kubernetes [emptyDir sizing and directory permissions](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/volume/emptydir/empty_dir.go) and the [read-only group permission mask](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/volume/volume_linux.go). A disconnected holder keeps the memory volume mounted across member restarts. Require [Docker Engine API v1.48](https://docs.docker.com/reference/api/engine/version-history/) for read-only image mounts. Keep other operations on the existing API.

## 053 · Serialize volume attachment with reclamation

Docker can create a named volume when a mount source disappears. Keep ownership verification and attachment within a shared volume lock. Reclamation requires exclusive access. Pass ownership labels to the staging mount. Never treat a name prefix alone as authorization to delete a volume. Persistent claims retain a separate reclamation path.

## 054 · Bind workload credentials to the assigned Pod

Use the upstream [token manager](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubelet/token/token_manager.go) with the node client. Send the ServiceAccount UID as a precondition. Bind the request to the Pod UID. Let the API select the default audience. Disable the [migration extension](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubeapiserver/options/authentication.go) so that the automatic mount uses short-lived tokens. Publish the signing key URL through the in-cluster issuer Service. The host API listener stays on loopback.

Use the pinned [kubelet managers](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubelet/kubelet.go) for trust bundles and Pod certificates. Match the kubelet trust cache size of twice the node's Pod capacity. Scope certificate requests to the assigned node. Leave approval and signing to the configured signer. Keep private keys out of the control plane.

Require memory-backed storage for the full volume if it contains a token or a private key. A temporary helper keeps the Docker mount alive until startup. The disconnected writer needs CHOWN for explicit file ownership. It also needs DAC_OVERRIDE during refresh to compare existing owner-only files. These permissions apply only to the writer. A provider without this storage capability must report the unsupported mount.

## 055 · Route API server cluster traffic through the network provider

Use the [upstream cluster egress selector](https://github.com/kubernetes/kubernetes/blob/v1.37.4/cmd/kube-apiserver/app/server.go) with the [HTTP CONNECT transport](https://github.com/kubernetes/kubernetes/blob/v1.37.4/staging/src/k8s.io/apiserver/pkg/server/egressselector/egress_selector.go). Configure it only when a worker is enabled. Use a separate client and server issuer on an OS-assigned loopback port. Retain the worker's header and idle deadlines. The same selector carries node and metrics connections. Allow only the registered listener addresses on that path. Configure the existing aggregation client as the sole trusted request-header identity for [extension API servers](https://kubernetes.io/docs/tasks/extend-kubernetes/configure-aggregation-layer/).

The worker resolves Pod IPs and TCP Service ports against the last successfully applied network plan. Apply the existing worker inventory freshness rule to new connections. Refuse expired or ambiguous routes. Check the Pod UID, sandbox and instance again when the connection completes. Keep direct connections to ingress-isolated Pods out of this path. Service relays apply their external endpoint selection.

Docker uses a private HTTP/2 session on the network helper's standard streams. A process for every connection competes with probes for the helper's process budget. Share one transport across requests and keep the existing bridge connection deadlines. Close its streams on helper replacement. Provider implementations may use another transport behind the same [network interface](upstream/internal/network/binding.go).

## 056 · Publish Pod startup and hostnames consistently

Follow [kubelet phase selection](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubelet/kubelet_pods.go). A Pod with an application container waiting for its first start stays Pending. A previous termination distinguishes a restart from an initial start.

Carry the [Pod subdomain](https://kubernetes.io/docs/concepts/services-networking/dns-pod-service/#pod-s-hostname-and-subdomain-fields) as sandbox metadata. The provider owns the hosts file. Docker sets the domain on the container that owns the network namespace. A plain CRI connection cannot express this extra field. Require the provider capability before starting the Pod.

## 057 · Reconcile metrics registration on startup conflicts

The APIService controller can update status while the supervisor changes the worker port. On HTTP 409, use the next readiness pass to fetch the current object and verify ownership again. Keep the existing startup deadline. Preserve the resource version on updates and both deletion preconditions. Skip an update when the registration already has the requested specification.

## 058 · Keep Pod lifecycle in the worker

Use the Kubernetes [sidecar rules](https://kubernetes.io/docs/concepts/workloads/pods/sidecar-containers/) for init containers with `restartPolicy: Always`. A successful startup allows the next step to run. A later restart affects readiness and leaves completed steps intact. Stop sidecars in reverse order after the application stops. Use the Pod start time for [active deadline checks](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubelet/active_deadline.go) across updates and worker recovery.

Reserve a shared sandbox at Pod creation. An [ephemeral container](https://kubernetes.io/docs/concepts/workloads/pods/ephemeral-containers/) can join a running Pod without a change to its IP or application instance. Docker uses a namespace holder even for a single application container. This costs an additional helper where the application previously owned the namespace. The external CRI service manages its own sandbox. Validate each debugger independently and apply the same security checks as for application containers.

## 059 · Wait for a verified Service route during network updates

A large Service update can take longer than the worker inventory freshness window. Keep the expiry rule from [decision 055](#055--route-api-server-cluster-traffic-through-the-network-provider). An expired entry cannot authorize a dial. A pending Service connection may wait for a new publication within the existing worker header timeout. Compare the Service UID as well as the address and port. Wake waiters on withdrawal. Keep immediate rejection for unknown destinations and expired direct Pod routes.

Docker updates independent relay addresses concurrently. Use the [Go scheduler budget](https://pkg.go.dev/runtime#GOMAXPROCS) to bound parallel engine requests. More parallel requests can reduce publication delays but increase engine load. Stage new relay addresses in groups that fit the same budget. This lets the worker refresh existing routes between groups. All existing addresses and deletions are reconciled on each pass. A large burst can delay new listeners until later passes. Finish removals before creating relays. Wait for each operation to finish before publishing a plan or withdrawing it on failure.

## 060 · Confirm container resource changes through CRI

Use the Kubernetes [resize subresource](https://kubernetes.io/docs/tasks/configure-pod-container/resize-container-resources/) for per-container CPU and memory. Keep allocation decisions on the worker. An increase must fit before the worker sends it to the runtime. Use the same [Linux CPU conversions](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubelet/cm/helpers_linux.go) for creation and update. Equivalent kernel settings can correspond to different Kubernetes quantities. Preserve the requested quantities in status after confirmation.

Use [CRI v1](https://github.com/kubernetes/kubernetes/blob/v1.37.4/staging/src/k8s.io/cri-api/pkg/apis/runtime/v1/api.proto) to check the runtime attempt before and after the change. Cancel and drain pending operations before cleanup. A failed readback must leave the last confirmed settings visible. Docker uses the [engine update operation](https://docs.docker.com/reference/cli/docker/container/update/) and preserves the existing swap allowance. Check current use before a memory decrease.

## 061 · Treat advertised extended resources as scheduling counters

Use the upstream [resource name rules](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/apis/core/v1/helper/helpers.go) and effective Pod request calculation. Preserve whole-unit counters on each Node during the capacity heartbeat. Check direct bindings against the same pool as scheduled Pods. Do not translate resource names into host device paths or runtime permissions.

## 062 · Give each local node an address on the lab network

Pods need to reach a [NodePort](https://kubernetes.io/docs/concepts/services-networking/service/#type-nodeport) on the address reported by Kubernetes. A loopback address inside a Pod refers to that Pod. Use the network provider's address for Node InternalIP and the Pod host IP fields. Keep the worker's Windows listener on loopback. Use the node hostname and a separate serving certificate for the API server's streaming connection.

Docker reserves one address per local node in the existing lab pool. A non-root helper holds that namespace through Pod and listener changes. Use the existing relay permissions and resource settings. A host-network container joins the assigned logical node. Keep IPC private to the Pod. Withhold shared node addresses from Pod-specific proxy and policy grants.

Use upstream scheduler port conflict rules for direct bindings. Register NodePorts on every local node and host ports on the assigned node. Windows publications use the existing node loopback addresses. A specific internal host IP stays inside the lab. Each relay matches the bind address and protocol as well as the port when its configuration changes.

## 063 · Publish a reachable API endpoint and preserve Pod resolver settings

In a Docker lab, use the upstream API server's endpoint reconciler. Advertise the DNS helper address already reserved by the bridge layout. That helper forwards the secure port to the loopback API server. Clients still authenticate the API server directly over TLS.

Send resolver settings through CRI. Docker's embedded DNS can replace requested nameservers in `resolv.conf`. Use the existing read-only file projection mechanism when the Pod needs an explicit resolver file or [host aliases](https://kubernetes.io/docs/tasks/network/customize-hosts-file-for-pods/). These files stay within the Pod's storage lifecycle.

## 064 · Require a dedicated boundary for privileged containers

Keep privileged mode disabled in the upstream API server. Docker Desktop shares its Linux engine across local nodes. A CRI connection alone cannot establish that a runtime has a dedicated isolation boundary. Neither current provider can grant [privileged mode](https://kubernetes.io/docs/concepts/security/linux-kernel-security-constraints/#privileged-containers) safely. Reject the request before execution. Never silently remove it. UID 0 remains subject to container security controls.

## 065 · Scope hostPath to a logical node

Use a real Linux filesystem per local node. A named volume keeps node data across Pod replacements and isolates it from Windows paths and the engine filesystem. The data belongs to the active node session. Use a persistent claim for data that must survive cluster shutdown.

Follow the [upstream hostPath type checks and creation modes](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/volume/hostpath/host_path.go) for regular files and directories. Use [os.Root](https://pkg.go.dev/os#Root) in the disconnected writer and mount only verified volume subpaths. Reject symbolic links, special files and ambiguous paths. Preserve explicit hosts mounts and generate ordinary Pod entries from the [kubelet hosts file format](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubelet/kubelet_pods.go).

## 066 · Validate sysctls against the workload kernel

Upstream kernel discovery runs on Linux. The Windows worker uses the [kubelet allowlist](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubelet/sysctl/safe_sysctls.go) and the upstream kernel version constants. Omit version-gated names when the provider cannot report its Linux kernel. Normalize names before duplicate checks. Require an isolated namespace for the affected setting. Never change the Windows host or the engine's global settings.

## 067 · Require explicit SELinux enforcement

Use the pinned Kubernetes [Baseline SELinux check](https://github.com/kubernetes/kubernetes/blob/v1.37.4/staging/src/k8s.io/pod-security-admission/policy/check_seLinuxOptions.go) and [container override rules](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/securitycontext/util.go). Keep process labeling independent of private volume relabeling. A runtime can support one without access to a shared mount store.

[CRI v1](https://github.com/kubernetes/kubernetes/blob/v1.37.4/staging/src/k8s.io/cri-api/pkg/apis/runtime/v1/api.proto) carries labels and permits optional runtime conditions. It has no standard enforcement condition. Require the [winKube condition](docs/runtime.md#selinux-enforcement) from a trusted external runtime. Reject missing, duplicate or false reports. Only the runtime can enforce policy at execution time. Never infer enforcement from a runtime name or from the presence of a Linux kernel.

## 068 · Keep Service selection separate from Pod address ownership

Apply [internal traffic policy](https://kubernetes.io/docs/concepts/services-networking/service-traffic-policy/) to ClusterIP requests after NetworkPolicy filtering. Derive client and destination nodes from the runtime inventory. Preserve NodePort routing when the Service requests local ClusterIP endpoints.

A node address can belong to multiple host-networked Pods. Require a live member and the current Service controller reference. Verify the selector and resolve the target port with [Kubernetes FindPort](https://github.com/kubernetes/kubernetes/blob/v1.37.4/staging/src/k8s.io/endpointslice/utils.go). Keep manual endpoint inference and direct Pod proxy access limited to private addresses.

## 069 · Overlap initialization while preserving readiness checks

Prepare the runtime and local network while the API starts. Keep the egress socket reserved until the supervisor verifies API readiness and grants. Close the worker startup pipe without a grant on failure. The worker must finish its first reconciliation before the launcher reports readiness.

Docker can assign independent sandbox addresses concurrently. Use the Go scheduler budget for the [Kubernetes keyed locks](https://pkg.go.dev/k8s.io/utils/keymutex) so simultaneous sandbox creation scales with available execution capacity. Inventory reads, fixed address allocation and removal require exclusive access. Hold a shared policy lock for unfiltered starts and an exclusive lock when filters can change.

## 070 · Connect external kubelets through an isolated profile

Use stock kubelet and kube-proxy on dedicated Linux hosts. Keep the CRI socket on the worker. Do not load a local engine into this profile. Only the explicit isolated privilege setting can change privileged admission. The local Docker and CRI profiles retain their existing restrictions.

Use an operator-verified SSH host key and per-node credentials. This deployment has no persistent cluster signing key or automatic [CSR approval service](https://kubernetes.io/docs/reference/access-authn-authz/kubelet-tls-bootstrapping/). Issue credentials offline with the existing certificate lifetime. Discard issuer keys. Require re-enrollment on renewal. Use [kubelet Webhook authorization](https://kubernetes.io/docs/reference/access-authn-authz/kubelet-authn-authz/) and a distinct API proxy identity.

Keep the Windows API on loopback. Use the existing Service range and relay address calculation. The reference inventory retains the tested API and egress ports and private subnets. These are example settings. SSH selects a free reverse forwarding port because a fixed bind can be denied on an enforcing guest. Reuse the existing startup deadline and restart policy. Pin Ed25519 host keys using the wire encoding from [RFC 8709 section 4](https://www.rfc-editor.org/rfc/rfc8709#section-4).
