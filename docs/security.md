# Security of a local lab

Use a Windows account you trust. Keep the cluster directory and Docker context private. Anyone with the admin kubeconfig can control the cluster. A user with local Docker access can inspect application data and change runtime resources.

Use trusted images and manifests. The control plane and worker run under your Windows account. Docker Desktop runs the Linux workloads. This preview is intended for a single user. It provides no NetworkPolicy enforcement or isolation between hostile tenants.

## v0.8.0 review

The review covered the new Pod lifecycle, API permissions and storage boundary. It also checked Docker helper ownership and installer extraction. The checks below cover specific failure cases. They cannot prove that all privilege escalation paths are absent.

| Area | Control | Verification |
|---|---|---|
| Node identity | The API uses [Node authorization and NodeRestriction](https://kubernetes.io/docs/reference/access-authn-authz/node/). The node cannot create or delete PVs. | API flag test and live authorization checks |
| Storage identity | A separate client can list claims, read the local class and manage PVs. It has no Secret or RBAC write permissions. | Binding tests and live authorization checks |
| Pod privileges | The worker validates every member before startup. Docker applies no-new-privileges and drops NET_RAW. The namespace holder runs as a non-root user with all capabilities dropped. | Worker tests, rejected Pods and Docker inspection |
| File projections | Every read-only snapshot has a fresh provider name. An emptyDir cannot select a Secret volume by name. | Adapter identity and mount tests |
| Volume lifecycle | The worker checks the claim namespace and UID against the bound PV. The provider accepts only owned local volumes without driver options. | Binding tests, failed write, replacement, Delete and Retain checks |
| Registry credentials | The worker selects credentials for each image and respects repository path boundaries. | Registry and path selection tests |
| Installation | Setup keeps the ZIP open for reading from checksum verification through extraction. | Offline upgrade, rollback and removal test |

## Local node identities

Each [local node](nodes.md) has a distinct client key and serving key. The worker reads assigned Pods with that node's identity. The API restricts access to referenced Secrets and claims. All nodes run under the same Windows account and share the worker process. Use the lab with trusted workloads. The loopback addresses do not accept joins from another PC.

## Resource limits

Scheduling limits control which requests fit in a lab. A Pod without a request can still use resources. Set container limits when a workload must stay within a CPU or memory budget. The [resource report](scheduling.md) uses the existing node identity and does not require new API permissions.

## Metrics access

The API server authorizes reads of `pods` and `nodes` in `metrics.k8s.io`. The metrics listener binds to loopback and requires a dedicated proxy client certificate. Its issuer is separate from the main API client trust bundle. The extension exposes names, labels and resource usage. Limit access to the namespaces and resources a client needs.

## Protect data

- Keep administrator keys and runtime sockets out of Pods. The worker omits automatically projected service account tokens.
- Use test credentials. The local database and mounted files can contain plaintext values. A Secret projection is a snapshot. Replace the Pod when you rotate a Secret.
- Check the [storage lifecycle](pods.md#storage-limits) before deleting claims or resetting a lab. Back up application data separately.
- Application logs can contain secrets. Treat the private `pod-logs` directory and optional `audit.log` as sensitive. Review [diagnostics and retention](logging.md) before sharing a report.
- Verify downloads against the release checksums. The Windows preview packages are unsigned.

See [Contributing](../CONTRIBUTING.md) for the test commands. The checks use disposable labs on a Windows host with Docker Desktop.
