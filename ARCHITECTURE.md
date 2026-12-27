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

The supervisor places itself in a Windows Job Object before it starts child processes. Children inherit job membership at creation. The job handle stays in the parent until process exit. Windows terminates remaining members when the final handle closes. This covers an abrupt supervisor exit.

The launcher starts etcd and the API server. A native TLS client checks /readyz with the local administrator identity. After that check passes, the supervisor starts the controller manager and scheduler. It starts the optional worker without waiting for service account creation. If the default account is missing, the launcher requests it through the API and verifies the result. Worker mode also requires its initial reconciliation before the launcher can signal readiness.

The launcher serializes lifecycle changes with a command lock. The supervisor watches for a stop request and sends Ctrl+Break to each child group in reverse order. It allows 16 seconds for the worker to stop and eight seconds for each other component. If a component exits unexpectedly, the supervisor restarts the whole control plane. It permits three recoveries per minute. A new session rotates the last log. Each component also rotates at about 4 MiB.

## Source map

| File | Responsibility |
|---|---|
| `src/readiness.rs` | Check API readiness over mutual TLS. |
| `src/hello.rs` | Submit the sample manifest through kubectl and display its logs. |
| `src/profile.rs` | Select and validate cluster profiles. |
| `src/main.rs` | Parse CLI options and resolve local paths. |
| `src/components.rs` | Define component arguments and ports. |
| `src/cluster.rs` | Own the state lock and publish credentials. |
| `src/credentials.rs` | Issue certificates and write kubeconfigs. |
| `src/lifecycle.rs` | Start the supervisor and coordinate user commands. |
| `src/logs.rs` | Capture component output and rotate logs. |
| `src/supervisor.rs` | Manage process lifetime and readiness. |
| `src/windows.rs` | Encapsulate Windows ACLs and Job Objects. |
| `upstream/go.mod` | Pin Go source versions for Windows builds. |
| `tests/native.rs` | Exercise the live API in an isolated lab. |

## Trust boundary

The API requires client authentication. It uses Node and RBAC authorization. The dedicated admin config grants full local cluster access. The scheduler and controller manager have separate identities. A separate certificate authority protects etcd. The CA private keys exist only during setup. Each cluster gets fresh random keys.

The Windows directory ACL limits access to the owner and LocalSystem. All processes run as the same user. The job handles cleanup and does not isolate hostile programs. Only use trusted manifests and trusted directories. The database contains plaintext application data.

## Persistent workload worker

`up --engine docker` enables a Windows worker for the session. The supervisor starts it after the API is ready. It uses a separate certificate authority under `pki/worker`. Existing lab credentials remain valid. The API recognizes the worker as `system:node:winkube-local`. The worker accepts HTTPS log, exec and port-forward requests only from the authenticated API proxy on loopback.

The worker reads assigned Pods and compares their UIDs with the local provider inventory. Kubernetes controllers own Deployments and Jobs. The worker handles individual container lifecycle, health checks and Pod status. A failed list operation cannot authorize cleanup.

The [runtime contract](docs/runtime.md) uses Kubernetes CRI v1 clients. The Docker provider implements the required service methods over in-process gRPC. Its Windows named pipe stays inside the Docker package. Log access, terminal streaming and TCP connections use explicit provider extensions.

The Rust supervisor has no image handling or Pod lifecycle policy. A separate client command, `hello`, submits a sample Pod and reads the result through kubectl. It uses the same worker as any other workload.

See [startup measurements](docs/startup.md) for the latency comparison and method.

## Named clusters

Each named profile stores its own TOML configuration and credentials. Its API port selects the first of three consecutive loopback ports. The background supervisor loads the same profile from its explicit state path. A Windows Job Object limits aggregate commit memory and CPU rate when requested. External engines stay outside that job.

## Installation boundary

The setup executable carries the offline ZIP as a trailer. The Rust bootstrapper extracts it to a unique file. Windows PowerShell checks the embedded digest and stages the contents. The installer keeps one prior version under the installation root. Only the default installation changes the current user's PATH. The state directory stays outside this tree.

On first start from an installed folder, winKube can create a default client configuration. It references keys in the private state directory. It does not overwrite an existing config or change a user-selected KUBECONFIG.
