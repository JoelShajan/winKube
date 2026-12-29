# Worker enrollment

**Experimental.** Separate Windows hosts are unverified. The commands require winKube v0.9.3 or later. Use the same full installation on both hosts. Keep the administrator kubeconfig on the control-plane PC. The other PC runs only the worker and its local container runtime.

## Try the single-PC check

Build winKube as described in [Contributing](../CONTRIBUTING.md). Start a local Docker Desktop Linux engine. Run the check in PowerShell 7.3 or later.

```powershell
./scripts/test-join.ps1 -Bin target/native
```

The check uses private test directories, a loopback gateway and a shared Docker bridge. It creates a second worker process and exercises direct traffic, Service DNS and remote command execution. The worker has its own client and server certificates. Add `-Failure` to stop the disposable launcher abruptly. The check waits for Kubernetes to report a lost heartbeat and tests recovery on the same PC. Multi-host recovery remains unverified.

## Prepare the hosts

Choose an isolated private network. The examples use `192.168.50.10` for the control-plane PC and `192.168.50.11` for the worker PC. Replace them with the addresses assigned to your machines. The worker name must start with `wk-`. Use a unique name for each worker.

Select one TCP port above 1023. The gateway listens on this port on the control-plane PC. The worker's HTTPS endpoint uses the same port on the worker PC. Limit inbound access to the designated peers. winKube does not change Windows Firewall or expose the Docker socket. Do not forward these ports to the Internet.

Choose a workload network before trying a second machine. The Docker lab bridge works on one PC. A private external network requires advance configuration. For separate Docker engines, the operator must provide an attachable overlay that matches the lab network identity and address plan. winKube does not configure Docker Swarm or join machines to an overlay. An [external CRI service](external-cri.md) must provide its own Pod network. A successful Node registration alone does not establish connectivity between Pods.

### Docker network requirements

Before starting the control plane, inspect the lab identity and Service range. The following commands use the `training` profile created in the next section.

```powershell
$pki = Join-Path $env:LOCALAPPDATA 'winKubeProfiles/lab-training/pki'
$identity = if (Test-Path "$pki/runtime-owner.pem") { "$pki/runtime-owner.pem" } else { "$pki/ca.crt" }
$owner = (Get-FileHash $identity).Hash.Substring(0,24).ToLowerInvariant()
"Network name: winkube-$owner"
"Network label: io.winkube.cluster=$owner"
Get-Content "$pki/service-cidr"
```

On separate machines, both Docker engines need the same operator-managed attachable overlay with this name and label. Use the [cluster address plan](networking.md#pod-address-pools). Include the slots of every approved worker. A single-PC bridge cannot span engines. Do not remove a running bridge to change its type.

The loopback check reuses the lab bridge and a single address allocator. It bypasses the need for an overlay but uses the real enrollment and TLS paths. Separate-host overlay setup and allocation remain unverified.

## Exchange public files

On the worker PC, generate a key and request. Keep the private directory under `%LOCALAPPDATA%\winKubeWorker-wk-east` on this PC.

```powershell
winkube worker request wk-east --address 192.168.50.11 --out east.request
```

Copy only `east.request` to the control-plane PC. Compare the printed SHA-256 fingerprint through a separate authenticated channel. Never use a hash supplied alongside an untrusted file.

On the control-plane PC, prepare a new lab or stop the selected one. Enter the fingerprint from the worker when prompted.

```powershell
winkube create training
$requestHash = Read-Host 'Verified request SHA-256'
winkube --cluster training worker approve wk-east --address 192.168.50.11 --listen 192.168.50.10:19420 --request east.request --sha256 $requestHash --out east.approval
winkube --cluster training up --engine docker
```

Copy only `east.approval` back to the worker. Check its fingerprint with the control-plane operator through the second channel. The worker verifies that the certificates belong to its local key.

Each worker approval reserves 110 Pod addresses by default. Older approvals use the same default. Pass `--max-pods` to `worker approve` to reserve a different number. A Docker worker can request a lower limit with `worker run --max-pods`. A request above the approved reservation fails. Stop the workers before changing the overlay. A new reservation requires a new approval.

```powershell
$approvalHash = Read-Host 'Verified approval SHA-256'
winkube worker join wk-east --approval east.approval --sha256 $approvalHash
winkube worker run wk-east --engine docker
```

Leave that console open. A worker that uses CRI needs explicit capacity and a local runtime endpoint. Replace the example pipe name and limits with the settings for that PC.

```powershell
winkube worker run wk-east --engine cri --cri-endpoint npipe://./pipe/my-runtime --node-cpu-millis 2000 --node-memory-mib 2048 --max-pods 12
```

A joined worker has its own limit of 16 concurrent probes by default. Pass `--probe-concurrency` to `winkube worker run` to set a positive limit for that process. See [probe concurrency](workloads.md#probe-concurrency).

On the control-plane PC, check node addresses and reported runtime versions. Kubernetes records heartbeats as [Lease objects](https://kubernetes.io/docs/concepts/architecture/leases/#node-heartbeats). The worker uses the upstream renewal controller.

```powershell
winkube --cluster training kubectl get nodes -o wide
winkube --cluster training kubectl get leases -n kube-node-lease
```

## Remove a worker

1. Drain the worker from the control-plane PC. Resolve any disruption budget or local data warning before continuing.
2. On the worker PC, run `winkube worker stop wk-east`. Verify container cleanup. A disconnected worker can still run an old process.
3. On the control-plane PC, delete the old Node and stop the lab. Revoke the old enrollment and start the lab again.

```powershell
winkube --cluster training kubectl delete node wk-east
winkube --cluster training down
winkube --cluster training worker revoke wk-east
winkube --cluster training up --engine docker
```

If shutdown reports incomplete cleanup, keep the entire worker directory. Restore the original runtime endpoint and repeat `winkube worker stop wk-east` on that machine. The saved `worker.cleanup` record permits a local retry even after revocation or expiry. It requires the original credential files. A replacement identity cannot claim the old objects. A worker stopped abruptly before v0.9.4 has no such record.

Remove the retired machine's network access separately. Revocation takes effect when the control plane restarts. It cannot stop processes on a disconnected host.

## Limits

- Worker credentials last 30 days. Use a fresh worker directory and repeat approval to replace a retired identity. Do not move a private key between machines.
- Local persistent volumes stay on the provisioning host. Do not rely on automatic storage failover. Confirm that existing volumes have suitable node affinity before enrolling a peer.
- Joined workers support logs and exec. They do not contribute to the local metrics collector. The coordinator cannot enforce network policy inside another engine. The worker rejects selected Pods when it cannot apply the policy. Use only trusted workloads.
- Stop joined workers before shutting down the control plane. The coordinator owns Service routing and lab DNS for the Docker network.
