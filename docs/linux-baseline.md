# Linux Kubernetes reference data

The comparison machine has an AMD Ryzen 5 5600H with six cores, twelve logical processors and about 16 GB of RAM. None of the reviewed bare-metal Linux tests matched that laptop, the Kubernetes release and the winKube readiness check. These results give reference points for different parts of the system. They cannot establish a speed ratio.

## Control plane startup

Böhm and Wirtz measured 25 runs for each distribution. Their host used a Ryzen 7 3700X, 64 GB of RAM and an SSD. Each of the four Ubuntu 20.04 nodes ran in a KVM guest with two vCPUs and 4 GB of RAM. The authors installed the software before timing the lifecycle operations.

| Distribution | Mean time to start the control plane | Mean time to apply the sample Deployment |
|---|---:|---:|
| Kubernetes | 35.86 s | 4.33 s |
| MicroK8s | 32.56 s | 17.76 s |
| K3s | 23.33 s | 15.42 s |

See [*Profiling Lightweight Container Platforms*, Figure 3, ZEUS 2021](https://ceur-ws.org/Vol-2839/paper11.pdf#page=7) for the individual steps. The application used three Nginx replicas. The deployment measurement and control-plane start were separate steps.

On the Ryzen 5 laptop, the [previous winKube v0.6.0 run](startup.md) took 5.551 s for a new control-plane database and averaged 4.112 s for three subsequent starts. With the Docker worker, the results were 4.492 s and 4.151 s. These measurements start with Windows already running and end when the launcher returns. They exclude image pulls, workload startup and the new v0.7.0 network helpers. The Linux study used different software, resources and lifecycle events.

## Physical machines

- A [16 GB Ubuntu laptop with an i7-8565U and SSD](https://faun.pub/environment-for-comparing-several-on-premise-kubernetes-distributions-k3s-kind-kubeadm-a53675a80a00) took about 3.5 minutes to deploy a single-node K3s environment and 2.5 minutes for MicroK8s. These figures include provisioning. They do not measure restarting installed software.
- [Avinton's mini-PC cluster](https://avinton.com/en/blog/2022/05/how-to-run-kubernetes-on-the-edge/) used four-core machines with 4 GB of RAM each. The authors reported roughly 440 MB of idle memory on a K3s or k0s worker and 700 MB on a MicroK8s worker. The test had separate control-plane and worker machines.
- [Spiderpool's bare-metal networking tests](https://spidernet-io.github.io/spiderpool/dev/concepts/io-performance/) used two 56-core nodes with 125 GiB each and 10 Gbit/s networking. TCP latency to a Pod IP and a ClusterIP was 51.3 and 51.9 microseconds with Calico, or 29.1 and 30.2 microseconds with Cilium. These numbers describe cross-node traffic on server hardware. A winKube Service uses a user-space relay within one lab.

## Resource planning

[The K3s project's resource profile](https://docs.k3s.io/reference/resource-profiling/) measured a single-node K3s server with a workload on a four-core Ubuntu 22.04 AWS instance with 8 GB of RAM. Its embedded-etcd result was 6% of one CPU core and 1,606 M of memory. This is a sizing reference for that K3s workload. There is no comparable winKube measurement of total memory including the container engine.

All Linux measurements above come from published sources. No local Linux runtime was benchmarked for this comparison.
