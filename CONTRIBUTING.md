# Build winKube

Use Windows 11 x64 with PowerShell 7. Install stable Rust with the MSVC toolchain, Visual Studio C++ build tools and the Windows SDK. Install Go 1.21 or later with automatic toolchain downloads enabled. The build selects Go 1.26.10.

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

Use the Go toolchain from the build script. In `upstream`, run `go test -mod=readonly ./cmd/... ./internal/...` and `go vet -mod=readonly ./cmd/... ./internal/...`. Check formatting with `gofmt -l cmd internal`.

Run `./scripts/test-nginx.ps1` on Windows with Docker Desktop in Linux mode. It uses a private profile on ports 18251–18253. It checks rejection of elevated containers, actual container ownership, rollout, HTTP forwarding, logs, scaling, container recovery, cluster restart and cleanup. The fault injection only stops a container whose ID matches the test cluster. Use `-Bin` to test an extracted ZIP. The GitHub Windows runner tests the worker contract and the Linux job checks the example images. The combined run requires a Windows host with a Linux engine.

If another build is active, run `./scripts/build.ps1 -OutputName v0.8.0`. Set `$env:WINKUBE_TEST_BIN` to the absolute output directory for the native Rust test and pass `-Bin target/v0.8.0` to the PowerShell tests and package script.

Run `./scripts/test-workloads.ps1 -Matrix` against the extracted ZIP. It uses a disposable profile on ports 18651–18653. It requires a local Linux x64 Docker engine and downloads several large official images. The script checks the two documented manifests, resource limits, exec, probes, retries, logs and volume lifetimes. Keep production data out of test manifests. See [the worker contract](docs/runtime.md).

## Pod and storage release check

Run `./scripts/test-pods.ps1 -Bin <extracted-folder>` with a local Linux x64 Docker engine. Keep ports 18851–18853 free. The test runs [the shared storage example](docs/pods.md). It checks node and provisioner permissions, init order and retries, per-container streams, Pod loopback, read-only mounts and recovery. It deletes its own test claims and verifies both reclaim policies.

## Network release check

Run `./scripts/test-network.ps1 -Isolation` with the unpacked release using `-Bin`. This requires two available profile ranges starting at 18720 and 18730. The checks cover direct Pod traffic, Service DNS, readiness, balancing, UDP, loopback NodePort, namespace search and relay recovery. The script creates a second lab to check separation. Verify that the Docker networks and helper images are gone after shutdown.

The build compiles `winkube-netd` for Linux x64 alongside the Windows programs. Include the extensionless file in every package. Keep service selection and DNS records in the provider-neutral worker layer.

## Hello World release check

Start a local Linux x64 Docker engine. Run `./scripts/test-hello.ps1` with the packaged Windows binaries before release. This checks the Kubernetes scheduling event and the Docker event history.

Use `./scripts/measure-startup.ps1 -Docker` for a startup comparison. Record the sample sizes and environment when reporting results.

## Website

Open `website/index.html` in a browser. It requires no server. The browser test uses Microsoft Edge and Node.js 18 or later.

```powershell
Push-Location website/tests
npm ci --ignore-scripts
node browser.cjs
Pop-Location
```

## Release

Review README.md, ARCHITECTURE.md and DECISIONS.md every cycle. Change a document only when the feature affects it. Check user guides, examples and the website for changed behavior.

1. Update Cargo.toml and Cargo.lock together. Add release notes under `packaging/releases/<version>.md`. Check all version references in the user guides.
2. Run `./scripts/package.ps1` after the native build. It verifies the NuGet CLI checksum. It compares each file in the ZIP and NuGet archives with the staged build.
3. Run `./scripts/test-installer.ps1`. Check `target/packages/<version>/SHA256SUMS`. Use the ZIP from this folder for a local installation test.
4. Push the reviewed changes to the private repository. Wait for all Windows, Linux image and website checks on main to pass.
5. Start the **Private release** workflow on main. Use the successful Windows run ID. Check the version, assets and package visibility after publication.

Never replace a published version. If a registry upload fails, inspect the draft release and registry before retrying. The packages are unsigned.
