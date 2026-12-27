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

## Hello World release check

Start a local Linux x64 Docker engine. Run `./scripts/test-hello.ps1` with the packaged Windows binaries before release. This checks the Kubernetes scheduling event and the Docker event history. The CI Linux job checks the pinned image in isolation. The Windows CI runner does not host the Linux engine.

## Website

Open `website/index.html` in a browser. It requires no server. The browser test uses Microsoft Edge and Node.js 18 or later.

```powershell
Push-Location website/tests
npm ci --ignore-scripts
node browser.cjs
Pop-Location
```

## Release

1. Update Cargo.toml and Cargo.lock together. Add release notes under `packaging/releases/<version>.md`. Check all version references in the user guides.
2. Run `./scripts/package.ps1` after the native build. It verifies the NuGet CLI checksum. It compares each file in the ZIP and NuGet archives with the staged build.
3. Run `./scripts/test-installer.ps1`. Check `target/packages/<version>/SHA256SUMS`. Use the ZIP from this folder for a local installation test.
4. Push the reviewed changes to the private repository. Wait for all Windows, Linux image and website checks on main to pass.
5. Start the **Private release** workflow on main. Use the successful Windows run ID. Check the version, assets and package visibility after publication.

Never replace a published version. If a registry upload fails, inspect the draft release and registry before retrying. The packages are unsigned.
