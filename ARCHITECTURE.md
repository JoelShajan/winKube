# Native control plane

## Process boundary

winKube runs in the background by default under the current Windows account. Each control plane component has its own process. No container runtime participates in startup.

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

The launcher starts etcd and the API server. It checks `/readyz` through the matching kubectl with the local admin configuration. After the API responds, it starts the controllers and scheduler. It waits for the default service account before it signals readiness. The native test checks reconciliation and scheduling separately.

The launcher serializes lifecycle changes with a command lock. The supervisor watches for a stop request and sends Ctrl+Break to each child group in reverse order. After eight seconds it terminates an unresponsive child. If a component exits unexpectedly, the supervisor restarts the whole control plane. It permits three recoveries per minute. A new session rotates the last log. Each component also rotates at about 4 MiB.

## Source map

| File | Responsibility |
|---|---|
| `src/engine.rs` | Execute and inspect the pinned container. |
| `src/hello.rs` | Register a one-use worker and report Pod completion. |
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

`up --engine docker` enables a Windows worker for the session. The supervisor starts it after the API is ready. It uses a separate certificate authority under `pki/worker`. Existing lab credentials remain valid. The API recognizes the worker as `system:node:winkube-local`. The worker accepts HTTPS log and port-forward requests only from the authenticated API proxy on loopback.

Every second, the worker reads Pods assigned to its node. It maps each supported Pod UID to a runtime instance. Each cluster has an ownership label derived from its CA certificate. A failed Pod list cannot trigger cleanup. On shutdown the worker removes its own containers. The launcher repeats the ownership check for cleanup after an interrupted session. If Docker is unavailable, restore the same Docker context and run `down` again.

| Source in `upstream/cmd/winkube-worker` | Responsibility |
|---|---|
| `main.go` | Select a backend, start the server and maintain the heartbeat. |
| `worker.go` | Register the Node, reconcile Pod state and check HTTP readiness. |
| `runtime.go` | Define the backend contract in terms of Pod UIDs and instances. |
| `docker.go` | Use Docker Engine API v1.47 over a local Windows named pipe. |
| `streams.go` | Handle container logs and Kubernetes port forwarding over mutual TLS. |

The adapter publishes each container's TCP port 80 to a separate ephemeral loopback port. A successful HTTP HEAD response on that endpoint is required for readiness. It restricts each instance to 128 MiB, one CPU and 128 processes. The worker advertises eight Pod slots as a lab scheduling budget. There is no Pod IP network or Service routing. The default projected service account mount is omitted. Use only the documented stock Nginx example.

### Runtime integration

Implement `Runtime` to add another provider. Keep the cluster identity local to the adapter. Return only owned instances keyed by Pod UID. Preserve the attempt count across discovery, provide a stable instance ID and stream only that instance's output and HTTP traffic. Register the provider in the worker factory and expose it through the Rust backend selection. Add a lifecycle contract test and the same live Deployment test for the new provider.

## One-use worker

The control plane starts without a worker. The native integration suite uses a synthetic node to check scheduling. It cannot establish container execution.

The explicit `hello` command starts a one-use worker in the client process. It checks the Linux image digest using the selected CLI. It registers a tainted Node with one Pod slot. It submits a Pod with a matching selector and toleration. After the Kubernetes scheduler assigns the Pod, the worker checks the UID and the allowed spec. The engine command is fixed. It cannot take a host mount or a command from the manifest.

The worker captures engine output and reads the actual exit code and timestamps from container inspection. It sends the result to the Pod status subresource. It removes the temporary resources on success and on normal error paths. An abrupt client or engine failure can interrupt cleanup. This command has no kubelet log endpoint.

## Named clusters

Each named profile stores its own TOML configuration and credentials. Its API port selects the first of three consecutive loopback ports. The background supervisor loads the same profile from its explicit state path. A Windows Job Object limits aggregate commit memory and CPU rate when requested. External engines stay outside that job.

## Installation boundary

The setup executable carries the offline ZIP as a trailer. The Rust bootstrapper extracts it to a unique file. Windows PowerShell checks the embedded digest and stages the contents. The installer keeps one prior version under the installation root. Only the default installation changes the current user's PATH. The state directory stays outside this tree.

On first start from an installed folder, winKube can create a default client configuration. It references keys in the private state directory. It does not overwrite an existing config or change a user-selected KUBECONFIG.
