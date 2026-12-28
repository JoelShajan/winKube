# Kubernetes compatibility on Windows

**winKube v0.9.4 and Kubernetes v1.37.4** · 29 December 2026

The official runner selected 351 of 462 conformance cases. **261 passed, 89 failed and one was inconclusive.** The 111 unrun cases have no result. The pass rate was 74.6% among the 350 cases with a verdict. The selection favored cases we could exercise on the local Docker backend. The rate applies only to those 350 cases.

One case (237, ProxyWithPath) exceeded the suite deadline in both attempts. Its final run had an 18-minute budget. We counted it separately from the 89 failures. These include cases blocked by test setup. Several failures share a single cause.

The strongest results came from the upstream control plane. All eight Deployment cases, all seven DaemonSet cases and all five CronJob cases passed. Seven of eight StatefulSet cases passed. The eviction test required a host port before it could exercise eviction. The suite also confirmed ordinary init startup, shared disk-backed emptyDir, basic Secret and ConfigMap mounts, and taint-based eviction.

[Complete case index](compatibility.csv)

## Results by area

| Area | Passed | Failed | Inconclusive | Unrun |
|---|---:|---:|---:|---:|
| API machinery | 74 | 3 | 0 | 23 |
| Applications | 48 | 12 | 0 | 0 |
| Architecture | 1 | 0 | 0 | 0 |
| Authentication | 11 | 5 | 0 | 11 |
| kubectl | 14 | 3 | 0 | 0 |
| Events | 4 | 0 | 0 | 0 |
| Networking | 27 | 15 | 1 | 4 |
| Node | 54 | 33 | 0 | 12 |
| Resource allocation | 5 | 0 | 0 | 0 |
| Scheduling | 4 | 3 | 0 | 4 |
| Storage | 19 | 15 | 0 | 57 |
| Total | 261 | 89 | 1 | 111 |

The case index uses upstream source groups. The scope is limited to this build, one Windows PC and the Docker provider. The results describe unmodified Kubernetes tests on a local learning cluster. They cannot establish certification, feature parity with Linux, multi-host support or compatibility with another runtime.

The [packaged scheduling suite](../scripts/test-scheduling.ps1) passed resource accounting, node selection, taints, preemption and drain with supported fixtures. The [network suite](../scripts/test-network.ps1) passed DNS search, HTTP and UDP routing, endpoint readiness, helper recovery and isolation across two profiles. The [workload suite](../scripts/test-workloads.ps1) also passed. These controls use different fixtures and are excluded from the upstream totals.

## Findings

Case numbers follow the order of the Windows runner’s `[Conformance]` list. Some tests failed during setup. In those cases, the table identifies the first blocker.

### Workload identity and lifecycle

| Cases | Observation |
|---|---|
| 131, 133, 135, 137–140 | Indexed Jobs inject a field reference to the completion index in a Pod label. The [environment resolver](../upstream/cmd/winkube-worker/inputs.go) rejects that reference. Pods stayed Pending with CreateContainerConfigError. This prevented the tests from exercising success policies and per-index backoff. |
| 128–129 | The upstream Job fixtures requested a privileged container. The API denied creation before the failure policy ran. |
| 287–288 | Successful init sequencing passed. Failed init attempts exposed different waiting and condition reasons. One case expected PodInitializing and saw ContainerCreating. Another expected ContainersNotInitialized and saw PodInitializing. |
| 268–270 | The file and fallback tests received an empty termination message. The non-root test with a custom termination path exited unsuccessfully. A separate exit-7 control also lacked its expected fallback log message. |
| 282–283 | The worker rejected the updated Pod after the ephemeral container was added. The requested debugger never reached Running. |
| 306–307 | The worker did not advance `status.observedGeneration`. The tests read zero when the expected values were 500 and 1. Graceful deletion case 305 passed. |
| 263 | The hook fixture first needed a restartable init container. The worker rejected its per-container restart policy. The separate postStart control also failed validation. |

**Namespace deletion.** Two namespaces from the shared run still contained Pending Indexed Job Pods with the Job tracking finalizer more than ten minutes after deletion was requested. A separate comparison used one ordinary Job and one Indexed Job, each with one completion. The regular Job succeeded. The Indexed Job reproduced the field reference error. Their namespaces disappeared within 8 and 15 seconds respectively. The smaller test did not reproduce the prolonged delay.

### Security settings, identity and scheduling

| Cases | Observation |
|---|---|
| 299–301, 309–318, 363–364, 369 | Restricted fixtures requested a Pod security context with RuntimeDefault seccomp. The worker rejected it. A minimal control reproduced the rejection with that setting alone. This blocked Pod updates, resize, deadline, Pod status, stream and scheduler assertions. |
| 174 | A client could not read the expected API token. A control that explicitly requested token mounting also found no token file. The worker skips the automatically injected projection. |
| 164, 170, 175, 181 | Projected Pod certificates, issuer discovery, explicit token projection and trust bundle fixtures depend on projected volumes. The test workloads could not start. |
| 276–279, 281 | The worker rejected resourceFieldRef and Pod or host IP field references. Pod UID case 280 passed. |
| Control | A 1 MiB ephemeral-storage request was unschedulable on all three nodes. The worker advertises CPU, memory and Pod slots. |

### Networking and API access

