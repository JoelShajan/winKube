# Run workloads

Follow the [quick start](quick-start.md) to connect kubectl to the default cluster with the Docker worker enabled. Use a fresh lab or check that the example names are free. Run these commands from the repository root.

To use the examples without a checkout, save [web.yaml](examples/web.yaml) and [job.yaml](examples/job.yaml) in a local folder. Replace each manifest path below with the path to your copy.

## Deploy an application

[web.yaml](examples/web.yaml) runs one Python container. It serves HTTP on TCP ports 8000 and 9000.

1. Apply the Deployment.

   ```powershell
   kubectl apply -f docs/examples/web.yaml
   kubectl rollout status deployment/wk-web --timeout=5m
   kubectl get pods -l app=wk-web
   ```

2. Check that the Pod shows `1/1` under `READY`.
3. Start port forwarding.

   ```powershell
   kubectl port-forward --address 127.0.0.1 deployment/wk-web 18080:8000 19090:9000
   ```

4. Open [port 18080](http://127.0.0.1:18080/) and [port 19090](http://127.0.0.1:19090/) in a browser. The first page reports port 8000. The second reports port 9000.
5. Press Ctrl+C in PowerShell to stop forwarding.
6. Inspect the application logs.

   ```powershell
   kubectl logs deployment/wk-web --tail=10
   kubectl exec deployment/wk-web -- python --version
   ```

7. Scale the Deployment.

   ```powershell
   kubectl scale deployment/wk-web --replicas=2
   kubectl rollout status deployment/wk-web
   kubectl get pods -l app=wk-web
   ```

8. Delete the Deployment when you finish.

   ```powershell
   kubectl delete -f docs/examples/web.yaml
   ```

Port forwarding connects to one Pod. Start the command again if Kubernetes replaces that Pod. To reach a stable address from another Pod, use a [Service](networking.md).

## Run a Job

[job.yaml](examples/job.yaml) creates a ConfigMap and a Job. The container reads a message from the ConfigMap. It checks that a test token exists and prints only the message.

1. Create a disposable test Secret in the same namespace.

   ```powershell
   $token = [guid]::NewGuid().ToString('N')
   kubectl create secret generic wk-token --from-literal="token=$token"
   Remove-Variable token
   ```

2. Run the Job.

   ```powershell
   kubectl apply -f docs/examples/job.yaml
   kubectl wait --for=condition=complete job/wk-batch --timeout=5m
   kubectl logs job/wk-batch
   ```

3. Look for `Batch input received`. A completed Job leaves the container stopped.
4. Delete the Job and its inputs.

   ```powershell
   kubectl delete -f docs/examples/job.yaml
   kubectl delete secret wk-token
   ```

## Use your own image

Set `spec.template.spec.containers[0].image` in the Deployment or Job. Use a Linux x64 image that the selected engine can run. A tag such as `alpine:3.23` can change. To select an exact image, use the registry's full digest reference in the form `repository@sha256:<digest>`.

| `imagePullPolicy` | When to use it |
|---|---|
| `IfNotPresent` | Reuse a local image. Pull it if the engine cannot find it. |
| `Always` | Ask the registry to resolve the reference each time the container starts. |
| `Never` | Run only a local image. The start fails if the image is missing. |

For a local build, tag the image in the same Docker context as the worker. Set `imagePullPolicy: Never` and use the exact local tag.

### Process settings

- `command` overrides the image entrypoint. `args` supplies the argument list. Use an explicit shell such as `/bin/sh -c` for shell syntax.
- Set a literal environment variable with `env[].value`. Use `valueFrom.configMapKeyRef` or `valueFrom.secretKeyRef` to read a key from the Pod's namespace.
- Replace the Pod after changing an input used as an environment variable. For a Deployment, run `kubectl rollout restart deployment/<name>`.
- Use a Deployment for a process that must keep running. Use a Job for a task that must finish. Set `restartPolicy: Never` on the Job's Pod to let the Job controller handle retries.

### Ports, probes and resources

Declare each TCP port you want to forward. For example, `18080:8000` maps local port 18080 to container port 8000. A batch process can omit ports.

| Setting | Purpose |
|---|---|
| `startupProbe` | Allow time for application initialization before the other probes start. |
| `readinessProbe` | Report when the application can serve requests. A failed readiness check alone does not restart the container. |
| `livenessProbe` | Detect a stalled application. Repeated failures stop the container. The restart policy controls what happens next. |
| `resources.requests` | Tell the scheduler the resources the Pod needs. |
| `resources.limits` | Set the container's CPU and memory limits. For example, `500m` is half a CPU and `128Mi` is 128 MiB. |

Use per-container resource settings. See [resource requests and scheduling](scheduling.md) for init container accounting and examples of Pods waiting for capacity.

After a container fails, the worker delays retries by 10 seconds, then 20 seconds, then 40 seconds. The delay doubles up to five minutes. Ten minutes of successful execution resets the delay.

For a single container with no init steps or declared ports, the Docker adapter can use TCP ports exposed by the image. A network probe can also supply a port. For predictable forwarding, declare the ports explicitly.

### Probe concurrency

By default, up to 16 health checks can run at once across all local nodes. Additional checks wait for a free slot. Use a positive integer to change the limit when you create a cluster.

```powershell
winkube create dev --probe-concurrency 64
```

To change an existing cluster, stop it and edit `cluster.toml`. Put the setting before any section such as `[node]` or `[cri]`. Start the cluster again to apply the change.

```toml
probe_concurrency = 64
```

Remove the setting to restore the default. A higher limit can shorten the queue and increase runtime load. A lower limit can delay readiness results. Set the check interval separately with `periodSeconds` in the Pod manifest.

## Container lifecycle

Use `lifecycle.postStart` for work that can run alongside the image entrypoint. The worker waits for the hook before reporting the container ready. Use an init container when a step must finish before the application starts.

`preStop` runs before a graceful Pod deletion or a worker stop triggered by a failed startup or liveness probe. Its time counts against the termination grace period. A zero grace period skips the hook. A container that has already exited cannot run it. Use handlers that tolerate retries. Do not rely on a hook for forced cleanup, lab shutdown or a host failure.

The following fields belong to a container that has a shell, a writable /tmp directory and an application listening on port 8080.

```yaml
lifecycle:
  postStart:
    exec:
      command: ["sh", "-c", "touch /tmp/started"]
  preStop:
    sleep:
      seconds: 3
readinessProbe:
  httpGet:
    path: /ready
    port: 8080
```

A failed `postStart` stops the attempt. A failed `preStop` allows shutdown to proceed. Check Pod events for `FailedPostStartHook` or `FailedPreStopHook`. The worker omits hook commands and output from these events.

The Docker worker supports exec, sleep and Pod-local HTTP or HTTPS hooks. Network probes support TCP, HTTP, HTTPS and the standard gRPC health service. HTTP actions use HTTP/1.1 and allow named ports. The worker does not follow redirects or accept a custom destination host. HTTPS permits self-signed endpoints and does not verify server identity. gRPC uses a numeric port and plaintext transport. See [external CRI](external-cri.md#supported-features) for provider limits.

An exec probe fails when its timeout expires. Docker can keep the command running inside the container. While that command is still active, the provider reports a failed check instead of starting another copy of the same command. Give the command its own time limit if it can block. A new container attempt has its own execution state.

## Termination messages

With Docker, write a brief exit reason to `/dev/termination-log` or set `terminationMessagePath` to a clean absolute Linux file path outside the container's other mounts. Each attempt receives a fresh file. The worker reads the last 4 KiB, subject to a 12 KiB Pod budget shared across init and application containers. Files larger than 1 MiB are ignored.

Set `terminationMessagePolicy: FallbackToLogsOnError` to use the last 80 log lines, up to 2 KiB, after a failed exit with no file message. Pod status is visible to readers of the Pod. Keep secrets out of these files and logs.

```powershell
kubectl get pod example -o 'jsonpath={.status.containerStatuses[0].state.terminated.message}'
```

## Indexed Jobs and Pod fields

In v0.9.5, an Indexed Job can read its zero-based index from `JOB_COMPLETION_INDEX`. Set `spec.completionMode` to `Indexed` and set `spec.completions` to the number of work items. Kubernetes tracks completed and failed indexes in Job status.

Delete active Jobs that use `backoffLimitPerIndex` before deleting their namespace. If the namespace stays Terminating, check `kubectl get jobs -n <namespace>`. A Job can retain a Pod while it waits for a replacement that the terminating namespace cannot admit. Delete the owning Job when you no longer need it. Leave the tracking finalizer with the Job controller.

Use `env[].valueFrom.fieldRef` to read Pod metadata, a label or annotation key, the node name or the service account name. The worker also accepts `status.hostIP`, `status.hostIPs`, `status.podIP` and `status.podIPs`. Each IP field contains a single IPv4 address. The host address identifies the logical node. The worker obtains the Pod address from its runtime sandbox.

```yaml
env:
  - name: SHARD
    valueFrom:
      fieldRef:
        fieldPath: metadata.labels['batch.kubernetes.io/job-completion-index']
  - name: MEMORY_MIB
    valueFrom:
      resourceFieldRef:
        resource: limits.memory
        divisor: 1Mi
```

`resourceFieldRef` supports CPU and memory requests and limits. An omitted limit uses the node's allocatable value for that field. The environment value does not set a container limit.

Local Docker workers provide environment variables for existing Services in the Pod namespace. Set `spec.enableServiceLinks: false` to omit them. The Kubernetes API Service remains available. Explicit environment values take precedence.

## Configuration and storage

Use `envFrom` for a whole ConfigMap or Secret. A key reference selects one value. Use a namespace-local `kubernetes.io/dockerconfigjson` Secret under `imagePullSecrets` for a private registry. The worker selects the matching registry host. Keep credentials out of manifests and use only test data.

Mount a ConfigMap or Secret as a read-only directory. The worker [refreshes mounted files](volumes.md) while the container runs. Use `items` to select keys and file paths. Environment variables and `subPath` mounts keep their initial values until the container restarts. By default, Kubernetes adds the [ServiceAccount credential](identity.md) to the Pod. Set `automountServiceAccountToken: false` in the Pod spec if the application does not use it.

An ordinary disk-backed `emptyDir` survives a container restart within a running lab. Pod deletion and cluster shutdown remove the volume. Use a [local persistent volume claim](pods.md) to keep files across Pod replacements and lab restarts.

## Compatibility checks

A custom readiness gate must report True before the Pod is Ready. A missing, false or unknown gate keeps the Pod out of ordinary ready Service endpoints. A container with an unknown runtime state cannot complete a Job or advance an init sequence.

The Windows test suite ran Nginx, Apache HTTP Server, Redis, PostgreSQL, MySQL, MongoDB, RabbitMQ, BusyBox, Alpine, Python and Node.js. Each ran through the same Pod translator and CRI adapter. These are smoke tests. They do not establish database durability or full application compatibility.

## Scope

Run `winkube --cluster default capabilities --engine docker` to inspect Docker features. For another provider, see [External CRI](external-cri.md).

- Use [init containers and native sidecars](pods.md#container-lifecycle) for setup and long-running companions. Privileged containers require a dedicated isolation boundary. Both current providers reject them. Use [node storage](volumes.md#use-a-node-directory) for a path on a local Docker node.
- The Docker worker uses Linux x64 images and accepts up to 64 TCP port declarations for forwarding. Custom stop signals and TCP lifecycle hooks are unsupported.
- Use `kubectl logs` for current output. Add `--previous` to read the [last attempt](logging.md) after a container restart in the same Pod.

See [Troubleshooting](troubleshooting.md) if a Pod stays Pending or never becomes ready.
