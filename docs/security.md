# Security of a local lab

Use a Windows account you trust. Keep the cluster directory and Docker context private. Anyone with the admin kubeconfig can control the cluster. A user with local Docker access can inspect application data and change runtime resources.

Use trusted images and manifests. The control plane and worker run under your Windows account. The selected runtime runs the Linux workloads. This preview is intended for a single user. With Docker, use [NetworkPolicy](network-policy.md) to restrict Pod traffic. All local nodes share a host. This preview cannot isolate hostile tenants.

## Container privileges

Running as root and running in privileged mode are separate choices. `runAsUser: 0` selects the root user inside the container. The runtime still enforces the container's capabilities and security settings. A Pod or container that requires `runAsNonRoot: true` cannot use UID 0.

The API server rejects `securityContext.privileged: true`. For example, creating a Job with a privileged container returns an error on `spec.template.spec.containers[0].securityContext.privileged`. The rejected Job has no Pods or logs. Correct the manifest only if the workload can run with ordinary permissions. There is no privileged mode on the shared Docker engine or the current external CRI connection.

The worker rejects `hostPID` and `hostIPC`. A local Docker Pod can share the [logical node network](networking.md#share-a-logical-node-network). A [node path](volumes.md#use-a-node-directory) refers to the filesystem of that logical node. Other workloads on that node can request the same path, including workloads in another namespace. Keep credentials in Secrets.

## SELinux

From v0.9.19, the worker accepts `seLinuxOptions` for Linux processes when a trusted [external CRI service](external-cri.md#supported-features) guarantees enforcement. Check the selected profile first.

```powershell
winkube --cluster lab capabilities --engine cri
```

Check `features.SELinux`. The service must report the [winKube enforcement condition](runtime.md#selinux-enforcement). Standard CRI readiness alone leaves this feature disabled. The worker trusts the service to enforce the label on Linux. It cannot inspect the Linux kernel from Windows.

Set the label in the Pod security context. A container can replace the entire label. This applies to init containers, sidecars and ephemeral containers. Use the [Kubernetes Baseline](https://kubernetes.io/docs/concepts/security/pod-security-standards/#baseline) types and omit custom users and roles. The worker accepts a sensitivity such as `s0` and optional categories such as `s0:c0,c1`. The runtime checks its local policy.

`features.SELinuxRelabel` covers private volume contents. Both current adapters report `false`. The external adapter requires a Pod without volumes. Disable automatic token mounting only for workloads that do not need Kubernetes API credentials.

With Docker or a CRI service that cannot guarantee enforcement, the Pod stays Pending. Run `kubectl describe pod NAME` and check the waiting message under `UnsupportedSpec`. The worker starts no container in that Pod. An unsupported ephemeral container added later leaves the running application in place.

## Pod sysctls

From v0.9.18, set supported [namespaced sysctls](https://kubernetes.io/docs/tasks/administer-cluster/sysctl-cluster/) in the Pod security context. The following setting applies to the Pod's private IPC namespace.

```yaml
spec:
  securityContext:
    sysctls:
      - name: kernel.shm_rmid_forced
        value: "1"
```

Read the value with `kubectl exec <pod> -- cat /proc/sys/kernel/shm_rmid_forced` if the image includes `cat`. Containers in the same Pod share the setting. A network sysctl requires a private network namespace.

Use `winkube capabilities --engine docker` to see the base `Sysctls` list. The Docker worker also checks the engine's Linux kernel version for version-dependent safe settings. The external CRI client uses the base list. The runtime can impose further restrictions.

The API server can reject invalid combinations before scheduling. If the worker denies a sysctl, the Pod fails with reason `SysctlForbidden`. Check `kubectl describe pod <pod>` for the event.

## RuntimeDefault seccomp

In v0.9.5, set `securityContext.seccompProfile.type` to `RuntimeDefault` at Pod or container level. The Pod setting applies to both init and application containers. The worker checks every member before starting the first one. It rejects `Unconfined`, local profiles and legacy profile annotations.

The Docker adapter requires the Linux engine to report its built-in seccomp profile for an explicit request. It checks again before creating the container. A custom or unidentified engine profile cannot satisfy the request. An external CRI runtime receives the standard `RuntimeDefault` request and must enforce it. Use only a trusted runtime.

The worker also rejects privilege escalation, added capabilities and an effective UID of zero with `runAsNonRoot: true`. Numeric user and group IDs must be in the range 0–2147483647. A group override requires a user ID.

## Hooks and termination messages

Container commands run with the workload's permissions. HTTP actions use the provider connection to the container. HTTPS actions permit self-signed certificates and do not authenticate the server. The worker does not follow redirects or retry HTTPS requests over plaintext.

Pod readers can see the termination message even if they cannot read container logs. Use `FallbackToLogsOnError` only for workloads whose last log lines are safe to expose in Pod status. Keep credentials out of hook arguments and headers because the Pod specification contains them.

## v0.8.0 review

The review covered the new Pod lifecycle, API permissions and storage boundary. It also checked Docker helper ownership and installer extraction. The checks below cover specific failure cases. They cannot prove that all privilege escalation paths are absent.

| Area | Control | Verification |
|---|---|---|
| Node identity | The API uses [Node authorization and NodeRestriction](https://kubernetes.io/docs/reference/access-authn-authz/node/). The node cannot create or delete PVs. | API flag test and live authorization checks |
| Storage identity | A separate client can list claims, read the local class and manage PVs. It has no Secret or RBAC write permissions. | Binding tests and live authorization checks |
| Pod privileges | The worker validates every member before startup. Docker applies no-new-privileges and drops NET_RAW. The namespace holder runs as a non-root user with all capabilities dropped. | Worker tests, rejected Pods and Docker inspection |
| File projections | Each container attempt gets a private read-only projection. The writer receives data over stdin. It has no network or host bind mount. | Adapter identity and mount tests |
| Volume lifecycle | The worker checks the claim namespace and UID against the bound PV. The provider checks the owner and local driver. Disk volumes require empty driver options. A memory volume must match the generated tmpfs options. | Binding tests, failed write, replacement, Delete and Retain checks |
| API server connections | The worker authenticates the cluster egress client with a separate issuer. It accepts only registered listeners or verified cluster routes. | [Route tests](../upstream/cmd/winkube-worker/egress_test.go) |
| Workload identity | The API binds tokens to a Pod UID. Docker uses read-only memory-backed mounts for tokens and private keys. A user with engine access can read these files. | [Identity checks](../scripts/test-identity.ps1) |
| Registry credentials | The worker selects credentials for each image and respects repository path boundaries. | Registry and path selection tests |
| Installation | Setup keeps the ZIP open for reading from checksum verification through extraction. | Offline upgrade, rollback and removal test |

## Renew local certificates

The local certificates last one year. Run `winkube doctor` to check them. Startup and diagnostics warn within 30 days of expiry. If the certificates have expired, you can replace them offline. Back up the private lab and application data first.

1. Check the selected lab with `winkube list`. Retire and revoke enrolled workers before replacing the trust roots. See [worker retirement](worker-enrollment.md#remove-a-worker).
2. Stop the lab. If cleanup fails, restore the original runtime and finish cleanup before continuing.
3. Run the following commands for the default lab.

```powershell
winkube --cluster default down
winkube --cluster default renew --yes
winkube --cluster default doctor
winkube --cluster default up --engine docker
```

For a control-plane-only lab, omit `--engine docker`. The renewal replaces the local trust roots and client keys. It keeps the database, Service range and service-account signing key. The original public CA in `pki/runtime-owner.pem` identifies existing volumes and networks. Keep this file intact. Earlier workers that derive ownership from the current CA cannot safely manage a renewed lab.

Certificates embedded in copied kubeconfigs will stop working. Refresh those copies. The bundled client reads the current files directly. Treat the `retired-pki-*` directory as sensitive because it contains previous keys. Protect any incomplete staging directories in the same way. Re-enroll workers with new identities. Their credentials last 30 days.

## Restoring a lab

Preserve the original Windows owner and private access rules. The lab root must have a protected access control list. Credentials and control files must remain private to the owner and LocalSystem. Reparse points are rejected. If a restore fails these checks, use a trusted private backup with its original permissions. Do not grant access to Everyone to work around a failure.

## Local node identities

Each [local node](nodes.md) has a distinct client key and serving key. The worker reads assigned Pods with that node's identity. The API restricts access to referenced Secrets and claims. All nodes run under the same Windows account and share the worker process. Use the lab with trusted workloads. The loopback addresses do not accept joins from another PC.

## Network permissions

Only use [node networking](networking.md#share-a-logical-node-network) with trusted workloads. Containers that use `hostNetwork` on the same logical node share port bindings and can reach each other's loopback listeners. The Docker provider joins the network of a lab-owned helper. It does not use Docker host mode or grant access to host PID or IPC namespaces. Host port publication on Windows is restricted to IPv4 loopback.

The coordinator receives list access to NetworkPolicies and namespaces for selector evaluation. Each joined worker uses the narrower `winkube-peer-policy-reader` role to list NetworkPolicies. The bootstrap check migrates only recognized legacy bindings. The Docker adapter installs IPv4 filters inside a verified Pod network namespace. A temporary helper runs as root with only NET_ADMIN and a read-only filesystem. It receives no host bind mounts, credentials or Docker socket. Application containers drop NET_ADMIN and NET_RAW. They do not inherit the helper's privileges.

Changes take time to reach each Pod and Service. A policy is not a substitute for application authentication or isolation between mutually untrusted users. The engine administrator can change runtime settings. See [policy limits](network-policy.md#scope).

## Resource limits

Scheduling limits control which requests fit in a lab. A Pod without a request can still use resources. Set container limits when a workload must stay within a CPU or memory budget. The [resource report](scheduling.md) uses the existing node identity and does not require new API permissions.

## Metrics access

The API server authorizes reads of `pods` and `nodes` in `metrics.k8s.io`. The metrics listener binds to loopback and requires a dedicated proxy client certificate. Its issuer is separate from the main API client trust bundle. The extension exposes names, labels and resource usage. Limit access to the namespaces and resources a client needs.

## Protect data

- Restrict access to `pods/proxy` and `services/proxy`. Protect the aggregation client key in `pki/metrics`. The API server trusts that client to forward user identities.
- Keep administrator keys and runtime sockets out of Pods. Give each [ServiceAccount](identity.md) only the permissions its workload needs. Disable automatic token mounting when the Pod does not need API access.
- Use test credentials. The local database and mounted files can contain plaintext values. A mounted Secret can change while the Pod runs. Reopen the file to read the new value. Restart the workload if it consumes the Secret through an environment variable or `subPath`. A failed refresh retains the last published contents.
- Check the [storage lifecycle](pods.md#storage-limits) before deleting claims or resetting a lab. Back up application data separately.
- Application logs can contain secrets. Treat the private `pod-logs` directory and optional `audit.log` as sensitive. Review [diagnostics and retention](logging.md) before sharing a report.
- Verify downloads against the release checksums. The Windows preview packages are unsigned.

## Enrolled worker trust

Enrollment is optional. Keep the API server and etcd on loopback. Only an explicit [worker approval](worker-enrollment.md) enables the additional mutual TLS gateway. The gateway checks the source address and enrolled client certificate before forwarding the inner API TLS connection. Restrict both machines to a private lab network.

Drain a retiring worker and stop it before replacing its credentials. Kubernetes [assumes continuity when a Node name is reused](https://kubernetes.io/docs/concepts/architecture/nodes/#node-name-uniqueness). A replacement gets a new runtime owner ID. Remove the old host's workload network access separately. A stopped or disconnected process cannot be fenced through API permissions alone.

## Local runtime pipes

The Docker adapter and [external CRI client](external-cri.md) send image pull credentials and Pod configuration to the selected local service. Both check the owner on each connection. The owner must be the current user, LocalSystem or the built-in Administrators group. Both request anonymous impersonation. Use only a trusted service with a restricted pipe ACL. Windows pipe ownership checks do not verify which program serves the pipe. A process under the same account is inside the trust boundary.

The external CRI client suppresses gRPC error bodies. It opens logs by a generated name inside the private `cri-logs` directory. Protect that directory as you protect `pod-logs`. The runtime must enforce security settings and manage its network. Use Docker if your application requires NetworkPolicy.

See [Contributing](../CONTRIBUTING.md) for the test commands. The checks use disposable labs on a Windows host with Docker Desktop.
