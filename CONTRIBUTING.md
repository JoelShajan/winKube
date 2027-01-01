# Contribute to winKube

Use [GitHub issues](https://github.com/JoelShajan/winKube/issues) for reproducible bugs and feature requests. Follow the [security policy](SECURITY.md) for private reports. Remove credentials and personal paths from examples.

Create a topic branch from `main` and open a pull request. The repository owner merges changes. Keep each pull request focused on one behavior. Include a regression test for a bug fix. Explain how to reproduce the result and list checks that you could not run. For a documentation change, check the commands and links you edit.

## Code documentation

Follow the [Kubernetes coding conventions](https://www.kubernetes.dev/docs/guide/coding-convention/) and [Go doc comments](https://go.dev/doc/comment). Describe each Go package once. Start each exported declaration's comment with its name. Explain ownership, cancellation and error behavior where a caller can make a mistake.

In Rust, use `//!` for module purpose and `///` for interface contracts. Document the safety invariant at each unsafe operation. Keep CLI help useful as a command reference. Use inline comments for decisions a reader cannot infer from the code.

## Build on Windows

Use Windows 11 x64 with PowerShell 7. Install stable Rust with the MSVC toolchain, Visual Studio C++ build tools and the Windows SDK. Install Go 1.21 or later with automatic toolchain downloads enabled. The build selects Go 1.26.10.

See the [source guide](docs/source.md) to find the component and tests for a change. [Decision 024](DECISIONS.md#languages) explains the use of both languages.

## Local checks

Run the following commands from the repository root. The first build needs network access. Stop any local instance before the native test.

```powershell
cargo fmt --check
cargo clippy --locked --all-targets -- -D warnings
cargo test --locked
./scripts/build.ps1
cargo test --release --locked --test native -- --ignored --nocapture
./scripts/test-lifecycle.ps1
./scripts/test-profiles.ps1
```

The native test uses temporary cluster state. It checks authentication and Pod scheduling against a temporary Node record. It also checks recovery after the supervisor exits. See [architecture](ARCHITECTURE.md) and [decisions](DECISIONS.md).

The executables are in `target/native`. Run `.\target\native\winkube.exe up` to start a local session.

## Worker checks

Run `test-cri.ps1` and `test-worker-fields.ps1 -IsolationOnly` to check SELinux rejection. The Go tests cover label inheritance, CRI forwarding and loss of the enforcement condition. To verify kernel behavior, use an enforcing Linux runtime that meets the [CRI contract](docs/runtime.md#selinux-enforcement). Check the actual process context in `/proc/self/attr/current` and verify enforcing mode on the Linux node. Record these results separately from the protocol checks.

Run `./scripts/test-worker-fields.ps1 -IsolationOnly -Bin <extracted-folder>` for the focused isolation checks. They use the same disposable two-node profile as the full worker fields suite. The checks cover API rejection, Pod sysctls, node directory sharing and isolation, read-only mounts and Job failure policies with ordinary containers. Run the `hostIsolation` group with the [upstream runner](#upstream-network-checks) for managed hosts files and sysctls.

Run `./scripts/test-hooks.ps1 -Bin <extracted-folder>` with Docker Desktop in Linux mode and PowerShell 7.4 or later. Reserve local ports 19530–19532. The check covers lifecycle hooks, termination messages, HTTPS requests and gRPC health transitions. It also checks sidecar restarts, shutdown order, active deadlines and ephemeral containers. Use the `lifecycle` group with the [upstream runner](#upstream-network-checks) to test these features against Kubernetes.

Run `./scripts/test-worker-fields.ps1 -Bin <extracted-folder>` with PowerShell 7.4 or later and Docker Desktop in Linux mode. The test uses loopback ports 19510–19512. It checks process restrictions, Pod status, field expansion and Indexed Job cleanup in a temporary profile.

Use the Go toolchain from the build script. In `upstream`, run `go test -mod=readonly ./cmd/... ./internal/... ./test/...` and `go vet -mod=readonly ./cmd/... ./internal/... ./test/...`. Check formatting with `gofmt -l cmd internal test`.

Run `./scripts/test-cri.ps1` with the extracted ZIP and Docker Desktop in Linux mode. The script builds a temporary CRI v1 server and uses a disposable profile on ports 19040–19042. It checks separate pipes, the selected handler, real containers and session cleanup. The server stays outside the distribution. See [external CRI](docs/external-cri.md) for the compatibility limits.

Run `./scripts/test-nginx.ps1` on Windows with Docker Desktop in Linux mode. It uses a private profile on ports 18251–18253. It checks rejection of elevated containers, actual container ownership, rollout, HTTP forwarding, logs, scaling, container recovery, cluster restart and cleanup. The fault injection only stops a container whose ID matches the test cluster. Use `-Bin` to test an extracted ZIP. The Windows workflow defines the worker contract checks and the Linux image checks. The combined run requires a Windows host with a Linux engine.

If another build is active, run `./scripts/build.ps1 -OutputName v0.9.2`. Set `$env:WINKUBE_TEST_BIN` to the absolute output directory for the native Rust test and pass `-Bin target/v0.9.2` to the PowerShell tests and package script.

Run `./scripts/test-workloads.ps1 -Matrix` against the extracted ZIP. Add `-DiscardMatrixImages` to remove only newly fetched matrix images after use. It uses a disposable profile on ports 18651–18653. It requires a local Linux x64 Docker engine and downloads several large official images. The script checks the two documented manifests, resource limits, exec, probes, retries, logs and volume lifetimes. Keep production data out of test manifests. See [the worker contract](docs/runtime.md).

## External Linux checks

Use a dedicated cluster from the [Linux worker guide](docs/linux/README.md). Run `./scripts/test-linux.ps1 -Cluster learning -Node wk-b -Restart -Bin <extracted-folder>`. This restarts the control plane, verifies the Node UID and checks kubelet health, API aggregation configuration, DNS, logs and exec. Omit `-Restart` to keep the control plane running. The test creates a private namespace and requests deletion on exit.

## Joined worker checks

Run `./scripts/test-join.ps1 -Bin <extracted-folder> -Failure` in PowerShell 7.3 or later. Reserve ports 19410–19412 and 19420 on loopback. The test starts the standard CLI and independent worker processes. It terminates the test worker launcher, checks heartbeat loss, then checks recovery. A second enrollment with the same name must reject the old key while the replacement stays healthy. This uses a single Docker Desktop Linux engine. Coverage is limited to a single PC.

Run `./scripts/test-control-plane-load.ps1 -Bin <extracted-folder>` on ports 19280–19282 for the [bounded synthetic exercise](docs/preview-review.md#repeatable-control-plane-exercise). Keep these measurements separate from workload capacity.

## Policy release check

Run `./scripts/test-policy.ps1 -Bin <extracted-folder>` with ports 19020–19022 free. Use a Linux x64 engine with nftables and permission for the temporary network helper to use NET_ADMIN in a managed Pod namespace. Check direct and relayed TCP and UDP, namespace and Pod label changes, DNS, NodePort, restart and cleanup. In `upstream`, check the Linux-only filter code with `GOOS=linux GOARCH=amd64 go vet -mod=readonly ./cmd/winkube-netd` in a POSIX shell or set those environment variables in PowerShell.

## Metrics release check

Run `./scripts/test-metrics.ps1 -Bin <extracted-folder>` with ports 19010–19012 free. It checks nine local nodes, authenticated discovery, kubectl top and CPU and memory scaling. The test also checks worker restarts, cleanup in control-plane-only mode and refusal of a profile without enough Pod slots.

## Local multi-node release check

Run `./scripts/test-nodes.ps1 -Bin <extracted-folder>` with ports 18980–18982 free. It checks replica placement, streaming, shared Service routing, node certificate scope and volume exclusion. It stops and restarts a node and checks registration after deleting a Node object.

## Scheduling release check

Run `./scripts/test-scheduling.ps1 -Bin <extracted-folder>` on Windows with the local Linux engine. Keep ports 18960–18962 free. The script creates a one-CPU lab. It checks the [scheduling examples](docs/scheduling.md) against engine capacity and the Kubernetes API. It also tests direct assignment, taints, eviction, affinity, priority preemption and drain. All node changes apply to the temporary lab.

## Resize and preemption checks

Run `test-scheduling.ps1` and `test-cri.ps1` with PowerShell 7.4 and a Linux engine using cgroup v2. These checks use the resize subresource and verify container identity. The scheduling suite also checks direct bindings and extended resource release.

Run the `preemption` group with the [upstream runner](#upstream-network-checks) on ports 19440–19442. The `resize` group uses ports 19460–19462. For resize, place the verified [Linux amd64 test executable](https://dl.k8s.io/v1.37.4/kubernetes-test-linux-amd64.tar.gz) and [Linux kubectl](https://dl.k8s.io/v1.37.4/bin/linux/amd64/kubectl) in a dedicated `linux` subdirectory of the Windows test directory. Keep only `e2e.test` and `kubectl` there.

The Windows test binary uses a [zero quota period](https://github.com/kubernetes/kubernetes/blob/v1.37.4/pkg/kubelet/cm/helpers_unsupported.go). Run the cgroup assertions with the upstream Linux test binary. The runner checks both digests, uses a temporary container and verifies the Windows API server certificate. The control plane and worker stay on Windows.

## Logging release check

Run `./scripts/test-logging.ps1 -Bin <extracted-folder>` on Windows with the local Linux engine. Keep ports 18870–18872 free. The test checks output from a failed container and its replacement. It verifies byte limits, time filters, event delivery, log rotation and cleanup. A disposable Secret checks that diagnostics and API audit metadata exclude its value.

## Workload identity checks

Run `./scripts/test-identity.ps1 -Bin <extracted-folder> -Rotation -Recovery` with a local Linux Docker engine. Keep ports 18851–18853 free. Run this separately from the storage checks. A non-root Pod authenticates to the API. The script checks audience separation, read-only tmpfs mounts and token renewal without a restart. It restarts the disposable worker and checks for a new token in the original container. It verifies invalidation after deletion.

Run the `identity` group with the [upstream runner](#upstream-network-checks). It includes Pod certificate issuance with a test signer and mutual TLS. Keep raw test output private. It can contain short-lived credentials.

## Projection checks

Run `./scripts/test-projections.ps1 -Bin <extracted-folder>` with Docker Desktop in Linux mode. Use ports 18851–18853 and run this separately from the Pod and storage check. The script tests live replacement, a missing required key source, optional deletion, a pinned subpath and memory storage across worker recovery. It also checks for leftover volumes without ownership labels.

The upstream compatibility runner accepts the groups `volumes` and `volumeModes`. Run one group at a time. Follow [the runner setup](#upstream-network-checks). The Linux-only image test constructs file paths on the test runner. Use a Linux runner to check Linux path handling separately. Record the runner OS with each result. Preserve SELinux requirements during testing.

## Pod and storage release check

Run `./scripts/test-pods.ps1 -Bin <extracted-folder>` with a local Linux x64 Docker engine. Keep ports 18851–18853 free. The test runs [the shared storage example](docs/pods.md). It checks node and provisioner permissions, init order and retries, per-container streams, Pod loopback, read-only mounts and recovery. It deletes its own test claims and verifies both reclaim policies.

## Upstream network checks

Use the [Kubernetes v1.37.4 Windows amd64 test archive](https://dl.k8s.io/v1.37.4/kubernetes-test-windows-amd64.tar.gz). Extract the test executables into a private directory. Run `./scripts/compatibility/test.ps1 -Group services -TestBin <test-directory> -Bin <extracted-winKube>` with Docker Desktop in Linux mode. The script checks the upstream binary hashes and creates a temporary three-node profile. Keep ports 19420–19422 free. The selection covers Service and EndpointSlice behavior. It does not run the full conformance suite.

Run the `nodeNetwork` group for DNS, NodePort affinity, node-to-Pod communication and host ports. Run `hostPortConflict` separately on ports 19440–19442. The conflict case waits for a second Pod to stay Pending. The packaged network check also verifies per-node port reuse, loopback bindings and the certificate at the advertised API endpoint. It switches a Service with a host-networked backend from Cluster to Local and back. Two pinned clients check TCP and UDP routing and continued NodePort access.

Run the `apiExtensions` and `apiProxy` groups for changes to control-plane connections. They cover admission and conversion webhooks, the sample extension API server and HTTP verification through the API proxy. Run the [network check](#network-release-check) as well. It verifies the actual response to each HTTP method on both proxy subresources.

Run the admission webhook under concurrent Service creation with the same upstream runner and extracted ZIP. The following command creates 36 unrelated Services when the upstream webhook registers. The check waits for all local relays before shutdown. Reduce the count on hosts with limited engine capacity.

```powershell
./scripts/compatibility/test.ps1 -Group admission -ConcurrentServices 36 -TestBin <test-directory> -Bin <extracted-winKube>
```

For an isolated IP allocation check, download [CNI plugins v1.9.1 for Linux amd64](https://github.com/containernetworking/plugins/releases/download/v1.9.1/cni-plugins-linux-amd64-v1.9.1.tgz). Pass the archive to `./scripts/test-cni-ipam.ps1 -Archive <path>`. The script verifies the [Kubernetes archive digest](https://github.com/kubernetes/kubernetes/blob/v1.37.4/cluster/gce/gci/configure.sh) and uses two temporary containers. It checks concurrent allocation, exhaustion and cleanup with an empty namespace reference. This exercises the host-local plugin in isolation. Full CNI validation requires a compatible runtime and its configured network.

## Network release check

Run `./scripts/test-network.ps1 -Isolation` with the unpacked release using `-Bin`. This requires two available profile ranges starting at 18720 and 18730. The checks cover direct Pod traffic, Service DNS, readiness, balancing, UDP, loopback NodePort, namespace search and relay recovery. The script creates a second lab to check separation. Verify that the Docker networks and helper images are gone after shutdown.

The build compiles `winkube-netd` for Linux x64 alongside the Windows programs. Include the extensionless file in every package. Keep service selection and DNS records in the provider-neutral worker layer.

## Hello World release check

Start a local Linux x64 Docker engine. Run `./scripts/test-hello.ps1` with the packaged Windows binaries before release. This checks the Kubernetes scheduling event and the Docker event history.

Use `./scripts/measure-startup.ps1 -Docker` for a startup comparison. Record the sample sizes and environment when reporting results.

## Website

The [public website](https://joelshajan.github.io/winKube/) runs on GitHub Pages. Open `website/index.html` in a browser for local development. It requires no server. The browser test uses Microsoft Edge and Node.js 18 or later.

```powershell
Push-Location website/tests
npm ci --ignore-scripts
node browser.cjs
Pop-Location
```

The [Website workflow](.github/workflows/site.yml) tests the staged site in Edge. Keep asset paths relative to the project directory. Add each new public file to the staging list. Pull requests run the tests. A successful run on `main` deploys the tested files to Pages.

## Release

The [0.9.x series](ROADMAP.md) uses GitHub prereleases.

Review README.md, ARCHITECTURE.md and DECISIONS.md every cycle. Change a document only when the feature affects it. Check user guides, examples and the website for changed behavior.

1. Update Cargo.toml and Cargo.lock together. Add release notes under `packaging/releases/<version>.md`. Update the packaged guide. Keep the public README and website links on the last verified download until the new release is available.
2. Run `./scripts/package.ps1` after the native build. It verifies the NuGet CLI checksum. It compares each file in the ZIP and NuGet archives with the staged build.
3. Run `./scripts/test-installer-recovery.ps1` and `./scripts/test-installer.ps1`. Keep `build-info.json` with the staged binaries until packaging finishes. The notice generator checks its lock and binary digests against the staged build. Check `target/packages/<version>/SHA256SUMS`. Use the ZIP from this folder for a local installation test.
4. Run the release checks below. Open a pull request from the release branch after the local checks pass. Wait for the repository owner to merge it.
5. Check the version, assets and package visibility after publication. Download the published ZIP, verify its digest and run the Pod and enrollment tests on that copy. Then update the README and website links together.

### Local verification

Run the Rust and Go checks above. Run the image checks in [windows.yml](.github/workflows/windows.yml) with the local Linux engine. Run the Edge checks locally. Use the extracted ZIP for `test-cri.ps1`, `test-policy.ps1`, `test-metrics.ps1`, `test-nodes.ps1`, `test-scheduling.ps1`, `test-logging.ps1`, `test-hello.ps1`, `test-nginx.ps1`, `test-workloads.ps1 -Matrix`, `test-pods.ps1` and `test-network.ps1 -Isolation`.

### GitHub checks and release draft

Wait for the Windows and Website workflows to pass on the release commit on `main`. If a path filter skipped a workflow, run it manually on `main`. Start **Prepare release draft** on main with the successful Windows run ID. The draft workflow checks the latest eligible Windows and Website runs for the same commit and requires an exact checksum manifest. Test the downloaded artifacts locally. Verify the ZIP, installer, NuGet package and SHA256SUMS against the draft before publishing. Package registry publication is a separate operation.

Never replace a published version. If a registry upload fails, inspect the draft release and registry before retrying. The packages are unsigned.
