# Run Linux workers with a Windows control plane

Use the v0.9.21 build on Windows 11 x64. The API server, controller manager, scheduler and etcd run on Windows. Each Linux host runs its own kubelet, kube-proxy and CRI runtime. The Windows PC needs the OpenSSH client. Docker Desktop is optional.

This preview uses a fixed set of dedicated IPv4 hosts. The gateway worker must be reachable from Windows over SSH. Keep the worker network private. A gateway outage interrupts access between Windows and all workers. A Windows restart does not stop running Linux containers.

## Prepare two Linux hosts

The [example inventory](inventory.toml) uses Fedora Cloud 45 x86_64. The two machines can be guests on the same PC. Give each machine a separate uplink and an unused interface on the same isolated network. Allow traffic between these two machines on that network. Keep host shares and sensitive data off the workers. Allow outbound HTTPS to the release and container registries. Synchronize the clocks.

| Host | Private address | Pod subnet | Role |
|---|---|---|---|
| wk-a | 10.152.9.2 | 10.244.0.0/24 | Worker and gateway |
| wk-b | 10.152.9.3 | 10.244.1.0/24 | Worker |

Use SSH key authentication with an account that has non-interactive sudo for installation. Verify the host keys directly on each console. The gateway must allow local and remote SSH forwarding on loopback. Keep the server's GatewayPorts setting at no or clientspecified. No incoming Windows port is required.

1. Set each hostname to match the table. Use `hostnamectl set-hostname wk-a` on the first host and `hostnamectl set-hostname wk-b` on the second.
2. Install NetworkManager, Python 3, nftables, curl, tar, container-selinux, conntrack-tools and the standard Fedora SELinux utilities. Keep SELinux enforcing. Disable swap on these dedicated workers. On Fedora with only zram swap, use `sudo systemctl mask --now dev-zram0.swap`. Check `swapon --show` after a reboot.
3. Read the [Fedora preparation script](prepare-fedora.sh). Copy it to each **new** guest. It installs the pinned upstream binaries, configures containerd with systemd cgroups and SELinux, and sets up a CNI bridge and routes. It owns the runtime service and network configuration. Do not use it on an existing cluster.
4. Identify the private interface and uplink with `ip -br addr`. Run the script on both guests. Substitute the correct interface names in that order.

```sh
sudo bash prepare-fedora.sh enp0s8 enp0s3
systemctl is-active winkube-runtime
ip route
cat /etc/ssh/ssh_host_ed25519_key.pub
```

For another Linux runtime, supply the Unix socket of a running CRI v1 service instead. Install the matching Kubernetes v1.37.4 kubelet and kube-proxy in `/usr/local/bin`. Configure the Pod routes, hostPort and CNI on Linux. Use the systemd cgroup driver and a kernel with nftables support. The reference setup uses containerd v2.4.4.

## Create the cluster on Windows

Copy [inventory.toml](inventory.toml) to a private folder. Set `identity` to the absolute path of your Windows SSH private key. Use only the base64 field from each **public host key** in `host_key`. Set the SSH user and address for each host. For NAT, forward a different loopback port to each guest's SSH server and use that address in `ssh`. Keep `address` on the private network.

The example uses API port 19460. Its Service range is `10.152.8.0/24`. The gateway address must match the API certificate. A different API port changes the network plan. The egress port must be free on the gateway's loopback interface.

Privileged Pods are disabled by default. The full Kubernetes conformance suite requires them. **Only on disposable, isolated hosts**, set `isolated_privileged = true` in the inventory before creating the cluster. Anyone with permission to create privileged Pods can take control of those Linux hosts. Use separate profiles for other workloads.

```powershell
winkube create learning --api-port 19460 --workers external --linux-config .\inventory.toml
winkube use learning
winkube node join wk-a
winkube node join wk-b
winkube up
winkube node list
```

Join runs while the control plane is stopped. It sends a separate set of credentials to each machine over SSH. It installs systemd units named `winkube-kubelet` and `winkube-proxy` and starts them. The gateway also receives the bundled Linux network helper. The first connection attempts can fail until the API starts. Wait for both Nodes to report Ready.

## Install cluster DNS

Copy `/etc/containerd/coredns.yaml` from the first guest to your working directory. The preparation script generated this file with the [upstream kubeadm add-on command](https://kubernetes.io/docs/reference/setup-tools/kubeadm/generated/kubeadm_init/kubeadm_init_phase_addon_coredns/). If you prepared the hosts manually, generate it on Linux first.

```sh
kubeadm init phase addon coredns --print-manifest --service-cidr=10.152.8.0/24 --kubernetes-version=v1.37.4 > coredns.yaml
```

Apply it once from Windows.

```powershell
winkube kubectl apply -f .\coredns.yaml
winkube kubectl -n kube-system rollout status deployment/coredns
winkube kubectl get --raw /api/v1/nodes/wk-b/proxy/healthz
winkube kubectl get pods -A -o wide
```

Check the control plane with `winkube status`. Check Linux services with `systemctl status winkube-kubelet winkube-proxy`. Use `winkube kubectl describe node wk-a` to inspect capacity and requests. This configuration does not install a storage provisioner, cloud load balancer or metrics server.

## Restart or retire a node

Run `winkube down` to stop the Windows control plane and SSH relay. Run `winkube up` to reconnect. No new enrollment is necessary. The kubelets continue to manage their existing Pods while disconnected.

Before retiring a worker, drain it and stop its kubelet and proxy on Linux. Resolve any eviction errors. Delete the Node with kubectl. Stop the control plane and run `winkube node revoke wk-b`. This removes the node's client and serving trust at the next startup. It does not erase data on Linux. Retire the gateway last. The cluster needs its enrolled gateway to start.

Use `winkube renew --yes` on a stopped profile to replace the cluster certificates. Rejoin each worker before the next start. The inventory is fixed at creation. Create a separate profile for changes to network addresses, SSH keys or privilege policy.

## Run the upstream conformance suite

Use a fresh, isolated cluster with no application data. Confirm both nodes are Ready and DNS is available. Install [Hydrophone v0.8.0](https://github.com/kubernetes-sigs/hydrophone/releases/tag/v0.8.0) and verify the release checksum. From PowerShell with the example profile, run the full selection.

```powershell
$config = Join-Path $env:LOCALAPPDATA 'winKubeProfiles\lab-learning\pki\admin.conf'
hydrophone --kubeconfig $config --conformance --conformance-image registry.k8s.io/conformance:v1.37.4 --parallel 2 --output-dir .\results
```

Keep the kubeconfig private. Check the exit status, `e2e.log` and `junit_01.xml`. The upstream v1.37.4 selection contains 462 cases. Results apply to the exact build and configuration tested.
