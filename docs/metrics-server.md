# Native Windows Metrics Server experiment

Keep the [built-in resource metrics API](metrics.md). The official [Metrics Server v0.9.2 Windows x64 binary](https://github.com/kubernetes-sigs/metrics-server/releases/tag/v0.9.2) worked with the winKube v0.9.4 control plane and the standard kubectl client. Replacing the current collector would remove the v1 API and change how idle logical nodes appear. See [decision 043](../DECISIONS.md#metrics-choice).

## Test design

The [baseline](../scripts/test-metrics.ps1) and the [experiment](../scripts/metrics-server/test.ps1) each created nine local nodes in a disposable profile. One Windows 11 x64 PC ran both tests with Docker Desktop in Linux container mode.

The worker normally reads cumulative CPU and memory counters from CRI. It calculates usage and serves the aggregated metrics API. The upstream binary instead [scrapes a kubelet endpoint](https://github.com/kubernetes-sigs/metrics-server/blob/v0.9.2/pkg/scraper/client/resource/client.go). The released worker has no such endpoint.

The [test adapter](../upstream/test/metricsbridge) uses the existing Docker provider's CRI clients. It matches the Pod UID, node assignment and running container ID before exporting raw counters. It listens on nine loopback addresses. Each serves `/metrics/resource` over TLS. The adapter never reads the built-in metrics API.

The test removes the v1 registration and points the v1beta1 APIService at the candidate in this profile only. It uses a fresh kubectl discovery cache. It also queries the candidate directly to check which versions it supports. The built-in collector still runs in the background. Stopping the candidate makes the aggregated metrics call fail while the control plane stays ready.

## Findings

| Check | Built-in | Metrics Server v0.9.2 with adapter |
|---|---|---|
| Resource API discovery | v1 and v1beta1 | v1beta1 only |
| One active node, eight idle | Nine NodeMetrics objects | One NodeMetrics object. The other eight showed `<unknown>` in kubectl top. |
| Pod and container metrics | Passed | Passed |
| Namespace and label filtering | Passed | Passed |
| Unauthorized metrics request | Denied | Denied |
| CPU and memory HPA | Each scaled 1 → 3 → 1 | Each scaled 1 → 3 → 1 |

An idle winKube node has zero application usage. This avoids counting the same host or VM overhead for every logical node. The [upstream decoder](https://github.com/kubernetes-sigs/metrics-server/blob/v0.9.2/pkg/scraper/client/resource/decode.go) omits a node when either its cumulative CPU counter or its working set is zero.

We confirmed both raw counters were zero on node 9. A Pod with two containers made that node appear in the API. Both containers appeared in `kubectl top pod pair --containers`. The node disappeared from resource metrics after the Pod was removed. It remained registered in Kubernetes.

The [API installer](https://github.com/kubernetes-sigs/metrics-server/blob/v0.9.2/pkg/api/install.go) registers only v1beta1. The bundled kubectl can use that version. A client requesting `/apis/metrics.k8s.io/v1/nodes` received a missing-resource error. Both tested autoscalers continued to use the upstream controller manager.

### Cost and limits

The Windows executable was 83.5 MiB. Its sampled working set was 47–48 MiB. The separate test adapter used about 30–31 MiB. With a 10-second scrape interval, the first Pod sample appeared about 12 seconds after starting Metrics Server. This measures the candidate with an existing running workload. It excludes adapter startup and the time to start the cluster.

These are observations from a single PC. The adapter duplicates work that a production worker could share. Its memory use is specific to this experiment. There was no throughput comparison. A production adapter would also need to handle counter continuity across Pod removal, incomplete samples and credential rotation. The test sums counters for currently running application containers. A change in membership can reduce that sum.

The candidate uses a 15-minute test service account token, get, list and watch access to Pods and Nodes, and the standard authorization delegation role. The tests check that it cannot read Secrets. The adapter pins access to that token and exits after 12 minutes. The candidate validates the adapter's dedicated serving certificate. The API server authenticates through the lab's existing aggregation credentials. Neither extra process ships in winKube.

## Repeat the comparison

Use PowerShell 7.4 or later with the [Windows build prerequisites](../CONTRIBUTING.md#build-on-windows). Extract the winKube v0.9.4 ZIP into `target/ms-eval/bin`. Use Docker Desktop with the desktop-linux context and registry access for Alpine 3.22. Leave TCP ports 19010–19012, 19360–19362, 19365 and 19366 available on loopback.

Run these commands from the repository root. The executable digest is pinned in the script as well.

```powershell
$dir = (Resolve-Path target/ms-eval).Path
$exe = "$dir/metrics-server-windows-amd64.exe"
$url = 'https://github.com/kubernetes-sigs/metrics-server/releases/download/v0.9.2/metrics-server-windows-amd64.exe'
Invoke-WebRequest $url -OutFile $exe
if ((Get-FileHash $exe).Hash -ne 'd22e7e41ba53e10a60141f0a5c59d8de8fb8b717163d6c51961f4970e9342ddc') {
    throw 'Unexpected Metrics Server digest'
}
$env:GOTOOLCHAIN = 'go1.26.10'
$env:CGO_ENABLED = '0'
go -C upstream build -trimpath -mod=readonly -o "$dir/bridge.exe" ./test/metricsbridge
if ($LASTEXITCODE) { throw 'Adapter build failed' }
./scripts/test-metrics.ps1 -Bin "$dir/bin"
./scripts/metrics-server/test.ps1 -Bin "$dir/bin" -MetricsServer $exe -Bridge "$dir/bridge.exe"
```

The scripts stop their own processes and check the disposable Docker resources. The downloaded files, test executable and Alpine image remain available for reuse.
