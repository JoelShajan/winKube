# Logs and events

Use the [quick start](quick-start.md) to connect kubectl to the default lab. The examples use the default namespace. For a named lab, replace `default` after `--cluster` with the lab name and use its kubeconfig. For a portable installation, run the executables from the extracted folder with the `.\` prefix.

## Find out why a container restarted

```powershell
kubectl get pods
$pod = Read-Host 'Pod name'
kubectl describe pod $pod
kubectl get events --field-selector "involvedObject.name=$pod" --sort-by=.metadata.creationTimestamp
$name = Read-Host 'Container name'
kubectl logs $pod -c $name --previous --tail=50 --timestamps
```

Read the exit code under **Last State**. A `BackOff` event means the worker delayed another attempt. Check the previous output for the reason the program stopped. For an init container, use its name with `-c`.

During a restart, `--previous` follows the last terminated attempt. Once the worker finishes saving that attempt's log, it can serve the saved copy even after the runtime removes the container. A replacement Pod has a different UID and cannot read the old Pod's log through this command.

| Event | Next check |
|---|---|
| `FailedScheduling` | Check node readiness, resource requests and taints. |
| `ErrImageNeverPull` | Check the local image tag or change the pull policy. |
| `FailedMount` | Check referenced files and volume bindings. |
| `Unhealthy` | Check the configured probe and application port. |
| `Killing` | Check the latest probe, Pod deletion or image change. |
| `LogArchiveFailed` | Check local disk space and the worker log. The worker still retries the container. |

Kubernetes can combine repeated events and expire older ones. Event counts can differ from restart counts.

## Read current output

```powershell
kubectl logs $pod -c $name --since=5m --limit-bytes=4096
kubectl logs $pod -c $name --follow --tail=20
```

Press Ctrl+C to stop following. To start at an absolute time, use `--since-time` with an RFC 3339 timestamp in place of `--since`. The byte limit includes any requested timestamps. A response can stop in the middle of a line.

A failed provider read before any matching output returns an error. Docker can interleave stdout and stderr in a different order than the application wrote them. Use one stream when line order matters.

## Check the Windows components

```powershell
winkube --cluster default logs winkube-worker --tail 30
winkube --cluster default logs kube-apiserver --previous --tail 30
```

Component logs stay in the private lab directory. Use `--previous` for the last rotation or previous session. The previous log exists only after a rotation or restart. Worker lifecycle entries contain a Pod UID, container name and zero-based attempt number.

## Collect a diagnostic report

```powershell
winkube --cluster default diagnose
winkube --cluster default diagnose --output report.json
```

The first command prints JSON. The second writes it to a new file. The report includes installed components, log sizes and API readiness. A running API adds node status, Pod counts, restarts and warning counts. A null section means the data was unavailable. The command refuses to overwrite an existing file.

The report omits workload output, names of Pods and namespaces, free-text messages, local paths and credentials. Review the report before sharing it. Raw component and application logs can contain sensitive data.

## Set retention and enable auditing

The default log size is 10 MiB for new clusters. The range is 1 to 256 MiB. Existing profiles keep their saved size.

```powershell
winkube create trace --log-mib 8 --audit
winkube --cluster trace up --engine docker
```

For an existing named lab, stop it before changing `log_mib` or `audit` in `cluster.toml`. Start the lab again to apply the settings.

- Docker keeps up to five files per current container, including the active file. Use `--log-files` on creation or set `log_files` under `[worker]` to change the count. The worker saves up to one file of recent output before retrying a stopped container. Deleting the Pod or stopping the cluster removes this history. A provider or disk failure can prevent recovery.
- The Windows component logs keep one previous file. If rotation fails, the reader drains and discards new output at the limit until rotation succeeds. Check permissions and free space if output stops. The supervisor rotates on restart.
- API auditing is off by default. With `--audit`, the API writes mutation metadata to `audit.log` in the lab directory and keeps one rotated backup. The policy omits request and response bodies and skips streaming commands. User identities, object names and request URLs can still be sensitive.

Stop the example lab with `winkube --cluster trace down`.
