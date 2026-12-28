# Stress and security review

Run the full review at the end of 0.9.x. The [v0.9.2 report](https://github.com/JoelShajan/winKube/blob/24c51189db025a205c002ec01cdd7b3dcbf124f1/docs/candidate.md) records the smaller set of checks for the first public candidate. Keep sensitive findings private. This review has no separate version. Use the same signed-off commit and checksums for testing and publication. If a finding requires changes, issue a patch, retest the affected components and repeat the release checks. The repository owner decides when to release 1.0.0.

## Test setup

Use isolated test accounts, lab credentials and disposable data. Document the host specifications, provider versions and configuration. Record a baseline before each run. Agree on resource budgets and stop conditions before increasing load. Keep user profiles and unrelated containers outside the tests. Exercise mock dependencies before running on designated test hosts.

Assign separate reviewers to each trust boundary. Give an independent review agent the task of challenging each design assumption against the source, fixtures and test results. Use controlled negative tests for invalid input and missing permissions. Do not use production credentials or target third-party systems.

## Coverage

| Component | Load and recovery | Security and integrity |
|---|---|---|
| Installer, CLI and updates | Concurrent commands, interrupted upgrades, rollback and disk exhaustion | Check package digests, file permissions, path handling and preservation of existing data. |
| Windows supervisor and PKI | Child exits, slow startup, restarts and partial cleanup | Verify local account isolation, credential scope and certificate renewal. |
| API server, etcd and controllers | Synthetic Nodes, object churn, watches, stale clients and recovery from backup | Verify authentication, RBAC, admission, audit output and access boundaries between labs. |
| Scheduler and worker | Bursts of Pods, init failures, repeated evictions, worker restarts and slow providers | Check assignment scope, privilege restrictions, stream targets and runtime ownership. |
| Runtime adapters and winELF when available | Mock timeouts, invalid responses, incomplete inventory and resource pressure | Verify capability checks, handle validation, mount isolation and cleanup after faults. |
| Networking and storage | DNS load, endpoint churn, partitions, claim movement and provider restarts | Check policy enforcement, cross-lab isolation, claim identity and protection against concurrent writers. |
| Logs, metrics and autoscaling | Large streams, missing samples, resets and rapid load changes | Verify redaction, retention limits, metrics permissions and isolation between namespaces. |
| Distributed nodes | Follow the [separate-host plan](distributed-testing.md). | Review enrollment, revocation and access after a worker leaves. |
| Website and distribution | Rehearse a clean install using the published instructions. | Check repository history, public assets, release metadata, package visibility and dependency notices. |

## Evidence for the decision

Record latency distributions, throughput, CPU time, memory, open handles, failures, recovery times and remaining resources. Separate mock results from workloads on real hosts. Include repeated runs and a sustained run. Document each finding with its impact, reproduction in an isolated fixture, fix and regression check. Stop publication for unresolved privilege escalation, credential exposure or data loss.

Prepare a sanitized report with the exact candidate digest and known limitations. Remove all fixtures and verify the baseline inventory. Obtain the owner's decision before the stable release.

## Repeatable control-plane exercise

Run `./scripts/test-control-plane-load.ps1 -Bin target/native` with PowerShell 7.3 or later. The script creates a disposable profile and paces requests. It verifies Node identities after restart and removes the lab. Use the script parameters to select a smaller run on constrained hosts.

On one Windows PC, the original v0.9.2 build completed a 120.44-second run with 250 synthetic Nodes. It issued 1,920 status updates, 120 full Node lists, 120 ConfigMap create/read/delete cycles and 120 readiness probes. The shared ceiling was 25 requests per second. The observed rate was 20.9 per second.

| Operation | Median (ms) | 95th percentile (ms) |
|---|---:|---:|
| Node list | 12.35 | 22.64 |
| Node status update | 6.72 | 13.58 |
| ConfigMap create | 6.60 | 11.65 |
| ConfigMap read | 4.13 | 7.53 |

The four control-plane processes used 384.7 MiB of combined working set at baseline and 513.5 MiB at the highest sample. Mean CPU usage was 0.244 cores. Restart and verification of all 250 identities took 5.21 seconds. This run measured Kubernetes metadata on one machine. It did not exercise workers, actual Pods or network partitions.

## Independent worker verification on one host

The development build used two Windows worker processes with independent credentials and one Docker Desktop Linux engine. Both workers registered a Node and a matching Lease. Direct Pod requests and Service DNS requests succeeded in both directions. Killing the joined launcher stopped its worker and Lease renewal. The control plane reported the Node's Ready condition as Unknown. The primary worker still served its Pod. Restart restored the joined worker and Service traffic.

The test then removed the old Node and revoked its enrollment. A replacement registered at the same address with the same name and a new key. The retired identity failed authentication against the running gateway. The replacement's container ID and output stayed unchanged.

These checks cover process isolation. They leave physical loss, a separate runtime per host and network partition recovery open. See [distributed testing](distributed-testing.md). The wider review of certificate rotation, cross-account access and interrupted installation remains open.

## Earlier exploratory measurement

A short control-plane-only run on Windows used the v0.8.3 build with synthetic Node objects. It sampled eleven authenticated JSON LIST requests per checkpoint over loopback. The four native control-plane processes were measured together. Other builds ran on the same machine.

| Synthetic Nodes | Combined working set (MiB) | Median Node LIST (ms) |
|---:|---:|---:|
| 0 | 434.6 | 6.9 |
| 10 | 474.6 | 10.7 |
| 50 | 525.6 | 8.4 |
| 100 | 543.5 | 10.2 |
| 250 | 539.8 | 26.0 |

At 250 records a single status update pass, paced at up to 25 requests per second, took 11.73 seconds. The API remained ready during the 55.3-second measurement period. This run had no workers or Pods. It establishes neither a worker limit nor a sustained throughput guarantee.
