# Windows release candidate · v0.9.3

[Download the release](https://github.com/JoelShajan/winKube/releases/tag/v0.9.3) or read the [quick start](quick-start.md). Use this preview for local development and learning on Windows 11 x64. Separate Windows hosts remain unverified.

## Build identity

The [Windows workflow](https://github.com/JoelShajan/winKube/actions/runs/52320219205) built [commit 5b46187](https://github.com/JoelShajan/winKube/commit/5b46187adefa15b1c18fc166f5c8a15e62c2ad36). The [draft workflow](https://github.com/JoelShajan/winKube/actions/runs/52321246317) packaged those artifacts for release. All downloads are unsigned. Check the file hash against [SHA256SUMS](https://github.com/JoelShajan/winKube/releases/download/v0.9.3/SHA256SUMS).

| Windows x64 file | SHA-256 |
|---|---|
| Portable ZIP | `487845e5a16c749d110dd121feb0dae5dcec101fb322017443299da8b8f95247` |
| Offline installer | `afc85c389869f77d411b85661ae20bbe1794f850a7d4dd4dcd6a7ca18ade922f` |
| NuGet tools package | `14bf10e89a4adfa9fceb5fc53b3c7b1fcd2af212a403efd517699651e6baaba9` |

## What the tests covered

The installer completed a local upgrade from v0.9.2, rollback and removal. The portable ZIP and the tools in the NuGet package matched byte for byte.

Two worker processes ran on one Windows PC. They used separate credentials and one Docker Desktop Linux engine. The [enrollment check](../scripts/test-join.ps1) verified traffic in both directions by Pod IP and Service name. After one launcher exited abruptly, its Node stopped renewing its Lease. Kubernetes reported the Ready condition as Unknown. The surviving worker continued to serve its application. Restart restored the peer's traffic. A retired identity could not authenticate against the replacement's running gateway.

Local regression checks covered scheduling, persistent claims, logs, metrics and autoscaling. Networking, policy and single-container tests used a smaller Python 3.11 slim Bookworm image. The extended database image matrix was omitted to limit disk use. The CRI test used a separate Docker-backed test server. One concurrent CRI run failed. The partial log did not identify the cause. A standalone repeat and a repeat alongside the Nginx suite passed. Direct compatibility with containerd and winELF is unverified.

### Control plane exercise

A local v0.9.3 build processed 250 synthetic Nodes alongside other tests on this PC. Over 121.27 seconds the client issued 1,872 status updates and 117 Node lists. It also created, read and deleted 117 ConfigMaps. The shared request limit was 25 per second.

| Operation | Median (ms) | 95th percentile (ms) |
|---|---:|---:|
| List Nodes | 13.41 | 73.47 |
| Update Node status | 7.44 | 43.24 |
| Create a ConfigMap | 6.71 | 50.11 |
| Read a ConfigMap | 4.40 | 31.29 |
| Delete a ConfigMap | 7.70 | 35.72 |

The four native control-plane processes used 386.6 MiB of combined working set at baseline and 515.3 MiB at the highest sample. They averaged 0.275 CPU cores. Restart and verification of all 250 Node identities took 15.63 seconds. This measures API work on one machine. It cannot establish a worker limit or a performance comparison with Linux.

## Known limits

- Keep the lab under a trusted Windows account. See [Lab security](security.md) for runtime access and credential storage.
- Local certificates last one year. Enrolled worker certificates last 30 days. Automatic renewal is unavailable.
- [Joined workers](worker-enrollment.md) have different storage and networking requirements. The single-PC checks cannot establish recovery from a network partition or physical host loss.
- The [full stress and security review](preview-review.md) remains open. Cross-account testing, interrupted installation, sustained application load and Kubernetes conformance remain outside these results.

See the [previous candidate report](https://github.com/JoelShajan/winKube/blob/24c51189db025a205c002ec01cdd7b3dcbf124f1/docs/candidate.md) for the original v0.9.2 measurements.
