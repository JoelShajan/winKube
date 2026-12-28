# Native CoreDNS experiment

The Docker provider uses the built-in resolver. Stock [CoreDNS 1.15.0](https://github.com/coredns/coredns/releases/tag/v1.15.0) ran as a Windows x64 process with winKube v0.9.4. The test used the official executable unchanged. CoreDNS has its own Kubernetes watches. It can publish records without the worker's runtime ownership check.

## What ran

The [test](../scripts/coredns/test.ps1) creates two disposable winKube profiles. It leaves normal Pod DNS in place. One client Pod sends the same questions explicitly to both destinations.

| Path | Components |
|---|---|
| Built-in | Client Pod → lab DNS helper on port 53 → worker snapshot |
| Candidate | Client Pod → test relay on port 1053 → DNS over TLS → CoreDNS on Windows loopback |
| Loopback control | Windows Python client → DNS over TLS → CoreDNS on Windows loopback |

The [relay](../scripts/coredns/relay.py) only forwards DNS messages. It runs as an unprivileged Linux Pod and connects through `host.docker.internal`. It uses one authenticated TLS session and serializes requests. It receives a short-lived client key for DNS. No Kubernetes credential is needed for forwarding.

The [configuration](../scripts/coredns/identity.ps1) enables the [Kubernetes plugin](https://coredns.io/plugins/kubernetes/) with `pods verified` and requires a [verified TLS client](https://coredns.io/plugins/tls/). A dedicated service account can list and watch Services, EndpointSlices, Pods and namespaces. The test checks that it cannot read Secrets. Its 15-minute token lasts for a test run.

## Results

- Both paths returned the expected Service IPv4 address over UDP and TCP. The client used it to reach the HTTP backend. The checks also covered headless Services, Pod addresses, an ExternalName alias, SRV records and absent names.
- The headless answer lost its address when the backend became unready. It returned after recovery. Both paths stopped returning the deleted Service.
- The client in the second lab could not reach the first lab's relay. Its direct connection to the Windows listener received a TLS client certificate alert.
- After CoreDNS stopped, the relay returned SERVFAIL. The built-in resolver still answered. Restarting CoreDNS restored answers through the same relay.

### Where the answers differ

The test creates a headless Service without a selector and a manual EndpointSlice with the documentation address `192.0.2.10`. It queries DNS only. CoreDNS returned the address. The built-in helper returned NXDOMAIN.

This is valid Kubernetes use for a [Service without a selector](https://kubernetes.io/docs/concepts/services-networking/service/#services-without-selectors). The [winKube network plan](../upstream/cmd/winkube-worker/network.go) intentionally requires an endpoint to match a participating Pod UID and address. The `pods verified` option checks Pod records. It does not impose winKube's ownership rule on headless Service records. A different DNS answer does not establish that the address is reachable.

### Measurements

Each final run used three batches of 100 IPv4 queries per path for the same Service. Each row shows the range of batch medians and 95th percentiles. The [probe](../scripts/coredns/probe.py) alternated the order of the two Pod paths. The warm loopback test ran separately. Only the CoreDNS configuration changed between runs.

| Path | CoreDNS cache | Median (ms) | p95 (ms) |
|---|---|---:|---:|
| Built-in from Pod | Off in candidate | 0.480–0.536 | 0.642–0.866 |
| Relay from Pod | Off | 1.796–2.053 | 2.264–3.904 |
| Windows loopback | Off | 0.319–0.346 | 0.392–0.450 |
| Built-in from Pod | 5 s in candidate | 0.485–0.519 | 0.674–0.708 |
| Relay from Pod | 5 s | 1.794–2.042 | 2.274–2.877 |
| Windows loopback | 5 s | 0.272–0.312 | 0.385–0.437 |

CoreDNS used 39.7–40.0 MiB of working set at sampling time, excluding the relay. Its TCP listener appeared after about 0.6 seconds. The listener check alone cannot confirm that Kubernetes watches are current.

In each run, the client primed both headless answers before the backend failed a readiness probe. After kubectl observed Ready=False, the first poll had no address on both uncached paths. With the five-second cache, the built-in answer was empty on the first poll. The candidate first returned an empty answer 1.44 seconds after polling began. This excludes the time spent waiting for kubectl and starting the probe.

These are observations on one Windows 11 PC with Docker Desktop. They include Python overhead. The relay path includes the Linux bridge and a TLS connection to Windows. An earlier single cached batch had a 47.458 ms relay median that did not recur in the repeated run. Its cause is unknown.

The archive was 22.9 MiB. The executable was 76.0 MiB. The test covered the cluster domain with explicit queries. It did not measure external resolution, search paths through the relay or performance under load.
