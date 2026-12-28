# Test plan for separate Windows hosts

**Status.** Separate-host support remains unverified. The [worker enrollment guide](worker-enrollment.md) describes the experimental commands. Use the same winKube build on both hosts. The loopback test runs independent processes with one Docker engine and cannot establish host-level isolation.

## Test environment

Use an isolated network and disposable test data. Record each Windows build, provider version and machine identity. Keep the administrator kubeconfig on the control-plane machine.

| Host | Role |
|---|---|
| A | Native Windows control plane, private etcd and kubectl |
| B | Windows worker with its own runtime and disk |
| C | Second Windows worker with a separate runtime and disk |

Two PCs suffice for a first test if A also runs one worker. Disconnect only the other worker. A third machine separates control-plane availability from the loss of either worker. Separate VMs can exercise enrollment and routing. Use separate physical hosts for a physical failure test.

## Prerequisites

- Enroll one worker identity per host. Generate its private key on the joining host. Authenticate the control plane and verify the worker name before approving its certificate. Test expiration and revocation. Never copy an administrator key, a signing key or an entire lab directory to a worker.
- Check authenticated [control-plane and node communication](https://kubernetes.io/docs/concepts/architecture/control-plane-node-communication/). Keep etcd and local runtime sockets private. Restrict network access to the designated lab. Check the serving certificate against the endpoint used by the API proxy.
- Require disjoint Pod addresses across hosts and verify the runtime IP allocation policy. Verify routing between those ranges. Distribute Service membership and DNS updates to each host. Restrict runtime inventory and cleanup to the local machine.
- Use an independent heartbeat per host. Report each host's own capacity. Bind local disks to their owner with volume node affinity. Require storage that supports movement and prevents simultaneous writers before testing a stateful failover.

## Acceptance checks

1. Start the control plane on A. Enroll B and C separately. On A, check `kubectl get nodes -o wide`. Match the addresses and capacity to the machines. Verify that each runtime lists only its own assigned containers.
2. Use a Deployment with two replicas and required hostname anti-affinity. Check `kubectl get pods -o wide`. Read logs and run a command through the API on each worker. Test direct traffic in both directions and verify Service DNS and traffic to both endpoints.
3. Test a separate movable Deployment with one replica and enough spare capacity. Drain B. Confirm that C starts a replacement with a new Pod UID. Uncordon B. Verify that a disruption budget can prevent a voluntary eviction.
4. Run the failure test with a stateless workload. Disconnect B without draining it. Record the last [heartbeat](https://kubernetes.io/docs/concepts/architecture/nodes/#node-heartbeats), the Ready condition change, endpoint removal, eviction and replacement readiness on C. Check the actual [toleration settings](https://kubernetes.io/docs/concepts/scheduling-eviction/taint-and-toleration/) before setting timeouts. A network partition can leave the old process running.
5. Reconnect B. Confirm that obsolete containers stop, endpoint membership converges and C's workloads stay intact. Repeat with a worker reboot and a provider restart.
6. Verify that a local claim cannot mount on C as a new empty volume when B is absent. For movable storage, prove that the old writer has lost access before another writer starts.
7. Remove B from the cluster. Verify that its old credential cannot rejoin or read workload data. Remove test resources, temporary credentials and test network rules.

Keep a record of the release digest, node assignments, runtime container IDs and transition times. Report which checks ran on separate hardware. This procedure does not establish control-plane high availability.