| Cases | Observation |
|---|---|
| 210 | The default Kubernetes Service existed. The API server did not create the expected Endpoints resource. The test failed before its EndpointSlice check. winKube starts the API server with endpoint reconciliation disabled and routes this Service separately. |
| 145, 150, 189, 203–204, 236, 238 | The proxy tests, Guestbook and replica validations depended on API proxy requests. Windows could not retrieve the expected responses through the proxy. Several workloads were already Running. |
| 212–218 | The DNS tests tried to read result files through the Pod proxy. That request failed. These results cannot establish which individual DNS records, resolver libraries or host-file checks would pass. |
| 219 | The worker rejected custom Pod DNS settings. |
| 222–223 | Services with manually supplied EndpointSlices failed to return the expected hostname. These fixtures provide addresses without the Pod target reference required by the [worker's network plan](../upstream/cmd/winkube-worker/network.go). |
| 247, 252 | NodePort affinity probes inside a Pod called the node's loopback address. That address points back to the Pod in its own network namespace. winKube publishes NodePorts on Windows loopback. ClusterIP affinity cases 248 and 253 passed. |
| 155 | The StatefulSet eviction fixture first creates a Pod with a conflicting host port. The worker rejected the port. Other StatefulSet scaling, rollout and status cases passed. |
| 293–294 | The supplied host alias was missing from /etc/hosts. A separate test of kubelet-managed host files required a hostPath volume, which the worker rejects. |
| 3, 29, 38 | The test webhook, sample aggregated API server and CRD conversion webhook requested HTTPS probes. The worker only accepts local HTTP for HTTP-format probes. |
| 321 | The worker rejected the gRPC liveness probe. All eight selected HTTP, TCP and exec probe cases passed. |

**Paired HTTP control.** A client on another logical node retrieved the expected body from one server via Pod IP, ClusterIP, short Service name and fully qualified name. Requests for the same path through the Pod and Service API proxies timed out after 10 seconds. This isolates a path difference on this PC. It does not establish the cause of every network failure.

**Service links.** A separate control created a Service before starting its client Pod. The expected service environment variable was absent. The upstream Service environment case 312 stopped at the security context check.

### Volumes

| Cases | Observation |
|---|---|
| 377, 386, 445 | Mounted ConfigMaps and Secrets reflected startup contents. Existing files stayed stale and missing optional files did not appear after the source changed. |
| 381, 413 | The worker rejected key-to-path mappings. The 50-volume case did not reach its concurrency assertion. |
| 387, 419, 455 | Downward API volumes, projected ConfigMap volumes and subPath mounts failed validation. |
| 284 | The worker rejected an image volume before it could test pull policy or mounting. |
| 399, 401, 403, 405, 407, 409, 411 | The emptyDir permission cases requested SELinux options. The worker rejected the Pod security context. Separate controls also confirmed fsGroup rejection. The ordinary shared emptyDir test passed. |
| 271 | The restart-policy fixture uses memory-backed emptyDir to preserve its restart counter. The worker rejected that medium. A separate control rejected an emptyDir size limit. |

## Test environment and method

The [test selection](../scripts/compatibility/groups.psd1) uses the official Windows amd64 e2e.test and Ginkgo executables from Kubernetes v1.37.4. Case names in the index come from Kubernetes, copyright The Kubernetes Authors, licensed under [Apache 2.0](https://github.com/kubernetes/kubernetes/blob/v1.37.4/LICENSE). The list of 462 names matched the tagged [upstream conformance catalog](https://github.com/kubernetes/kubernetes/blob/v1.37.4/test/conformance/testdata/conformance.yaml) in order. The Kubernetes source tree supplied its original fixtures. No upstream code, test or image was modified.

The Windows 11 x64 host used the published [winKube v0.9.4 ZIP](https://github.com/JoelShajan/winKube/releases/tag/v0.9.4), Docker Desktop Linux engine 29.8.2 and three logical nodes per test profile. The ZIP SHA-256 was `29c55e27d151c87b716d52f3c45ed61f19ae4668d77d545445c8c0bc2b13164e`. The scheduler and DaemonSet groups used a second profile. All profiles shared the PC and Docker engine. No other physical hosts participated.

Several batches overlapped. Ginkgo ran up to five processes per batch with seed 941. Shared CPU, image pulls and API timeouts can influence timing. The first runner setup could not resolve relative certificate paths. A private flattened kubeconfig fixed setup. Providing the source root for kubectl fixtures and putting GNU diff on the test process PATH corrected two further runner issues. The diff test then passed. Both Update Demo cases reached the HTTP validation step.

The case index counts each name once. Its group column identifies the batch used for the recorded result. The finding column for an unrun case explains the exclusion and makes no prediction about its outcome. It uses the last completed assertion result after correcting runner prerequisites and repeating interrupted groups. A suite deadline is inconclusive. An individual upstream assertion that exhausted its own wait is a failure. A failure during setup does not prove the later behavior is broken. The local controls and smoke repeats add no cases to the totals.

### Outside the selection

The case index marks every unselected case. Most repeat a setup that already failed, such as the same HTTPS webhook, projection, subPath, memory volume or hook. Some require host networking, a CSI driver or sysctls outside this lab's scope. The 200-trial parallel Service latency test and additional disruptive preemption cases were outside this run's resource budget. No success or failure is inferred for any omitted test. The run excluded tests outside the conformance tag, independent runtimes and physical host failures.
