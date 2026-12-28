# Engineering decisions

Use the [source guide](docs/source.md) to locate an implementation. See the [release plan](ROADMAP.md) for future work.

| Topic | Decisions |
|---|---|
| [Rust and Go](#languages) | 001, 002, 011, 024 |
| Windows processes, profiles and installation | 001–007, 010, 014 |
| Runtime providers and Pod execution | 008, 012–013, 015, 018, 035 |
| Networking and local storage | 016–019, 042 |
| Permissions and isolation | 004, 019–020 |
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

The earlier [feasibility study](docs/feasibility.md) proposed running K3s in a Linux compatibility environment. That proposal is superseded. Kubernetes lists Linux targets for its [server builds](https://github.com/kubernetes/kubernetes/blob/v1.37.4/hack/lib/golang.sh). Every upstream update requires a Windows integration test.

## 002 · Pin dependencies and test behavior

Accepted 2026-12-27.

Commit Cargo.lock and the Go module checksums. Use matching Kubernetes staging modules because the upstream repository uses local replacements. Build kubectl from the same revision. Keep the upstream packages outside the Rust application.

Determinism means fixed dependency versions and a repeatable acceptance test. Cryptographic key material must stay random. Kubernetes generates object identifiers and timestamps. We do not claim bit-identical binaries.

On 2026-12-27 the initial Windows x64 build and the scripted build produced matching SHA-256 values for the five upstream executables on one machine. Both builds used the local Go cache. This check does not establish cross-machine reproducibility.

## 003 · Keep winELF independent

Accepted 2026-12-27.

Use a real Kubernetes scheduler and real controllers. A test may insert a temporary Node to check scheduling. Never register a placeholder worker during normal startup. Keep Linux compatibility code in the winELF repository.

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

The control plane has no dependency on winELF. Plan for optional providers. A Linux worker can use containerd through CRI. Docker and Podman can host Linux workloads through their engines. Their Windows backends may use a Linux VM. The Windows control plane remains independent of those choices.

## 009 · Restrict the initial worker to Hello World

A user starts a one-use worker with an explicit CLI command. Keep the Windows control plane independent of the engine. Verify a scheduler binding and inspect the container before reporting success. Test real Docker events separately from the scheduler fixture. General Pod execution requires a future worker with lifecycle and networking support.

## 010 · Keep cluster selection local to winKube

Give each named cluster separate state and a port range. Record the active selection in the user's profile. Do not switch an external kubectl context. Apply optional CPU and memory limits to the existing Windows job.

## 011 · Add an optional native worker for Nginx

Use the existing Kubernetes Go module graph for client-go and CRI streaming. Build a Windows executable under the Rust supervisor. Reuse the Kubernetes implementation of port forwarding so a standard kubectl client can connect. Keep Docker access out of the control plane and the scheduler.

The worker reconciles only the single-container Nginx example. A pinned digest makes the supported image reproducible across builds. Reject unsupported workloads instead of executing arbitrary Pod commands. The Hello World command remains a separate one-use path.

## 012 · Keep workload execution behind a runtime contract

The worker needs instance discovery, start, removal, log access and a connection to the workload port. Keep those operations behind the Go Runtime interface. A new provider must support the same Pod UID ownership and cleanup rules. The in-memory tests check recovery and readiness independently of Docker. A future winELF adapter can invoke a separate process or use local IPC. No winELF implementation ships with this release.

## 013 · Use a CRI v1 subset and explicit provider features

This supersedes the Nginx restriction in 011 and the bespoke runtime calls in 012. The worker uses generated Kubernetes runtime and image clients. Run the bundled Docker adapter over an in-memory gRPC transport. Do not expose a Windows runtime listener. Real protocol calls let us test image policies and lifecycle requests with a second provider. The adapter is not a full CRI implementation.

Keep kubelet responsibilities in the worker. The worker negotiates CRI v1 and checks provider capabilities. Docker owns engine access, port bindings and volume storage. Stream data, log reads and volume preparation need extensions. A future external runtime needs a secure transport and those extensions. See [the integration guide](docs/runtime.md).

## 014 · Probe readiness directly

Use the existing cluster keys to query the loopback API over verified TLS. The controller and the bootstrap client may race to create the default service account. Both paths require a subsequent successful read. This removes process launch overhead and a long initial wait. Do not skip API or worker readiness to improve the timing.

## 015 · Use the normal worker for the smoke test

Replace the separate Hello World execution path from 009 with a manifest. The old experimental Podman shortcut cannot provide the full worker contract. Require an explicitly enabled worker. Do not start pending user workloads as a side effect of the smoke test.

## 016 · Plan networking in the worker

Use Kubernetes EndpointSlices for Service membership. Check endpoint identities against the provider inventory before routing traffic. Give providers a complete desired network plan. A future winELF provider can implement address allocation and routing directly, independent of Docker's Linux helpers.

## 017 · Use explicit IPv4 addresses on a private bridge

Assign real Pod addresses and make the Kubernetes ClusterIP reachable inside the lab. Use separate address blocks for new profiles. Keep the existing Service range for upgrades. This preserves Service addresses but limits concurrent legacy labs.

A published Docker application port allowed traffic across two test bridges. Keep workload ports and ClusterIPs unpublished. Use a separate frontend for NodePort traffic and a provider stream for forwarding and probes. This adds helper processes and keeps administration off the application network.

## 018 · Share one runtime sandbox per Pod

Use one CRI sandbox for all init and application containers. Track retries and probe state by container name within each Pod UID. Keep the Docker namespace holder inside the adapter. A future winELF provider can supply the same loopback and port behavior with its own network stack. Shared-memory transport remains optional.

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

**Alternative considered.** A Rust worker could use generated protobuf bindings and a Kubernetes client. We would have to verify exec, port forwarding and event behavior against each upstream version. The API server, scheduler and controllers would still require the upstream Go build. We have no measurement that justifies a rewrite for performance.

**Maintenance cost.** Contributors need both toolchains. Keep each process independent. Use CLI arguments, the Kubernetes API and the [runtime contract](docs/runtime.md) at component boundaries. Keep engine calls in the provider. This leaves winELF free to use Rust.

**When to review.** Revisit the worker language if a compatibility issue, a measured resource cost or a recurring maintenance problem warrants a change. Compare both implementations with the same [release checks](CONTRIBUTING.md#release) before moving a boundary.

<a id="scheduling"></a>

## 025 · Report provider capacity and keep scheduling limits separate

**Decision.** Ask the selected runtime for total CPU, memory and Pod slots. Publish these as Node capacity. Apply optional profile ceilings to compute allocatable resources. Never advertise more than the provider reports.

**Reason.** Windows process limits govern the supervisor job. A workload engine can use a different resource pool. Docker Desktop exposes its Linux engine totals. A future winELF provider must report its own pool. The scheduler already accounts for assigned requests, so subtracting them from allocatable would count them twice.

**Limits.** The Docker adapter uses a 110-Pod ceiling within the bridge's /25 address pool. Other labs and applications can share the same engine. The report describes placement capacity. It cannot guarantee unused physical memory or CPU time.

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

## 029 · Treat separate Windows hosts as a distinct milestone

The local design tests Kubernetes placement and planned maintenance. One process failure can stop every local worker. A shared engine cannot demonstrate independent host recovery. The [0.9.x plan](ROADMAP.md) therefore includes independently runnable workers on Windows hosts, each with its own runtime and credentials.

Follow the upstream node model for enrollment and heartbeats. Keep etcd and the engine private. Require routable Pod networks and explicit storage locality. Test worker loss separately from drain. The [acceptance plan](docs/distributed-testing.md) defines the evidence required before claiming distributed support.

## 030 · Validate node counts against runtime resources

The original eight-node limit described the first locally verified range. It had no measured performance basis. Remove it. Before issuing worker credentials, verify that each node can receive a positive CPU share, memory, a Pod slot and a loopback address. Leave engine-specific ceilings with the provider. A synthetic Node record exercises less code than a local worker. See the [exploratory measurement](docs/preview-review.md#earlier-exploratory-measurement).

<a id="metrics"></a>

## 031 · Measure each container through CRI

Use the runtime's cumulative CPU counter and working set. Keep the conversion from Docker Engine data in the adapter. Other providers, including winELF, can implement the same CRI call. Require two valid readings from the same container instance. Never turn a failed measurement into an idle reading. Report only workload totals on each logical node to avoid counting host usage several times.

## 032 · Use API aggregation and the upstream HPA

Serve the resource metrics API on an authenticated loopback listener. Register both v1 and v1beta1 because the bundled clients use different versions. Verify the serving certificate with a separate issuer. Keep worker and administrator credentials out of the aggregation transport.

Scaling decisions remain with the controller manager. Test the behavior by applying a bounded load and observing the Ready replica count change in both directions. Keep the lab's short stabilization window in the sample manifest.

<a id="policy"></a>

## 033 · Enforce policy inside the Pod network namespace

Direct Pod traffic stays on the bridge and can bypass a Service relay. Use the Linux kernel to filter it. Restrict network administration to a short-lived helper in a verified lab namespace. Keep host networking, runtime sockets and application credentials out of that helper. Replace only the winKube table. Keep policy selection in the worker so winELF can enforce the same plan using its own network stack.

An isolated container must wait for the filter to succeed before startup. On failure to update an existing filter, request a stop for the affected sandbox and report the failure. Retry through reconciliation. This behavior favors containment over availability.

## 034 · Authorize the original Service connection

The relay's outgoing connection has a different source address. Resolve access for the original client and final backend port. Permit a backend only when both directions allow the connection. Keep authenticated administration and health probes available. For a loopback NodePort, exclude ingress-isolated destinations when the frontend has no original Pod identity.

## 035 · Connect to user-managed CRI v1 services

Keep the generated runtime and image clients from decision 013. Allow an explicit local Windows named pipe for each service. Restrict the connection to a trusted pipe owner. Preserve the original selection in the worker session so that cleanup can reach it after a profile change. The operator manages the service lifetime.

Use one node with an explicit scheduling budget. CRI does not define a portable host capacity query. Check readiness on heartbeat and probe the statistics method before advertising metrics. Read assigned CRI log files under the profile. Use synchronous exec for short commands.

Keep optional extensions separate. A future winELF build can implement [the external contract](docs/runtime.md) without Docker or a change to the control plane. Require additional integration before advertising Service routing, volume support or policy enforcement. A Pod selected by an unsupported NetworkPolicy must stop.

## 036 · Publish the verified Windows preview

Make the v0.9.2 prerelease available for local development. Keep its original tag and checksums so a user can verify the exact build that passed the local tests. Record the test scope and known limits in the [candidate report](docs/candidate.md). Update source documentation on main without replacing release files.

Keep website hosting and package registry publication separate from repository visibility. The manual workflow prepares a draft for review. The full stress and security review remains on the 0.9.x plan.

## 037 · Publish the tested site on GitHub Pages

Serve the [website](https://joelshajan.github.io/winKube/) from the same repository as the release instructions. The Website workflow stages public files and checks that the PowerShell examples match the README. Only the deployment job on `main` has permission to publish. A pull request can test a change without updating the live site.

Keep the Windows build separate. A website change can deploy without rebuilding Kubernetes or publishing a package.

## 038 · Join a worker from the standard Windows installation

Use `winkube worker` on the joining PC. Keep control-plane startup separate. Each joining PC runs its own worker process with independent credentials and a local runtime. Use the upstream Kubernetes Lease controller and Node owner reference. The Node authorizer limits Kubernetes API access. The provider must independently check which objects it owns in the local runtime. Preserve the existing local worker group for single-PC scheduling labs. Defer a smaller installer to the [packaging task](ROADMAP.md#future-packaging-task).

Use offline approval and compare fingerprints over a separate trusted channel. Keep the worker key on its originating machine. Require a new issuer for every enrollment. Scope cleanup to the certificate. Start no remote API gateway until the operator approves a specific peer and listener.

Pin new local volumes to the provisioning computer's logical nodes. A joined worker must refuse a local persistent claim. Keep separate-host support unverified until the [distributed test plan](docs/distributed-testing.md) passes on independent machines.

## 039 · Confirm ownership before recovery

Store cleanup intent before a joined worker changes the runtime. Preserve the original endpoint and certificate identity across a failed stop. Require local cleanup to complete before changing providers. A new enrollment cannot clean up the old identity. For a local disk, persist the PV and its finalizer before provisioning. After an uncertain API response, use the next complete inventory to decide whether to retry.

Replace a stopped lab's local certificates under exclusive ownership. Keep the original public CA as a stable runtime identifier. Reject restored credentials with untrusted permissions. Keep the service-account signing key independent of TLS renewal.

## 040 · Require complete evidence before reporting success

Confirm container exit, Pod readiness gates and source timestamps before reporting completion, readiness or resource usage. Bind each stream to the current Pod and container attempt. Invalidate cached policy when the namespace changes. Expire Service routes if reconciliation cannot refresh them.

Check the content of an installation before accepting a same-version repair or rollback. Verify the checksum manifest and both hosted workflows against the intended release commit. Record compiler identities and resolved dependencies in the packaged notices.

<a id="upstream"></a>

## 041 · Use upstream components unchanged

Use verified releases or compile pinned upstream source without changes. Use supported configuration and public interfaces. Keep adapters in winKube. This rule applies to experiments and every shipped build. Do not patch upstream source or executables, carry a fork or apply a build overlay.

If a replacement requires an upstream change, keep the winKube implementation. Reconsider it when a released version supports the required behavior. Check compatibility and maintenance cost before replacing a working component. This keeps upgrades independent of private patches.

## 042 · Keep DNS records in the worker's network plan

Keep the built-in resolver for the Docker provider. The [native CoreDNS experiment](docs/coredns.md) used the unmodified Windows binary. The Kubernetes plugin answered a headless Service query from a manual EndpointSlice without a matching runtime Pod. The worker checks the Pod UID and address before publishing that record.

Keep the experiment outside the distribution. A replacement must preserve the lab's ownership checks and isolation. Reconsider a stock DNS server if a required feature justifies a separate Windows process and a protected connection from the Pod network.

<a id="metrics-choice"></a>

## 043 · Keep the worker's resource metrics API

Keep decisions 031 and 032. The [Windows Metrics Server experiment](docs/metrics-server.md) confirmed that unmodified v0.9.2 supports kubectl top and the upstream autoscaler with a kubelet-compatible scrape endpoint. It serves v1beta1 only. The decoder drops a node when its cumulative CPU or memory sample is zero. An idle logical node in winKube has zero workload usage by design.

Keep the adapter in the test tree. Do not invent usage or charge Windows overhead to every logical node to keep it visible. Reconsider replacement when an unmodified release can preserve both API versions and the distinction between idle nodes and missing measurements.
