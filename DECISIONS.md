# Engineering decisions

## 001 · Run the control plane as Windows processes

Accepted 2026-12-27.

The project requires a Windows-native control plane. Build the upstream Go programs for Windows x64. Keep the orchestration code in Rust. Each component retains its upstream command line and log file. Recovery behavior is defined in decision 006.

The earlier [feasibility study](docs/feasibility.md) proposed running K3s in a Linux compatibility environment. That proposal is superseded. Kubernetes lists Linux targets for its [server builds](https://github.com/kubernetes/kubernetes/blob/v1.37.4/hack/lib/golang.sh). Every upstream update requires a Windows integration test.

## 002 · Pin dependencies and test behavior

Accepted 2026-12-27.

Commit Cargo.lock and the Go module checksums. Use matching Kubernetes staging modules because the upstream repository uses local replacements. Build kubectl from the same revision. Keep the upstream packages outside the Rust application.

Determinism means fixed dependency versions and a repeatable acceptance test. Cryptographic key material must stay random. Kubernetes generates object identifiers and timestamps. We do not claim bit-identical binaries.

On 2026-12-27 the initial Windows x64 build and the scripted build produced matching SHA-256 values for the five upstream executables on one machine. Both builds used the local Go cache. This check does not establish cross-machine reproducibility.

## 003 · Keep Project B independent

Accepted 2026-12-27.

Use a real Kubernetes scheduler and real controllers. A test may insert a temporary Node to check scheduling. Never register a placeholder worker during normal startup. Keep Linux compatibility code in the winELF repository.

## 004 · Keep state local to one user

Accepted 2026-12-27.

Use a separate kubeconfig. Bind the API and etcd to loopback. Require TLS with distinct trust roots. Keep the cluster directory on local storage. The default cluster uses a fixed port range. See decision 010 for concurrent clusters.

## 005 · Release the same tested binaries in both formats

Use the private repository for GitHub Releases. Provide a portable Windows x64 ZIP and a NuGet tools package. Validate the files in each archive against the build output. Only release artifacts from successful main builds. Keep the project website in Git until publication is requested.

## 006 · Keep the supervisor in the user's session

A background process owns the Windows job and the state lock. This needs no system service. The launcher uses the kernel lock to detect a live cluster. Only the supervisor sends shutdown signals to its own child groups. The status file is diagnostic. A reset archives the old database so that an operator can recover it.

## 007 · Install for the current user

The native offline installer reuses the verified ZIP and the Windows PowerShell shipped with Windows 11. It keeps the versioned program files separate from persistent lab state. Rollback changes binaries only. No installation step contacts a registry or requires elevation.

## 008 · Keep worker providers optional

The control plane has no dependency on winELF. Plan for optional providers. A Linux worker can use containerd through CRI. Docker and Podman can host Linux workloads through their engines. Their Windows backends may use a Linux VM. The Windows control plane remains independent of those choices.

## 009 · Restrict the initial worker to Hello World

A user starts a one-use worker with an explicit CLI command. Keep the Windows control plane independent of the engine. Verify a scheduler binding and inspect the container before reporting success. Test real Docker events separately from the scheduler fixture. General Pod execution requires a future worker with lifecycle and networking support.

## 010 · Keep cluster selection local to winKube

Give each named cluster separate state and a port range. Record the active selection in the user's profile. Do not switch an external kubectl context. Apply optional CPU and memory limits to the existing Windows job.
