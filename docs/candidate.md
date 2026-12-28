# Windows release candidate · v0.9.4

[Download v0.9.4](https://github.com/JoelShajan/winKube/releases/tag/v0.9.4) or read the [requirements](quick-start.md#requirements). Use trusted workloads on a single Windows 11 x64 PC. This release includes changes to credential recovery, runtime ownership, network policy and workload status.

## Verify your download

The [Windows workflow](https://github.com/JoelShajan/winKube/actions/runs/52339309138) built [commit 7d156ba](https://github.com/JoelShajan/winKube/commit/7d156ba22639be069f337918f09d115d537f91b8). The [draft workflow](https://github.com/JoelShajan/winKube/actions/runs/52340627302) verified the Windows and Website results for that revision and required a complete checksum manifest.

The binaries are unsigned. Compare the SHA-256 of the file you downloaded with [SHA256SUMS](https://github.com/JoelShajan/winKube/releases/download/v0.9.4/SHA256SUMS). The archive includes build tool versions, input hashes and dependency notices.

| Windows x64 file | SHA-256 |
|---|---|
| Portable ZIP | `29c55e27d151c87b716d52f3c45ed61f19ae4668d77d545445c8c0bc2b13164e` |
| Offline installer | `f10b45714310dcc400813f5314e421b7648b607048f8fc45b0323b53cd675fcb` |
| NuGet tools package | `bfe95a063072f73218ba7513071bc63fad939f4fb8a927c87439b6d6043d4eb3` |

## Local checks

The native tests exercised authentication, scheduler recovery, isolated profiles and protection of the database after a malformed worker session. Reinstalling repaired a missing executable and a changed file. The upgrade test used the published v0.9.3 installer. Recovery fixtures covered 11 interruption points during repair, upgrade and rollback.

The local ZIP passed the [workload suites](../CONTRIBUTING.md#local-verification). The application matrix included Redis, Apache HTTP Server, PostgreSQL, Node.js, RabbitMQ, MySQL and MongoDB. Additional checks exercised two-lab isolation, policy changes and Service DNS. CPU and memory tests each scaled a Deployment from one to three replicas and back.

- A custom readiness gate controlled the Pod's Ready status and its Service endpoint. Container readiness stayed independent.
- A persistent volume retained its data and claim identity after offline certificate renewal.
- Two independent worker processes used one Docker engine. A controlled worker exit stopped Lease renewal. A replacement used new credentials. The old worker could finish its own cleanup after revocation without removing the replacement's workload.
- The external CRI check passed three times on the local package. It used a separate Docker-backed server and two named pipes. It checked both output streams independently and verified the final line against recorded order.

All 11 files in the downloaded ZIP matched the NuGet tools package. The installer contained the same ZIP. The hosted Rust launcher differed from the local build. Both passed the installer, worker recovery, CRI, Pod storage and policy tests. A fresh download of the public ZIP passed worker enrollment and Pod storage checks.

## Control plane exercise

The [bounded exercise](preview-review.md#repeatable-control-plane-exercise) used a locally built v0.9.4 ZIP with 250 synthetic Nodes. Other tests ran on the same PC. The four processes used 445 MiB at baseline and 541.6 MiB at the highest sample. They averaged 0.295 CPU cores.

| Operation | Samples | Median (ms) | 95th percentile (ms) |
|---|---:|---:|---:|
| List Nodes | 117 | 16.37 | 41.44 |
| Update Node status | 1,872 | 10.40 | 30.38 |
| Create a ConfigMap | 117 | 10.48 | 36.54 |
| Read a ConfigMap | 117 | 5.11 | 14.98 |
| Delete a ConfigMap | 117 | 11.30 | 27.72 |

The load ran for 120.33 seconds with a shared limit of 25 requests per second. Restart and verification of all 250 identities took 6.51 seconds. These measurements cover API metadata on one PC. They cannot establish a worker count limit or performance relative to Linux.

## Known limits

- [Independent hosts](distributed-testing.md), network partitions and storage failover remain unverified. The external CRI fixture does not establish compatibility with containerd or winELF.
- Local certificate replacement is [manual](security.md#renew-local-certificates). Retire and revoke peers first. Worker certificates last 30 days.
- Access checks ran under one Windows account. Separate-account verification, actual disk exhaustion, loss of power during setup and Kubernetes conformance remain open.
- See the [previous report](https://github.com/JoelShajan/winKube/blob/45d50012d5c12bcb356bb02e3bfc06ca06d2a0bc/docs/candidate.md) for the v0.9.3 measurements.
