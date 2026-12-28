# winKube release plan

## 0.8.x · Local clusters

| Target | Work | Verification |
|---|---|---|
| 0.8.1 | Improve container logs, Kubernetes events and diagnostics. | Recover logs from the previous attempt. Check log limits, rotation and redaction. Trace a failed Pod from its events. |
| 0.8.2 | Report node resources and verify scheduling. | Check resource requests against advertised capacity. Test taints, tolerations, affinity and eviction. |
| 0.8.3 | Run multiple Kubernetes Nodes on one Windows PC. | Place Pods on separate nodes. Drain one node and verify that eligible workloads move. Check node credentials and storage access. |

## 0.9.x · Public preview

| Target | Work | Verification |
|---|---|---|
| 0.9.0 | Add resource metrics and horizontal Pod autoscaling. | Check `kubectl top` and verify that a workload scales under load. |
| 0.9.1 | Add NetworkPolicy enforcement and strengthen workload isolation. | Verify allowed and denied traffic across nodes and namespaces. |
| 0.9.2 | Support external CRI runtimes. | Test runtime selection and capability reporting. Keep winELF optional. |
| 0.9.3 | Join independent Windows worker hosts to one control plane. | Verify enrollment, cross-host traffic and recovery after host loss on [separate Windows machines](docs/distributed-testing.md). |
| 0.9.4 | Harden recovery, runtime ownership and workload status. | Check interrupted installation, offline certificate renewal, runtime failures, policy updates and stale samples. |

Use the [worker enrollment guide](docs/worker-enrollment.md) for the experimental 0.9.3 path. Separate hosts remain unverified. Run an independent worker and runtime on each host. Give each worker its own credentials, heartbeat and capacity report. Test network partitions and storage ownership before claiming distributed support. Keep the single-PC lab available for learning.

### Future packaging task

Keep one installer for 0.9.x. A joining host uses `winkube worker` to run one independent worker from the standard installation. It starts no local control plane.

Offer a worker-only Windows package later. Include the worker commands, provider dependencies and required helpers. Omit the database and Kubernetes control-plane binaries. Verify that both installers support the same enrollment files, safe upgrades, revocation and removal without changing cluster state. Test version compatibility before supporting mixed installations.

## Public candidate and remaining review

[v0.9.2](https://github.com/JoelShajan/winKube/releases/tag/v0.9.2) was the first public release candidate for local development. Keep the preview on 0.9.x. Complete the [stress and security test plan](docs/preview-review.md) before the stable release. Include simulated dependencies, failure injection and independent adversarial reviews across all components. This review has no version number. Create a new patch release only if findings require changes. Repeat the affected checks on that build.

Review the release assets and installation instructions for each candidate. Collect feedback on the public preview and use further 0.9.x releases for fixes.

Use the [upstream compatibility assessment](docs/compatibility.md) to prioritize fixes. Repeat affected cases with unchanged upstream tests. Verify the provider can enforce a requested security setting before accepting it. Record remaining limits in the release scope.

## 1.0.0 · Stable release

Review public preview feedback before starting 1.0.0. The release sequence goes directly from 0.9.x to 1.0.0.
