# Update files in a running Pod

Use a projected volume to combine a ConfigMap, a Secret and Pod metadata in one read-only directory. This example requires the Docker worker. Use an empty namespace or check that the example names are free.

## Mount a directory

Create the input and the Pod.

```powershell
kubectl create configmap greeting --from-literal=text=hello
kubectl apply -f docs/examples/projection.yaml
kubectl wait pod/reader --for=condition=Ready --timeout=120s
kubectl exec reader -- cat /settings/message
kubectl exec reader -- cat /settings/pod/name
```

The first file contains `hello`. The second contains `reader`. The optional Secret can be absent.

## Change the input

```powershell
kubectl patch configmap greeting --type merge -p '{"data":{"text":"updated"}}'
kubectl exec reader -- cat /settings/message
```

The worker checks mounted sources on its one-minute sync cycle. It can check sooner when Pod metadata changes. Repeat the read after the next refresh. The new file contains `updated`. The container keeps running.

Reopen the file to read a new generation. A process that keeps the original file open can still read the previous data. Environment variables and `subPath` mounts keep their original values for that container attempt.

## Remove the example

```powershell
kubectl delete pod reader
kubectl delete configmap greeting
```

## Volume behavior

| Source | Behavior |
|---|---|
| ConfigMap and Secret | Mount the entire object or select keys with `items`. Use relative paths. Item modes take precedence over `defaultMode`. Binary data stays intact. |
| Downward API | Mount Pod name, namespace, UID, labels or annotations. Select a container by name to mount CPU and memory requests or limits. |
| Projected | Combine the file sources above. A later source replaces an earlier value at the same path. An optional missing key contributes no file. |
| `emptyDir` | Share temporary files across members and retries. Use `medium: Memory` for tmpfs. A specified memory size limit cannot exceed the available Pod or node memory budget. Disk size quotas are unsupported. |
| Image | Mount a Linux amd64 image read-only. Use Docker Engine API v1.48 or later with an image store that supports image mounts. The image pull policy applies when the sandbox resolves the reference. |
| Persistent claim | Use the [local storage class](pods.md) for data that must survive Pod replacement. An existing claim subpath must already exist. |

If a required input is unavailable, an initial mount waits for it. During a refresh, a failed source read leaves the last published files in place. Check `kubectl describe pod reader` for a `FailedMount` event.

The Docker worker supports `fsGroup` on file projections and scratch volumes. Persistent ownership changes, SELinux labels and host directory mounts remain unsupported. The worker omits the automatically injected API credential volume. Explicit ServiceAccount tokens, trust bundles and Pod certificates are unsupported. Check [external CRI limits](external-cri.md#supported-features) before using a different runtime.
