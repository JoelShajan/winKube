# Native control plane

## Process boundary

winKube runs in the background by default under the current Windows account. Each control plane component has its own process. No container runtime participates in startup.

```text
winkube.exe
  ├─ etcd.exe                    TLS client port 12379, peer port 12380
  ├─ kube-apiserver.exe          HTTPS port 16443 → etcd
  ├─ kube-controller-manager.exe → API
  └─ kube-scheduler.exe          → API

kubectl.exe → https://127.0.0.1:16443
```

The supervisor checks the binaries and loopback ports before startup. It opens the cluster directory with an exclusive file lock. On first use it creates credentials in a staging folder. A rename publishes the complete set.

The supervisor places itself in a Windows Job Object before it starts child processes. Children inherit job membership at creation. The job handle stays in the parent until process exit. Windows terminates remaining members when the final handle closes. This covers an abrupt supervisor exit.

The launcher starts etcd and the API server. It checks `/readyz` through the matching kubectl with the local admin configuration. After the API responds, it starts the controllers and scheduler. API readiness only covers the server. The native test checks reconciliation and scheduling separately.

The launcher serializes lifecycle changes with a command lock. The supervisor watches for a stop request and sends Ctrl+Break to each child group in reverse order. After eight seconds it terminates an unresponsive child. If a component exits unexpectedly, the supervisor restarts the whole control plane. It permits three recoveries per minute. A new session rotates the last log. Each component also rotates at about 4 MiB.

## Source map

| File | Responsibility |
|---|---|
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

## Worker boundary

Project A stops at the Kubernetes API. An ordinary cluster has zero registered nodes. A Deployment can create a ReplicaSet and Pods. The scheduler needs a suitable Node before it can bind a Pod.

The integration test inserts a temporary Node object and writes its Ready condition. It checks the Pod binding through the API. This does not test a kubelet or container execution.

A future worker must implement real Pod lifecycle and status. It must handle OS admission, local storage and networking before it can run Linux workloads through winELF. The worker design remains open. See the [upstream OS admission check](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubelet/lifecycle/predicate.go).

## Installation boundary

The setup executable carries the offline ZIP as a trailer. The Rust bootstrapper extracts it to a unique file. Windows PowerShell checks the embedded digest and stages the contents. The installer keeps one prior version under the installation root. Only the default installation changes the current user's PATH. The state directory stays outside this tree.

On first start from an installed folder, winKube can create a default client configuration. It references keys in the private state directory. It does not overwrite an existing config or change a user-selected KUBECONFIG.
