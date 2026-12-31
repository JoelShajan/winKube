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
| `hostPath` | Share a file or directory on a [local logical node](#use-a-node-directory) until cluster shutdown. |
| Persistent claim | Use the [local storage class](pods.md) for data that must survive Pod replacement. An existing claim subpath must already exist. |

If a required input is unavailable, an initial mount waits for it. During a refresh, a failed source read leaves the last published files in place. Check `kubectl describe pod reader` for a `FailedMount` event.

The Docker worker supports `fsGroup` on file projections and scratch volumes. Persistent ownership changes and physical host mounts remain unsupported. Neither current adapter supports [SELinux volume relabeling](security.md#selinux). See [workload identity](identity.md) for ServiceAccount tokens, trust bundles and Pod certificates. Check [external CRI limits](external-cri.md#supported-features) before using a different runtime.

## Use a node directory

In v0.9.18, each local Docker node has a private Linux filesystem. Use `hostPath` for files that another Pod on the same node needs after the first Pod exits. The path refers to that node. It cannot access a Windows drive, WSL files or the Docker engine filesystem.

**Cluster shutdown removes node files.** Use a [persistent volume claim](pods.md) for data that must survive `winkube down` or a cluster restart. Pods on another node see a separate filesystem. Namespaces do not isolate files on the same node.

Start a local Docker lab and connect kubectl as shown in the [quick start](quick-start.md). Save the following as `node-data.yaml`.

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: node-data
spec:
  nodeSelector:
    kubernetes.io/hostname: winkube-local
  automountServiceAccountToken: false
  containers:
    - name: shell
      image: alpine:3.22
      command: ["sleep", "600"]
      securityContext:
        allowPrivilegeEscalation: false
        capabilities:
          drop: ["ALL"]
      volumeMounts:
        - name: work
          mountPath: /work
  volumes:
    - name: work
      hostPath:
        path: /var/lib/node-data
        type: DirectoryOrCreate
```

Create the Pod and write a file. Replace the Pod and read the same file.

```powershell
kubectl apply -f node-data.yaml
kubectl wait pod/node-data --for=condition=Ready --timeout=90s
kubectl exec node-data -- sh -c 'echo saved > /work/marker'
kubectl delete pod node-data
kubectl apply -f node-data.yaml
kubectl wait pod/node-data --for=condition=Ready --timeout=90s
kubectl exec node-data -- cat /work/marker
kubectl delete pod node-data
```

Expect `saved`. Set `readOnly: true` on a mount that needs only read access.

Use an absolute Linux path below the node root. `Directory` and `File` require an existing object of that type. `DirectoryOrCreate` also creates missing parents. `FileOrCreate` requires its parent directory to exist. An omitted type requires an existing regular file or directory. Symbolic links, device nodes, sockets and nested `subPath` mounts are unsupported.

The worker supplies a managed `/etc/hosts` file to ordinary Pods. An explicit mount at that path takes precedence. Host-network Pods use the node file by default.
