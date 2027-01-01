# Local test results on Windows

## Control-plane exercise

On one Windows 11 x64 PC, the four native processes in the v0.9.20 release ZIP used a combined working set of 416.2 MiB before the test created any Nodes. The highest sample was 542.3 MiB. The measurement covers only the API server, controller manager, scheduler and etcd.

The [test](../scripts/test-control-plane-load.ps1) used 250 synthetic Node records. In about two minutes, the client sent 1,888 Node status updates and completed 118 ConfigMap create, read and delete cycles. All 250 Node identities survived a restart. The test used no worker. It does not establish a minimum memory requirement or a limit on the number of running Pods.

## Repeatable control-plane exercise

The [control-plane exercise](../scripts/test-control-plane-load.ps1) uses a disposable profile. It limits request frequency and checks Node identities after restart.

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

These tests covered process loss on one host. They did not exercise a network partition or the loss of a physical host.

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
