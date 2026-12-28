# Windows release candidate · v0.9.2

[Download the release](https://github.com/JoelShajan/winKube/releases/tag/v0.9.2) or read the [quick start](quick-start.md). This preview targets a single Windows 11 x64 computer. Use it for local development and learning.

## Build identity

The public candidate uses the original [v0.9.2 commit](https://github.com/JoelShajan/winKube/commit/386aca8ffb3f7d6c86c2e267e4b271b4c9d7c5b0). The release files and tag are unchanged. The documentation on the main branch includes the publication review.

| Windows x64 file | SHA-256 |
|---|---|
| Portable ZIP | `543ed26a3a716beeb7be583c02560d6372968c3420b45c29ef8b033e351d04fb` |
| Offline installer | `81288f69b60058920a488812966712a60cee4cc88497222a82deeefacc001de1` |
| NuGet tools package | `a16c31cc8fb9aa8d19a4da7159dbb853c4665b1b0c8832698116909704183f10` |

## Local verification

The [release checks](../CONTRIBUTING.md#release) ran locally on Windows. Hosted builds were paused. The installer completed an upgrade from v0.9.1 and a rollback. The upgrade test preserved the existing lab credentials, policy and Kubernetes objects.

The packaged tests covered native process recovery, Docker workloads, local node placement, Service isolation between labs, policy changes, persistent claims and autoscaling. Both CPU and memory tests scaled a Deployment from one replica to three and back. The downloaded ZIP passed the external CRI and Pod tests again.

The CRI test used a separate server process with different runtime and image pipes. Docker Desktop supplied Linux containers. The test covered a failed provider switch and cleanup after a profile change. Direct compatibility with containerd or winELF remains unverified.

### Control plane load

The test used synthetic Node objects in a disposable lab on one Windows PC. It ran 11 authenticated JSON list requests per checkpoint. Memory is the combined working set of the four control-plane processes. The test ran for 51.3 seconds, excluding startup.

| Node records | Median list time (ms) | Working set (MiB) |
|---:|---:|---:|
| 0 | 7.5 | 442.5 |
| 10 | 5.5 | 483.4 |
| 50 | 7.3 | 524.5 |
| 100 | 9.9 | 533.5 |
| 250 | 16.8 | 546.2 |

At 250 records, the 95th percentile list time was 25.2 ms. The status update pass took 11.68 seconds with a limit of 25 requests per second. Median update latency was 8.2 ms. The 95th percentile was 10.2 ms. Restart and verification of all 250 Node identities took 3.7 seconds. The test ran no worker processes or Pods. These numbers describe one machine and cannot establish a workload capacity limit.

## Known limits

- Use one trusted Windows account. Use a private directory for restored state. The review did not test cross-account access or interrupted installation.
- Lab certificates have a one-year lifetime. Automatic renewal is unavailable. Keep manifests and backups of application data outside the lab.
- Use only trusted Docker contexts. The external CRI client checks pipe ownership. The Docker adapter relies on the local context and Windows pipe permissions.
- If cleanup fails, restore the original runtime and repeat `down` before starting another worker. Keep the session file intact.
- The [full stress and security review](preview-review.md) remains open. Sustained workload tests, separate physical hosts and Kubernetes conformance testing are outside this candidate's verification.
