#Requires -Version 7.0
[CmdletBinding()]
param([ValidatePattern('^[A-Za-z0-9][A-Za-z0-9._-]*$')][string]$OutputName = 'native')

$ErrorActionPreference = 'Stop'
if (-not $IsWindows -or [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture -ne 'X64') {
    throw 'The native build requires Windows x64.'
}
$root = Split-Path -Parent $PSScriptRoot
$output = Join-Path $root "target/$OutputName"
$previous = @{}
$settings = @{
    CGO_ENABLED = '0'
    GOOS = 'windows'
    GOARCH = 'amd64'
    GOAMD64 = 'v1'
    GOWORK = 'off'
    GOTOOLCHAIN = 'go1.26.10'
    GOFLAGS = ''
}
Push-Location $root
try {
    foreach ($name in $settings.Keys) {
        $previous[$name] = [Environment]::GetEnvironmentVariable($name)
        [Environment]::SetEnvironmentVariable($name, $settings[$name])
    }
    New-Item -ItemType Directory -Path $output -Force | Out-Null
    $compiler = rustc --version --verbose
    if ($LASTEXITCODE -or 'host: x86_64-pc-windows-msvc' -notin $compiler) { throw 'Use the Windows x64 MSVC Rust toolchain.' }
    $cargo = cargo --version
    if ($LASTEXITCODE) { throw 'Cannot check Cargo version.' }
    # Compiler records include cached crates, build dependencies and procedural
    # macros. The whole lockfile also includes inactive features and test tools.
    $ids = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
    cargo build --release --locked --target-dir target --message-format=json-render-diagnostics |
        ForEach-Object {
            $record = $_ | ConvertFrom-Json -AsHashtable
            if ($record.reason -eq 'compiler-artifact' -and $record.package_id -notlike 'path+*') {
                [void]$ids.Add($record.package_id)
            }
        }
    if ($LASTEXITCODE) { throw 'Rust build failed.' }
    if (!$ids.Count) { throw 'Cargo did not report any dependency artifacts.' }

    Set-Location -LiteralPath (Join-Path $root 'upstream')
    $packages = @(
        'k8s.io/kubernetes/cmd/kube-apiserver'
        'k8s.io/kubernetes/cmd/kube-controller-manager'
        'k8s.io/kubernetes/cmd/kube-scheduler'
        'k8s.io/kubernetes/cmd/kubectl'
        'go.etcd.io/etcd/server/v3'
        './cmd/winkube-worker'
    )
    $version = go list -mod=readonly -m -f '{{.Version}}' k8s.io/kubernetes
    if ($LASTEXITCODE -or $version -notmatch '^v(\d+)\.(\d+)\.\d+$') {
        throw 'Expected a pinned Kubernetes patch release in upstream/go.mod.'
    }
    $pkg = 'k8s.io/component-base/version'
    $flags = "-s -w -X $pkg.gitVersion=$version -X $pkg.gitMajor=$($Matches[1]) -X $pkg.gitMinor=$($Matches[2])"
    Write-Host "Building Kubernetes $version and etcd for Windows x64."
    go build -trimpath -buildvcs=false -mod=readonly -ldflags $flags -o "$output/" @packages
    if ($LASTEXITCODE) { throw 'Upstream build failed.' }
    # The optional provider loads a static network helper into its private bridge.
    $env:GOOS = 'linux'
    go build -trimpath -buildvcs=false -mod=readonly -ldflags '-s -w' -o "$output/winkube-netd" ./cmd/winkube-netd
    if ($LASTEXITCODE) { throw 'Network helper build failed.' }
    # Go names the etcd server executable after the module directory.
    Move-Item -LiteralPath (Join-Path $output 'server.exe') -Destination (Join-Path $output 'etcd.exe') -Force
    Copy-Item -LiteralPath (Join-Path $root 'target/release/winkube.exe') -Destination $output -Force
    # This sidecar belongs to the local build. Packaging checks it before
    # writing dependency texts and toolchain versions to the public notice.
    $inputs = [ordered]@{}
    foreach ($name in 'Cargo.toml','Cargo.lock','upstream/go.mod','upstream/go.sum') {
        $inputs[$name] = (Get-FileHash -LiteralPath (Join-Path $root $name)).Hash
    }
    $files = [ordered]@{}
    foreach ($name in 'winkube.exe','winkube-worker.exe','winkube-netd','kubectl.exe','etcd.exe','kube-apiserver.exe','kube-controller-manager.exe','kube-scheduler.exe') {
        $files[$name] = (Get-FileHash -LiteralPath (Join-Path $output $name)).Hash
    }
    [ordered]@{
        rustc = $compiler
        cargo = $cargo
        crates = @($ids | Sort-Object -CaseSensitive)
        go = $settings.GOTOOLCHAIN
        inputs = $inputs
        binaries = $files
    } | ConvertTo-Json -Depth 4 | Set-Content -LiteralPath "$output/build-info.json" -Encoding utf8NoBOM
    Write-Host "Built $output"
} finally {
    foreach ($name in $previous.Keys) {
        [Environment]::SetEnvironmentVariable($name, $previous[$name])
    }
    Pop-Location
}
