# Connect Pods with Services and DNS

Start the [default lab with Docker](quick-start.md) and connect kubectl. These examples use the `default` namespace. Check that `web`, `client` and `browser` are free before you start.

## Check network support

Run `winkube capabilities --engine docker` to see the network provider and the available features. The default Docker network supports Service routing, cluster DNS, TCP forwarding and NetworkPolicy. With `--engine cri`, the runtime supplies Pod connectivity. See [external CRI limits](external-cri.md#supported-features).

To pin a network when you create a profile, use `winkube create training --network docker` or add `--network runtime` to the [CRI profile command](external-cri.md#connect-a-worker). Omit the option to select the compatible network automatically. An incompatible pair fails before startup.

## Send a request from a second Pod

```powershell
kubectl create deployment web --image=nginx:alpine --replicas=2 --port=80
kubectl rollout status deployment/web
kubectl expose deployment web --port=8081 --target-port=80
kubectl run client --image=busybox:1.37 --restart=Never --command -- sleep 3600
kubectl wait pod/client --for=condition=Ready --timeout=120s
kubectl exec client -- wget -qO- http://web:8081
```

The client should print the Nginx welcome page. If the first request fails, allow a few seconds for DNS and the Service relay to update. Repeat the last command. The Service maps port 8081 to port 80. A new TCP connection selects a ready endpoint. An existing connection stays with its backend.

```powershell
kubectl get pods -o wide
kubectl get svc web
kubectl get endpointslices -l kubernetes.io/service-name=web
```

Compare the Pod IPs with the EndpointSlice addresses. Run `kubectl scale deployment/web --replicas=3` and check them again. The ClusterIP remains stable. The endpoints can change.

## Use the API proxy

With the example above running, send a request through the API server. This uses your kubectl credentials. You do not need a published port.

```powershell
$pod = kubectl get pods -l app=web -o jsonpath='{.items[0].metadata.name}'
kubectl get --raw "/api/v1/namespaces/default/pods/${pod}:80/proxy/"
kubectl get --raw "/api/v1/namespaces/default/services/web:8081/proxy/"
```

Both requests should return the Nginx page. The first targets one Pod. The second uses a ready Service endpoint. Access requires permission for the corresponding `pods/proxy` or `services/proxy` subresource. Restrict these permissions to trusted clients.

Check `ClusterEgress` in `winkube capabilities --engine docker`. With this feature, the API server can also call Service-backed admission webhooks and CRD conversion webhooks. For a webhook, use a serving certificate valid for `<service>.<namespace>.svc`. Set the CA bundle in its Kubernetes configuration. For an extension API server, check `kubectl get apiservices`.

If a request fails, check Pod readiness and the Service's EndpointSlices. A new route becomes available after the worker applies the network plan. The Docker worker withholds direct proxy access to Pods with isolated ingress. It does not open a route to an arbitrary Windows address.

## Pod hostnames

Set `spec.hostname` and `spec.subdomain` to give a Pod a short name and a fully qualified name in its own hosts file. For example, `member` in subdomain `store` in namespace `default` has the name `member.store.default.svc.cluster.local`. Use a matching headless Service to publish the address for other Pods.

## Choose an address

| From | Address | Use |
|---|---|---|
| Pod in the same namespace | `web:8081` | Normal application traffic |
| Pod in another namespace | `web.default:8081` | Reach a Service in the default namespace |
| Pod in any namespace | `web.default.svc.cluster.local:8081` | Use a fully qualified name |
| Pod in the same lab | Pod IP and port 80 | Reach one instance directly while that IP is valid |
| Windows | `kubectl port-forward service/web 8080:8081` | Open localhost:8080 until Ctrl+C |

Use a headless Service with `clusterIP: None` to discover individual backend addresses. Named ports have SRV records. ExternalName creates a CNAME. ClusterFirst Pods use the namespace search path. With `dnsPolicy: Default`, the Docker provider keeps the runtime resolver.

## Keep ClusterIP traffic on the client node

From v0.9.20, set [`internalTrafficPolicy: Local`](https://kubernetes.io/docs/concepts/services-networking/service-traffic-policy/) on a Service to restrict ClusterIP traffic to eligible backends on the client Pod's node. If the node has no eligible endpoint, the connection fails. The default `Cluster` policy can use backends on other nodes. This setting does not change NodePort selection.

Apply this change to the example Service and check the node assignments.

```powershell
kubectl patch service web --type=merge -p '{"spec":{"internalTrafficPolicy":"Local"}}'
kubectl get pods -o wide
kubectl get endpointslices -l kubernetes.io/service-name=web -o wide
```

Restore the default behavior with `kubectl patch service web --type=merge -p '{"spec":{"internalTrafficPolicy":"Cluster"}}'`.

## Access a NodePort

```powershell
kubectl expose deployment web --name=browser --type=NodePort --port=80
$port = kubectl get service browser -o 'jsonpath={.spec.ports[0].nodePort}'
curl.exe --noproxy "*" --retry 5 --retry-connrefused --fail "http://127.0.0.1:$port/"
```

With the local Docker provider in v0.9.17, Pods can reach the NodePort on each node's internal address. Use `kubectl get nodes -o wide` to find these addresses. From Windows, use loopback as shown above. The request retries while the listener starts. If the port is busy, delete `service/browser` and repeat the commands to request another port. To diagnose a failed connection, run `winkube --cluster default logs winkube-worker`. Pod and ClusterIP addresses are internal to the lab.

## Use a host port

With winKube v0.9.17 and Docker, use `hostPort` to reserve a TCP or UDP port on the node that runs a Pod. For example, save this manifest as `local-web.yaml`. Check that port 8080 is free.

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: local-web
spec:
  nodeSelector:
    kubernetes.io/hostname: winkube-local
  automountServiceAccountToken: false
  containers:
    - name: web
      image: nginx:alpine
      ports:
        - containerPort: 80
          hostPort: 8080
          protocol: TCP
```

```powershell
kubectl apply -f local-web.yaml
kubectl wait pod/local-web --for=condition=Ready --timeout=120s
curl.exe --noproxy "*" --fail http://127.0.0.1:8080/
kubectl delete pod local-web
```

| `hostIP` in the Pod | Access from the lab | Access from Windows |
|---|---|---|
| Omitted or `0.0.0.0` | Assigned node IP and node loopback | Node's Windows loopback address |
| `127.0.0.1` | Loopback inside that node | Node's Windows loopback address |
| Assigned node IP | That node IP only | Use port forwarding |

The first node uses `127.0.0.1` on Windows. The second uses `127.0.0.2`. Labs on the same PC share these Windows addresses. Choose different host ports if you run several labs at once. The scheduler checks the address, port and protocol on each node. A wildcard conflicts with a specific address on the same port and protocol. An external Windows process can also hold a port. Check Pod events if a sandbox fails to start.

## Configure DNS and host aliases

Use `dnsPolicy: None` with `dnsConfig.nameservers` to select a resolver. For cluster DNS with extra search domains or options, keep `ClusterFirst` and add `dnsConfig`. The worker merges duplicate servers and search domains. An explicit option replaces the default with the same name. Check the result with `kubectl exec client -- cat /etc/resolv.conf`.

For a per-Pod hosts entry, add the following fields under `spec`. Use an address that the Pod can reach.

```yaml
hostAliases:
  - ip: "192.0.2.10"
    hostnames: ["example.internal", "example"]
```

The Docker worker mounts the generated file read-only. Check it with `kubectl exec client -- cat /etc/hosts` after creating the Pod with the alias.

## Share a logical node network

Use `hostNetwork: true` for a trusted Pod that needs the network namespace of its assigned local node. The Pod shares the node IP and loopback sockets. Use `dnsPolicy: ClusterFirstWithHostNet` for cluster DNS. The Windows host and the Docker engine keep separate network namespaces. See [network permissions](security.md#network-permissions).

The local worker cannot apply a private NetworkPolicy to a shared node namespace. It rejects a selected host-network Pod. From v0.9.20, a Service can select a host-networked Pod on a local node. The controller-managed EndpointSlice must match the live Pod and Service port. Direct Pod API proxy access still requires a private Pod address.

## Remove the example

```powershell
kubectl delete service web browser --ignore-not-found
kubectl delete deployment web
kubectl delete pod client --grace-period=1
```

Run `winkube --cluster default down` to stop the default lab. This removes the managed runtime resources, including the private bridge, DNS and relay containers. It retains cluster keys and Kubernetes objects. Data in persistent volumes stays in the local engine.

## Limits

- All [local nodes](nodes.md) share one IPv4 network per lab. Containers in a Pod share a Pod IP and can connect over localhost. Use TCP or request/reply UDP. The UDP relay handles one response per datagram. Port forwarding uses TCP.
- The worker accepts EndpointSlice destinations only for live Pods owned by the lab. For a Service without a selector, a manual EndpointSlice can supply a single IPv4 address per endpoint without a target reference. Each address must identify a unique running local Pod in the same namespace. External destinations and external load balancers are unsupported.
- A Service relay terminates the client connection. Backends see the relay's source address. ClientIP affinity uses a stable hash while the endpoint set is unchanged.
- By default, Pods can contact each other across namespaces. Use [NetworkPolicy](network-policy.md) for IPv4 ingress and egress restrictions. Use separate labs for network separation. Do not run hostile code.
- The Docker worker imports the bundled Linux x64 `winkube-netd` helper. Expect a DNS helper, a namespace helper per local node and a small relay per ClusterIP. NodePorts add a Windows loopback frontend. Each Pod has a sandbox holder. The control plane remains on Windows.
- The API Service requires valid client credentials. Use the Pod's [ServiceAccount](identity.md) for in-cluster requests. Do not put your administrator kubeconfig into a workload.

## Cluster address ranges

New labs use a separate Service range based on their API port. The bridge must not overlap another Docker network or an important VPN route. If it does, create a profile with a different API port. An existing v0.6.0 lab retains 10.96.0.0/12. Start one older networked lab at a time. Stop the old version before upgrading.

See the [Kubernetes Service guide](https://kubernetes.io/docs/concepts/services-networking/service/) and [DNS record reference](https://kubernetes.io/docs/concepts/services-networking/dns-pod-service/) for the upstream model.

## Pod address pools

The Service range stays fixed when a cluster restarts. Before starting a Docker worker, winKube checks the proposed bridge against the Service ranges saved in the same profile directory. This check includes stopped profiles. The Docker provider reserves Pod addresses for local nodes and approved peers. Each local node also needs an address for its network namespace. Two local nodes at the default limit require 220 Pod slots and two node addresses.

For a saved /24 Service range, the next /24 holds the gateway at .1, DNS at .2 and the NodePort frontend at .3. Together these form the original /23. A reservation that fits the existing .128/25 pool keeps that layout. Larger reservations use a separate block. The provider rounds up to a power of two with room for a reserved address. It uses the start of the opposite half of the smallest enclosing network that fits both the original /23 and the new pool.

| Example Service range | Pod slots | Docker subnet | Pod IP range |
|---|---:|---|---|
| `10.128.0.0/24` | 110 | `10.128.0.0/23` | `10.128.1.128/25` |
| `10.128.0.0/24` | 220 | `10.128.0.0/22` | `10.128.2.0/24` |
| `10.128.2.0/24` | 330 | `10.128.0.0/22` | `10.128.0.0/23` |

A completed Pod releases its network address after the runtime confirms that its containers have exited. You can read the container logs while the Pod and its exited containers are present.

If a larger bridge would overlap a saved profile, the provider can assign local Pods fixed addresses outside Docker's [automatic pool](https://docs.docker.com/reference/cli/docker/network/connect/#network-implications-of-stopping-pausing-or-restarting-containers). It excludes the Service range, network and broadcast addresses, gateway, DNS and NodePort. Joined workers use the automatic pool.

For example, five local nodes at 110 slots each need 550 Pod addresses and five node addresses. A /22 bridge can supply 511 addresses through a /23 automatic pool and the remaining 44 from the space beside the helpers. Each fixed address uses a sandbox holder until the Pod finishes. The bridges remain separate.

If the reservation still cannot fit, use a new profile with automatic port selection or reduce `--max-pods`. An existing bridge must match the planned addresses and ownership. Use `winkube down` before resizing. A legacy cluster with the original `10.96.0.0/12` Service range cannot expand its Pod pool.
