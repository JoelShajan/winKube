# Runtime integration

winKube uses a native Windows worker for Pod lifecycle. The control plane runs independently. The supported provider is Docker Desktop with a local named pipe and a Linux x64 engine.

## Boundary

```text
Kubernetes API ← client-go → Windows worker
                                  │
                       CRI v1 runtime and image clients
                                  │
                        in-process gRPC connection
                                  │
                      Docker adapter → local engine
```

The worker uses generated [CRI v1](https://kubernetes.io/docs/concepts/containers/cri/) clients for a subset of the protocol. The [contract package](../upstream/internal/contract/provider.go) connects the two services over an in-memory listener. No external gRPC port is open. The Docker adapter uses a logical sandbox per Pod UID. Its sole container provides the network namespace.

| Owner | Responsibilities |
|---|---|
| Rust launcher | Process supervision, cluster identity and startup checks |
| [Worker](../upstream/cmd/winkube-worker) | Pod translation, restart policy, probes, scheduling status and Kubernetes streaming endpoints |
| [Docker adapter](../upstream/internal/docker) | Image handling, container operations, Docker volumes and loopback port bindings |

The worker calls Version and Status, ImageStatus and PullImage, sandbox run/list/stop/remove, container create/start/list/status/stop/remove and ExecSync. Unused RPCs return Unimplemented. This subset cannot act as a drop-in runtime for an arbitrary kubelet.

The standard CRI stream handoff and log-file contract need more integration for an external runtime. For now the worker uses provider extensions to read logs, execute interactive commands, connect to a TCP port and stage files. The Kubernetes API proxy authenticates to the worker with a separate client certificate.

## Add a provider

1. Supply runtime and image clients through `contract.Provider`. For an external process, use an authenticated local transport with access restricted to the user. Keep the in-process transport private.
2. Return the supported features in `Capabilities()`. The zero value disables optional features. The worker rejects requests for unavailable capabilities before container creation. Check `winkube capabilities` for the bundled adapter.
3. Store the cluster and Pod UID labels on owned objects. Scope inventory queries to that cluster. Preserve attempt numbers across discovery. Remove only owned objects. A container restart must retain Pod storage until sandbox removal.
4. Implement supported stream and staging operations. Keep any provider-specific path or engine handle outside the Pod translator. Never interpret a user mount as a host filesystem path.
5. Register the provider in the worker factory. Add its selection to the launcher. Run the [contract tests](../upstream/cmd/winkube-worker/worker_test.go) with the new provider. Test log delivery, exit status and cleanup on real workloads before release.

A future winELF adapter can implement this boundary. No winELF or containerd backend ships in this version.
