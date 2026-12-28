# Restrict access to a Pod

Use a [Kubernetes NetworkPolicy](https://kubernetes.io/docs/concepts/services-networking/network-policies/) to select Pods by label and restrict their traffic. A Pod starts with open ingress and egress unless a policy selects it.

## Allow one client

Start a fresh Docker lab and connect kubectl as shown in the [quick start](quick-start.md). Run these commands from the repository root. If you use a portable installation, download [private-web.yaml](examples/private-web.yaml) and [network-policy.yaml](examples/network-policy.yaml) and substitute their paths.

Apply the policy before starting the server. It selects Pods with `app=wk-private` and permits TCP traffic to the port named `http` from clients with `access=approved` in the same namespace.

```powershell
kubectl apply -f docs/examples/network-policy.yaml
kubectl apply -f docs/examples/private-web.yaml
kubectl run wk-client --image=busybox:1.37 --labels=access=approved --command -- sleep 900
kubectl wait pod/wk-private pod/wk-client --for=condition=Ready --timeout=120s
```

When both Pods are ready, allow a few seconds for the Service and policy to take effect. Test the connection.

```powershell
kubectl exec wk-client -- wget -T 3 -qO- http://wk-private/
```

Expect `Policy test passed`. The Service listens on port 80 and sends requests to port 8080 on the server Pod.

## Revoke access

```powershell
kubectl label pod wk-client access=revoked --overwrite
kubectl describe networkpolicy restrict-web
```

Allow a few seconds for the worker to apply the change. Test the Service and the Pod IP separately.

```powershell
kubectl exec wk-client -- wget -T 3 -qO- http://wk-private/
$ip = kubectl get pod wk-private -o jsonpath='{.status.podIP}'
kubectl exec wk-client -- wget -T 3 -qO- "http://${ip}:8080/"
```

Both new requests should fail. The Service may close the connection. A direct request can time out. Restore the label.

```powershell
kubectl label pod wk-client access=approved --overwrite
```

Wait for the change to take effect. Confirm that the page is available again before cleanup.

```powershell
kubectl exec wk-client -- wget -T 3 -qO- http://wk-private/
```

## Remove the example

```powershell
kubectl delete pod wk-client --grace-period=1
kubectl delete -f docs/examples/private-web.yaml
kubectl delete -f docs/examples/network-policy.yaml
```

## How rules combine

- A policy isolates only the directions listed in `policyTypes`. An isolated direction with no matching rules denies new traffic. Matching rules across policies add permissions.
- The source must permit egress and the destination must permit ingress. A Pod selector alone matches peers in the policy's namespace. Put both selectors in the same peer to require a matching namespace and a matching Pod.
- Rules use the destination container port. With a ClusterIP, the relay checks the original source and the selected backend. A named egress port resolves against the destination Pod.
- Default-deny egress also blocks DNS. If needed, allow both UDP and TCP port 53 to the lab resolver. A ports-only rule with no destination selector permits those ports to all destinations.

## Scope

This preview supports IPv4, TCP and UDP, numeric and named ports, inclusive port ranges, label expressions and IPv4 CIDRs with exclusions. Use Pod selectors for named egress ports. SCTP, IPv6 and policy for traffic outside the lab's managed Pod namespaces are unsupported.

The Docker worker needs nftables in its Linux engine. It runs a short-lived helper inside the selected Pod's network namespace. Existing connections may remain active after a rule changes. Test new connections after the policy converges. Pod loopback, health probes and authenticated port forwarding remain available. A Windows loopback NodePort can reach only backends without ingress isolation.

After a namespace restarts, the worker verifies the current network identity before reusing a policy. If the provider fails partway through a plan, the worker attempts to withdraw the affected Service routes. A relay stops accepting new connections when its plan expires after 150 seconds without refresh. DNS can still return the Service name during an outage. Stop all labs with the previous version before upgrading so the old helpers are removed.

Policy rules apply to the whole Pod. Containers within a Pod share a network namespace. Keep untrusted workloads outside the lab. See [security](security.md#network-permissions) for the helper permissions.
