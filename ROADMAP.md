# winKube release plan

## 0.8.x · Local clusters

| Target | Work | Verification |
|---|---|---|
| 0.8.1 | Improve container logs, Kubernetes events and diagnostics. | Recover logs from the previous attempt. Check log limits, rotation and redaction. Trace a failed Pod from its events. |
| 0.8.2 | Report node resources and verify scheduling. | Check resource requests against advertised capacity. Test taints, tolerations, affinity and eviction. |
| 0.8.3 | Run multiple worker nodes in one local cluster. | Place Pods on separate nodes. Drain one node and verify that eligible workloads move. Check node credentials and storage access. |

## 0.9.x · Public preview

| Target | Work | Verification |
|---|---|---|
| 0.9.0 | Add resource metrics and horizontal Pod autoscaling. | Check `kubectl top` and verify that a workload scales under load. |
| 0.9.1 | Add NetworkPolicy enforcement and strengthen workload isolation. | Verify allowed and denied traffic across nodes and namespaces. |
| 0.9.2 | Support external CRI runtimes. | Test runtime selection and capability reporting. Keep winELF optional. |

Stay on 0.9.x for the public preview. Review the repository history, release assets and installation instructions before changing visibility. Publish the preview and collect feedback. Use further 0.9.x releases for fixes.

## 1.0.0 · Stable release

Review public preview feedback before starting 1.0.0. The release sequence goes directly from 0.9.x to 1.0.0.
