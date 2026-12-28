# Linux containers on Windows

This is a historical study of runtime options from December 2026. The project selected a [native Windows control plane](../ARCHITECTURE.md) and a separate [worker runtime interface](runtime.md). Use the [quick start](quick-start.md) for current installation instructions.

The [original study](https://github.com/JoelShajan/winKube/blob/v0.9.2/docs/feasibility.md) includes the early prototypes, estimates and proposed tests. Its conclusions about compatibility were based on public source and published measurements. The project has no measured Linux performance parity result.

## 1. What already runs on Windows

“Native” can mean a Windows client, instructions running directly on the CPU, a Windows process serving the Linux ABI, or a workload sharing the Windows kernel's container isolation. These properties are independent. A VM can execute most instructions directly. A Windows process that loads a Linux binary still needs something to supply Linux kernel behavior.

| Approach | Where Linux runs | What a learner gets |
|---|---|---|
| [Upstream Windows nodes](https://kubernetes.io/docs/concepts/windows/intro/) and [Windows containerd](https://learn.microsoft.com/en-us/virtualization/windowscontainers/deploy-containers/containerd) | On separate Linux nodes. The supported control plane runs on Linux. Windows Server 2022/2025 workers run process-isolated Windows containers. | A real mixed-OS cluster. Windows 11 is not an upstream Windows worker platform. |
| [Docker Desktop](https://docs.docker.com/desktop/use-desktop/kubernetes/) | [WSL 2 or Hyper-V Linux VM](https://docs.docker.com/desktop/features/vmm/) in Linux container mode. | Built-in cluster using kubeadm or kind, Windows kubectl included. |
| [Rancher Desktop](https://docs.rancherdesktop.io/getting-started/installation/) | [K3s](https://docs.rancherdesktop.io/blog/history-of-rancher-desktop/) with WSL on Windows. | Closest conventional desktop comparison for a single-node product. |
| [minikube](https://minikube.sigs.k8s.io/docs/drivers/) and [kind](https://kind.sigs.k8s.io/docs/user/quick-start/) | A VM such as Hyper-V, or Linux nodes running as containers on an existing Linux container engine. | Simple cluster creation once the driver or engine works. |
| [Microsoft WSL containers](https://learn.microsoft.com/en-us/windows/wsl/wsl-container) | The WSL Linux environment. WSL package 2.9.3+ includes a container CLI and Windows API. | With prerequisites in place, `wslc run --rm alpine uname -a` runs Linux directly from PowerShell. This alone does not provision Kubernetes. |
| [AKS Edge Essentials](https://learn.microsoft.com/en-us/azure/aks/aksarc/aks-edge-concept-clusters-nodes) | Linux node VM on a Windows host, optional Windows node. | A managed edge deployment model, with more host setup. |
| [Elfo](https://github.com/erycson/Elfo/tree/28796da2681ebaafc001c43039622e313120afdb) | A Rust loader maps Linux x86-64 executables into Windows processes and translates calls. No WSL or hypervisor required. | Docker-style image execution and Compose. Partial Linux support, no privileged networking, trusted workloads only. |
| [GVX](https://github.com/gfire-sigs/gvx/tree/1e186b77fe9e4375ffefc3c534677858f70864b8) | A gVisor-derived kernel in user space. Windows WHPX uses hardware virtualization without booting a Linux guest kernel. Windows systrap runs without a hypervisor. | A documented K3s workflow. The no-hypervisor path is for trusted code only. |
| [GVX Desktop](https://github.com/ironpark/gvx-desktop/tree/fc7e4465c43d05ae7bc28e43bf29422ad044885b) | Embeds the GVX approach. Its Windows installation instructions require Windows Hypervisor Platform (WHP). | Already advertises K3s, Helm, port forwarding and cluster management. Its [version picker](https://github.com/ironpark/gvx-desktop/blob/fc7e4465c43d05ae7bc28e43bf29422ad044885b/internal/recipes/k3s.go) lists 1.37 as the default. |

Microsoft's [WSL comparison](https://learn.microsoft.com/en-us/windows/wsl/compare-versions) explains the change from translation to a Linux kernel in a managed VM for compatibility and filesystem performance. WSL 1 had a significant advantage over an ordinary application, a [kernel driver, Lxcore.sys](https://learn.microsoft.com/en-us/windows/wsl/opensource), which Microsoft did not open-source with WSL. Docker's experimental [LCOW](https://docs.docker.com/engine/deprecated/#linux-containers-on-windows-lcow-experimental) was discontinued. Neither is a reusable route to this design.

**Practical baseline today.** On a WSL-enabled laptop, install Rancher Desktop with Kubernetes enabled, or use Docker Desktop in Linux mode and create a cluster in its Kubernetes view. Verify the selected context with `kubectl config current-context` and the node with `kubectl get nodes -o wide`. A Linux OS entry there describes the node, even when the terminal and client are Windows executables. These are the experiences winKube must improve on.

## 2. How strong is the no-hypervisor evidence?

This review covers GVX revision [1e186b77](https://github.com/gfire-sigs/gvx/commit/1e186b77fe9e4375ffefc3c534677858f70864b8).

* **Windows execution has evidence.** Both the [Windows x64 job](https://github.com/gfire-sigs/gvx/actions/runs/52093356643/job/161077099303) and [Windows ARM64 job](https://github.com/gfire-sigs/gvx/actions/runs/52093356643/job/161077099681) reported a successful K3s step on December 27. The [workflow](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/.github/workflows/e2e-images.yml) schedules Windows systrap and, where available, WHPX. The [backend helper](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/e2e/gates_helpers_test.go) allows prerequisite skips. Job status alone cannot attest to every subtest.
* **The tests go beyond process startup.** The [single-node suite](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/e2e/k3s_e2e_test.go) checks readiness, system pods, a web deployment, DNS, Service routing, host access, logs, exec, forwarding, resource controls, metrics and restart. Much of it uses kubectl inside the sandbox. A Windows client exercising all three streaming operations is a separate acceptance test. The workflow schedules its limited Sonobuoy runs on Linux x64 only.
* **Version risk is real.** The test and [published recipe](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/docs/recipes/kubernetes.md) use `v1.31.4-k3s1`. [Kubernetes 1.31 reached end of life on November 11, 2025](https://kubernetes.io/releases/1.31/). GVX Desktop listing newer images is encouraging. Require a Windows run with a maintained release such as [K3s v1.37.4+k3s1](https://github.com/k3s-io/k3s/releases/tag/v1.37.4%2Bk3s1) before distribution.
* **Tiny compatibility details break whole clusters.** A [netlink reply layout](https://github.com/gfire-sigs/gvx/issues/327) caused kube-proxy to panic. Absent [memory protection files](https://github.com/gfire-sigs/gvx/issues/329) stopped container creation under a newer kubelet. Both reports were on macOS ARM64 and are closed. They illustrate maintenance cost, not current Windows failures. The current [compatibility table](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/docs/compatibility.md) still distinguishes accepting some cgroup writes from enforcing them.
* **Security changes the product.** GVX's [security policy](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/SECURITY.md) and [Windows engine design](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/docs/systrap-windows.md) say Windows systrap lacks kernel-enforced interception of NT system calls. An untrusted program could access host services under the restricted process token. Trust must extend to the node, every image, all init containers, scripts and plugins. A digest pins bytes, it does not establish trust. Never silently fall back from WHPX to systrap. Keep normal endpoint protection enabled.

## 3. System call translation

The [AnyPS5 architecture](https://github.com/floating-thoughts/anyps5/blob/main/docs/dev/ARCHITECTURE.md) preserves same-architecture instructions, converts executable packaging and resolves system-library imports to host implementations. That is an excellent model for avoiding instruction emulation. The boundary shifts for arbitrary Linux images.

An OCI image is a filesystem and launch configuration. It may supply its own dynamic linker and libc, a static binary, or code generated at runtime. Go's [Linux amd64 runtime](https://go.dev/src/runtime/sys_linux_amd64.s) issues system calls directly. Relinking imported functions alone misses these calls. Replacing the image's programs with Windows builds would also change what students are testing.

**The smallest credible architecture** preserves guest programs and intercepts the Linux ABI beneath them. Use native operations for the common cases. Maintain shared Linux state where behavior depends on several calls or processes.

| Layer | Useful host mechanism | Behavior the runtime must own |
|---|---|---|
| Loading and execution | Same-ISA CPU execution, NT memory mappings, trap or rewrite layer | ELF segments, interpreter, initial stack, auxiliary vector, thread-local storage, dynamic code, signal return and Linux error conventions. |
| Processes and memory | Windows processes, threads, shared sections and waits | Fork and exec, file descriptor inheritance, PID namespaces, wait/reap, signal interruption, futex wakeups and overlapping mappings. A successful process launch proves little about shutdown under load. |
| Files and images | Registry client, content store, local disk | [Layer deletions and whiteouts](https://github.com/opencontainers/image-spec/blob/main/layer.md), ownership, case, links, mounts, overlay copy-up, file notifications, procfs and sysfs. Correct atomic replacement matters to projected Secrets. |
| I/O and networking | Winsock, [I/O completion ports](https://learn.microsoft.com/en-us/windows/win32/fileio/i-o-completion-ports), host port bindings | Linux readiness events, descriptor lifetime, per-pod loopback, interfaces, netlink, routing, DNS, virtual IPs, NAT and connection tracking. A completed operation and a readiness event have different semantics. |
| Isolation and accounting | [Job Objects](https://learn.microsoft.com/en-us/windows/win32/procthread/job-objects), [AppContainer](https://learn.microsoft.com/en-us/windows/win32/secauthz/appcontainer-isolation), optionally WHP | [Linux namespaces, capabilities and cgroups](https://github.com/opencontainers/runtime-spec/blob/main/config-linux.md), quotas, OOM behavior, metrics and a defensible boundary between untrusted code and the host. |

For example, a web service can bind a Windows socket through a translator. Kubernetes then needs two replicas to bind the same port independently, sidecars to share each pod's loopback, a client to resolve the Service, and new traffic to stop reaching a deleted replica. Those requirements span the entire node. A faster socket wrapper solves only the first step.

**Compatibility testing.** Parallel work can implement independent calls, generate differential tests against Linux, reproduce failures and maintain image compatibility matrices. The hard cases share state across subsystems and require hardware tests, design review and continued release tracking. For scale, a count of the [pinned GVX Git tree](https://api.github.com/repos/gfire-sigs/gvx/git/trees/1e186b77fe9e4375ffefc3c534677858f70864b8?recursive=1) finds 2,525 Go files under `pkg/sentry/`, 424 under `pkg/tcpip/` and 123 under `e2e/`. These counts include tests and inherited code. GVX got a head start from [gVisor's existing kernel](https://gvisor.dev/docs/architecture_guide/intro/). Reuse is the biggest available reduction in effort.

## 4. Control plane placement

An early proposal used K3s in a Linux compatibility environment. That approach would tie control plane availability to support for Linux system calls. The chosen design runs the upstream components as Windows processes. This lets the API, controllers and scheduler work even when the workload runtime is unavailable.

See [decision 001](../DECISIONS.md) and the [runtime contract](runtime.md) for the implementation. The [original proposal](https://github.com/JoelShajan/winKube/blob/v0.9.2/docs/feasibility.md#4-where-to-put-kubernetes) compares the alternatives.

## 5. Performance evidence

Direct CPU execution makes near-native arithmetic plausible. Interception, data copying, filesystem metadata, process creation and synchronization affect throughput and tail latency. The [gVisor performance guide](https://gvisor.dev/docs/architecture_guide/performance/) explains why the overhead varies by workload.

**Published Elfo results.** [Elfo's author](https://github.com/erycson/Elfo/blob/28796da2681ebaafc001c43039622e313120afdb/README.md#performance) reports medians of five rounds on one Windows 11 i9-13900K PC with one CPU and 2 GiB per container. Database clients ran inside the container. Ratios are calculated from the reported numbers.

| Workload | Elfo | Docker Desktop on WSL 2 | Interpretation |
|---|---:|---:|---|
| Start Alpine and exit | 90 ms | 133 ms | 32% less time |
| CPU hash workload, 1 GB | 3.00 s | 3.21 s | 7% less time |
| Redis SET/s | 175,000 | 124,000 | 41% higher rate |
| PostgreSQL transactions/s | 2,080 | 2,570 | 19% lower rate |
| Create 500 processes | 1.44 s | 0.15 s | 9.6× the time |
| Create 2,000 small files | 0.46 s | 0.03 s | 15.3× the time |

**GVX tells a similar story about tradeoffs.** Its [December 27 CI microbenchmarks](https://github.com/gfire-sigs/gvx/blob/fd02c8aa29575b2f188143dda87215c5aff18845/README.md) for Windows x64 show `getpid` at 0.481 µs on systrap versus 12.7 µs on WHPX. Fork plus exec reverses the result at 5.10 ms versus 1.21 ms. Neither data set measures bare-metal Linux against a Windows K3s application. Elfo numbers cannot be used to forecast GVX. A fast syscall or container launch also says little about cluster readiness.

### How to test a parity claim

1. Use the same physical x64 machine booted into Linux and Windows, with the same CPU budget, RAM limit, SSD, power settings and matching workload and K3s digests. Compare native Linux K3s, WSL 2 K3s, GVX WHPX and GVX systrap. Keep host protections enabled. Record versions, settings, available memory and background load.
2. Separate uncached downloads, cached cold start, warm restart and first successful HTTP request. Measure time to a working DNS-backed Service, idle CPU, peak and idle memory including the VM or supervisor, and disk growth. Test guest volumes separately from Windows bind mounts.
3. Exercise CPU work, a small-file tree, process creation, sustained writes with fsync, Redis, PostgreSQL and HTTP through a Service. Separate pod-to-pod, host-to-pod and port-forward results. Use a separate load generator where possible. Measure throughput at equal error rate, p50/p95/p99 latency and CPU per request. Confirm writes survive restart.
4. Repeat at several concurrency levels with warm-up and at least ten independent runs per case. Publish run counts, dispersion, failures and environments. A proposed definition of near parity is at least 90% of Linux throughput and at most 1.10× Linux p99 latency **for each named workload** under equal resources. Never average a failed category away.
