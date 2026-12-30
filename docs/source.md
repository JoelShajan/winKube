# Source guide

The Rust launcher starts the cluster. The optional Go worker watches assigned Pods and sends requests to a runtime provider. The [process diagram](../ARCHITECTURE.md#process-boundary) shows the Windows executables. [Decision 024](../DECISIONS.md#languages) explains why winKube uses both languages.

## Find the code for a change

| Task | Source | Check |
|---|---|---|
| Change a command or profile option | [CLI](../src/main.rs) and [profiles](../src/profile.rs) | Rust unit tests and [profile isolation](../scripts/test-profiles.ps1) |
| Change startup, shutdown or recovery | [Lifecycle](../src/lifecycle.rs), [supervisor](../src/supervisor.rs) and [Windows integration](../src/windows.rs) | [Native API test](../tests/native.rs) and [lifecycle test](../scripts/test-lifecycle.ps1) |
| Change diagnostic fields | [Diagnostic report](../src/diagnose.rs) and [component logs](../src/logs.rs) | [Logging test](../scripts/test-logging.ps1) |
| Change local node lifecycle | [CLI](../src/nodes.rs), [worker group](../upstream/cmd/winkube-worker/nodes.go) and [inventory](../upstream/cmd/winkube-worker/ownership.go) | [Multi-node tests](../scripts/test-nodes.ps1) |
| Change resource sampling | [CRI adapter](../upstream/internal/docker/stats.go), [collector](../upstream/internal/metrics) and [registration](../src/metrics.rs) | [Autoscaling tests](../scripts/test-metrics.ps1) |
| Compare upstream Metrics Server | [Test adapter](../upstream/test/metricsbridge) | [Experiment](metrics-server.md) |
| Change capacity reporting or admission | [Capacity](../upstream/cmd/winkube-worker/capacity.go), [requests](../upstream/cmd/winkube-worker/resources.go) and [admission](../upstream/cmd/winkube-worker/admission.go) | [Scheduling test](../scripts/test-scheduling.ps1) |
| Change Pod behavior | [Worker](../upstream/cmd/winkube-worker) | [Workloads](../scripts/test-workloads.ps1) and [Pod lifecycle](../scripts/test-pods.ps1) |
| Trace a container hook or exit | [Hooks](../upstream/cmd/winkube-worker/hooks.go), [probes](../upstream/cmd/winkube-worker/probes.go) and [termination messages](../upstream/cmd/winkube-worker/termination.go) | [Lifecycle checks](../scripts/test-hooks.ps1) |
| Check Pod field and security translation | [Field sources](../upstream/cmd/winkube-worker/fields.go) and [Linux settings](../upstream/internal/contract/security.go) | [Worker field tests](../scripts/test-worker-fields.ps1) |
| Change a provider operation | [CRI boundary](../upstream/internal/contract/provider.go) and [Docker adapter](../upstream/internal/docker) | [Worker contract tests](../upstream/cmd/winkube-worker/worker_test.go) |
| Connect an external runtime | [CRI client](../upstream/internal/external) and [log reader](../upstream/internal/crilog) | [Named pipe test](../scripts/test-cri.ps1) |
| Work on enrollment | [Host CLI](../src/hosts.rs), [issuer and gateway](../upstream/internal/enrollment) and [Node leases](../upstream/cmd/winkube-worker/lease.go) | [Independent worker test](../scripts/test-join.ps1) |
| Change Pod isolation | [Policy compiler](../upstream/cmd/winkube-worker/policy.go), [network rules](../upstream/internal/network/policy.go) and [Docker filters](../upstream/internal/docker/policy.go) | [Policy tests](../scripts/test-policy.ps1) |
| Change provider selection | [Network binding](../upstream/cmd/winkube-worker/network_binding.go) and [network interfaces](../upstream/internal/network/binding.go) | [Provider tests](../upstream/cmd/winkube-worker/network_binding_test.go) |
| Change Service routing | [Network plan](../upstream/internal/network) and [Linux helper](../upstream/cmd/winkube-netd) | [Network isolation](../scripts/test-network.ps1) |
| Change the installer | [Rust bootstrapper](../packaging/setup.rs) and [PowerShell installer](../packaging/install.ps1) | [Upgrade and rollback](../scripts/test-installer.ps1) |

## Trace a container restart

1. The [worker](../upstream/cmd/winkube-worker/reconcile.go) matches an assigned Pod UID and container name to a provider instance.
2. The [container controller](../upstream/cmd/winkube-worker/container.go) reads the exit code and applies the restart policy. It records the previous state and schedules a retry.
3. The [event reporter](../upstream/cmd/winkube-worker/events.go) sends a Kubernetes event and writes a structured worker entry.
4. The [history store](../upstream/cmd/winkube-worker/history.go) saves recent output before the worker removes the old instance.
5. A [log request](../upstream/cmd/winkube-worker/logs.go) selects the live instance or its saved predecessor. The Rust supervisor only captures component output.

For an operator walkthrough, see [logs and events](logging.md).

## Read the code documentation

Run `cargo doc --locked --no-deps --document-private-items --open` from the repository root. For the Go packages, change to `upstream` and run `go doc ./internal/contract` or `go doc ./internal/network`. See [code documentation](../CONTRIBUTING.md#code-documentation) before editing an interface.

## Repository source size

| Language | Files | Source lines | Share |
|---|---:|---:|---:|
| Go | 112 | 13,520 | 75.7% |
| Rust | 21 | 4,343 | 24.3% |

The count includes tests, the experimental metrics adapter and the Rust installer. It excludes blank lines and lines that start with `//` after indentation. The comparison covers only Go and Rust files in this repository. Upstream dependencies, PowerShell scripts and website assets are outside the count. Source size does not measure execution time or memory use.

To repeat the count from a clean checkout, use PowerShell at the repository root.

```powershell
foreach ($extension in 'go', 'rs') {
    $files = @(git ls-files -- "*.$extension")
    $lines = Get-Content -LiteralPath $files |
        Where-Object { $_.Trim() -and !$_.TrimStart().StartsWith('//') } |
        Measure-Object
    [pscustomobject]@{ Extension = $extension; Files = $files.Count; Lines = $lines.Count }
}
```

See [Contributing](../CONTRIBUTING.md) for toolchain versions and release tests.
