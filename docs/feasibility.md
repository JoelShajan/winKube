# Should winKube build a Linux runtime for Windows?

> Historical research. The team chose a native Windows control plane for Project A. See [DECISIONS.md](../DECISIONS.md) for the current scope.

Research and decision memo · 27 December 2026 · Windows 11 x64 desktop, Linux x86-64 images, one local node

**Recommendation — stop the clean-room runtime project.** The central technical idea works for a subset of Linux. Two public implementations already cover much of the proposed ground. There is no credible basis for promising general Linux throughput, compatibility and isolation together on Windows with no hypervisor. If being first or meeting all three requirements is essential, stop here.

**A narrower product is worth at most a five-engineer-day experiment.** Reuse GVX to run a complete Linux K3s node. Give learners one Windows command, stock `kubectl.exe`, a disposable cluster and exercises that explain real Kubernetes events. The important experiment is whether a maintained K3s release works reliably on ordinary Windows laptops under those constraints. A wrapper that merely starts K3s already has competition.

This assessment uses public source, release metadata, CI job results and published measurements. I did not install a runtime, execute downloaded binaries, boot a cluster or benchmark the local machine. Cost and acceptance thresholds below are planning judgments.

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

I checked GVX revision [1e186b77](https://github.com/gfire-sigs/gvx/commit/1e186b77fe9e4375ffefc3c534677858f70864b8). The distinction between a README claim and a test result matters here.

* **Windows execution has evidence.** Both the [Windows x64 job](https://github.com/gfire-sigs/gvx/actions/runs/52093356643/job/161077099303) and [Windows ARM64 job](https://github.com/gfire-sigs/gvx/actions/runs/52093356643/job/161077099681) reported a successful K3s step on December 27. The [workflow](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/.github/workflows/e2e-images.yml) schedules Windows systrap and, where available, WHPX. The [backend helper](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/e2e/gates_helpers_test.go) allows prerequisite skips. Job status alone cannot attest to every subtest.
* **The tests go beyond process startup.** The [single-node suite](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/e2e/k3s_e2e_test.go) checks readiness, system pods, a web deployment, DNS, Service routing, host access, logs, exec, forwarding, resource controls, metrics and restart. Much of it uses kubectl inside the sandbox. A Windows client exercising all three streaming operations is a separate acceptance test. The workflow schedules its limited Sonobuoy runs on Linux x64 only.
* **Version risk is real.** The test and [published recipe](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/docs/recipes/kubernetes.md) use `v1.31.4-k3s1`. [Kubernetes 1.31 reached end of life on November 11, 2025](https://kubernetes.io/releases/1.31/). GVX Desktop listing newer images is encouraging. Require a Windows run with a maintained release such as [K3s v1.37.4+k3s1](https://github.com/k3s-io/k3s/releases/tag/v1.37.4%2Bk3s1) before distribution.
* **Tiny compatibility details break whole clusters.** A [netlink reply layout](https://github.com/gfire-sigs/gvx/issues/327) caused kube-proxy to panic. Absent [memory protection files](https://github.com/gfire-sigs/gvx/issues/329) stopped container creation under a newer kubelet. Both reports were on macOS ARM64 and are closed. They illustrate maintenance cost, not current Windows failures. The current [compatibility table](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/docs/compatibility.md) still distinguishes accepting some cgroup writes from enforcing them.
* **Security changes the product.** GVX's [security policy](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/SECURITY.md) and [Windows engine design](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/docs/systrap-windows.md) say Windows systrap lacks kernel-enforced interception of NT system calls. An untrusted program could access host services under the restricted process token. Trust must extend to the node, every image, all init containers, scripts and plugins. A digest pins bytes, it does not establish trust. Never silently fall back from WHPX to systrap. Keep normal endpoint protection enabled.

## 3. What the AnyPS5 model buys us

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

**Why agents help but do not settle feasibility.** Parallel work can implement independent calls, generate differential tests against Linux, reproduce failures and maintain image compatibility matrices. The hard cases share state across subsystems and require hardware tests, design review and continued release tracking. For scale, a count of the [pinned GVX Git tree](https://api.github.com/repos/gfire-sigs/gvx/git/trees/1e186b77fe9e4375ffefc3c534677858f70864b8?recursive=1) finds 2,525 Go files under `pkg/sentry/`, 424 under `pkg/tcpip/` and 123 under `e2e/`. These counts include tests and inherited code. GVX got a head start from [gVisor's existing kernel](https://gvisor.dev/docs/architecture_guide/intro/). Reuse is the biggest available reduction in effort.

## 4. Where to put Kubernetes

**Keep the Linux node together.** The supported Windows client already speaks the Kubernetes API. Run the actual Linux kubelet, runtime and control plane inside one compatibility environment. The computer remains a Windows host. The cluster sees a Linux node.

```text
Windows 11 x64
  winKube.exe   →  version checks, process supervision, local state, lessons
  kubectl.exe   →  TLS on 127.0.0.1:<allocated port>
                            │
  rungvx.exe                │       one sandbox for the whole node
  ┌─────────────────────────▼────────────────────────────────────────┐
  │ K3s API server, SQLite, controllers, scheduler                  │
  │ kubelet → CRI → containerd → runc → Linux application pods       │
  │ CoreDNS, Flannel, kube-proxy using legacy iptables              │
  ├─────────────────────────────────────────────────────────────────┤
  │ GVX Sentry, virtual filesystems, cgroups, network stack         │
  └─────────────────────────────────────────────────────────────────┘
       Windows systrap for trusted labs   OR   WHPX with virtualization
```

The outer runtime pulls the K3s image. The inner containerd pulls the application images. Those are separate caches. Persist the node's `/var/lib/rancher` in a dedicated Linux-style volume. Preserve node identity across stop/start. Expose the API on loopback with certificate validation, and use port forwarding for lessons. Start with the single-node test's Flannel host-gw configuration, legacy iptables, Traefik and ServiceLB disabled. Verify that combination again on the chosen K3s release. See [K3s components](https://docs.k3s.io/cli), [network options](https://docs.k3s.io/installation/network-options/) and [GVX node setup](https://github.com/gfire-sigs/gvx/blob/1e186b77fe9e4375ffefc3c534677858f70864b8/docs/recipes/kubernetes.md).

### Why the other integration points cost more

* **Windows kubelet plus a new CRI plugin.** [Kubelet admission code](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubelet/lifecycle/predicate.go) rejects an explicit Linux Pod OS when its own Go runtime targets Windows. Omitting that field bypasses that particular check, but leaves OS-specific paths, mounts, networking and accounting. [Scheduling](https://kubernetes.io/docs/concepts/windows/user-guide/) and admission are separate. A RuntimeClass cannot supply the missing kernel or control plane.
* **Elfo plus a new node implementation.** This could be a useful low-level research project. It would need pod networking, sandbox lifecycle, resource reporting, probes, volumes, [CRI services](https://kubernetes.io/docs/concepts/containers/cri/) and [streaming](https://kubernetes.io/blog/2024/05/01/cri-streaming-explained/), plus a control plane. Elfo's own limitations include privileged networking. Its Docker-like CLI is insufficient evidence that nested K3s would work.
* **[Virtual Kubelet](https://virtual-kubelet.io/docs/architecture/) or [KWOK](https://kwok.sigs.k8s.io/docs/user/kwok-in-cluster/).** The former lets a provider implement node operations against some other compute service. The latter simulates nodes and pods. Neither by itself runs a Linux application on the laptop. Reimplementing Kubernetes APIs for a tutorial also risks teaching behavior that differs from a real cluster.
* **WSL 2 plus K3s.** Choose this if broad compatibility and low engineering risk outweigh the no-VM constraint. Existing products already do much of it. Running without WSL is the reason to investigate GVX.

### What one command should mean

Proposed user experience only, no installer exists. A signed, self-contained Windows bootstrapper invoked as `winKube.exe up` installs a verified runtime and compatible [Windows kubectl](https://kubernetes.io/docs/tasks/tools/install-kubectl-windows/) per user, pins the K3s image by digest, starts the node and runs an end-to-end readiness check. A package manager could distribute the bootstrapper. A bare command on a fresh PC still needs a distribution channel.

* Preserve the current kubeconfig and context. Register a distinct `winkube` context without overwriting a name collision. Restrict key access to the user. Show `kubectl --context winkube get nodes` and the selected backend. Use a client matching the server minor version.
* WHPX can require enabling a Windows feature, administrator approval and a restart. Report that upfront. A strictly hypervisor-free edition should be limited to a trusted, curated lab with explicit consent. Arbitrary public manifests, downloaded scripts and interactive shells expand the trust boundary. An image allowlist alone cannot contain hostile code.
* Prefer a small first lesson. Deploy two replicas, expose a Service, deliberately break its selector, inspect EndpointSlices, repair it, then delete a pod and watch the Deployment replace it. Explain the live events and provide the matching stock kubectl commands.
* `stop` should release processes and ports but retain data. `reset` should clearly identify the lab state it erases. Uninstall should remove only owned binaries, data and kubeconfig entries. Protect existing Docker, WSL and Kubernetes installations.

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

## 6. What is worth spending?

These are effort ranges for decisions, not external quotes. Assume an experienced Windows and Kubernetes engineer, existing upstream components where stated, and one x64 platform. For an illustrative fully loaded rate of $100/hour, a 40-hour week costs $4,000. Agent compute, hardware, signing, support and future upgrades are additional.

| Scope | Suggested budget | What it buys |
|---|---:|---|
| GVX feasibility check | 3–5 engineer-days, $2,400–$4,000 | A reproducible go/no-go result using stock releases, before writing an installer. |
| Learning preview after a successful check | 4–8 engineer-weeks, $16k–$32k | Roughly 1–2 weeks each for packaging, lifecycle and kubeconfig, lesson and diagnostics, Windows testing and cleanup. Assumes zero major upstream blockers. |
| Independent Linux compatibility layer with broad K3s support | Treat as a multi-engineer-year research program | Even two engineers for a year at 48 working weeks each cost $384k at that rate. This illustrates exposure, with no assurance of completion or parity. I would not fund it for this goal. |

### Five-day stop rule

| Time | Evidence required |
|---|---|
| Day 1 | Verify pinned release provenance. Run a trusted Linux image on a disposable Windows 11 x64 test host with WSL and WHP unavailable. Confirm the active backend. Test WHPX separately if available. No security exclusions. |
| Day 2 | Boot a maintained K3s release and use Windows kubectl over TLS. Require node Ready, healthy CoreDNS, working image pulls, two web replicas and successful DNS and Service access from another pod. |
| Day 3 | Test logs, exec, port-forward, ConfigMap and Secret updates, pod replacement, resource limits, persistent volume recovery and repeated stop/start. Verify a failed setup leaves existing contexts untouched. |
| Day 4 | Compare with an existing desktop setup. Measure starter workloads and repeat ten cached launches. Proposed usability gates are 10/10 successful starts, a usable Service within 120 seconds per cached launch and no orphan processes, listeners or unintended files after uninstall. These are targets, not published results. |
| Day 5 | Repeat on a second ordinary PC. Have a learner complete the broken-Service exercise without manual network or certificate setup. Record all failures. Defer any parity claim until the larger matched Linux benchmark is complete. |

**Stop** if a supported version requires maintaining a private kernel fork, security exclusions are necessary, the trust restriction defeats the learning use case, or existing tools are equally easy for the intended learners. A strict requirement for general untrusted images, zero virtualization and Linux-wide performance parity already fails this investment test.
