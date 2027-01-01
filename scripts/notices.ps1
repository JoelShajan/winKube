#Requires -Version 7.0
param([Parameter(Mandatory)][string]$Destination,[Parameter(Mandatory)][string]$Bin)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$build = Get-Content -LiteralPath (Join-Path $Bin 'build-info.json') -Raw | ConvertFrom-Json -AsHashtable
if (!$build.crates.Count -or !$build.inputs.Count -or !$build.binaries.Count -or $build.go -ne 'go1.26.10') {
    throw 'Invalid build record. Run scripts/build.ps1 again.'
}
foreach ($name in 'Cargo.toml','Cargo.lock','upstream/go.mod','upstream/go.sum') {
    if ((Get-FileHash -LiteralPath (Join-Path $root $name)).Hash -ne $build.inputs[$name]) {
        throw "$name changed since compilation. Rebuild before packaging."
    }
}
$goFiles = 'winkube-worker.exe','winkube-netd','kubectl.exe','etcd.exe','kube-apiserver.exe','kube-controller-manager.exe','kube-scheduler.exe'
foreach ($name in @('winkube.exe') + $goFiles) {
    if ((Get-FileHash -LiteralPath (Join-Path $Bin $name)).Hash -ne $build.binaries[$name]) {
        throw "$name does not match the build record."
    }
}
$rustc = rustc --version --verbose
if ($LASTEXITCODE -or ($rustc -join "`n") -cne ($build.rustc -join "`n")) {
    throw 'Use the same Rust toolchain for build and packaging.'
}
$sysroot = rustc --print sysroot
if ($LASTEXITCODE) { throw 'Cannot locate Rust standard library notices.' }
$licenses = [Collections.Generic.List[string]]::new()
$licenses.Add('Build tools and dependency notices')
$licenses.Add(($rustc -join "`n"))
$licenses.Add($build.cargo)
$licenses.Add($build.go)
foreach ($inputName in $build.inputs.Keys | Sort-Object) {
    $licenses.Add("SHA-256 $inputName $($build.inputs[$inputName])")
}
$licenses.Add([IO.File]::ReadAllText((Join-Path $root 'NOTICE')))
$licenses.Add('Includes Go modules from the packaged executables and all third-party Cargo artifacts from the release build, including procedural macros and build dependencies.')
$licenses.Add('Test-only, inactive and other-target crates are excluded.')
$licenses.Add("`n=== Rust standard library ===")
$licenses.Add([IO.File]::ReadAllText((Join-Path $sysroot 'share/doc/rust/COPYRIGHT-library.html')))
function Add-LicenseText([string]$Name, [string]$Folder) {
    $files = @(Get-ChildItem -LiteralPath $Folder -File | Where-Object Name -Match '^(licen[cs]e|notice|copying|copyright)([.-].*)?$' | Sort-Object Name)
    if (!$files) { throw "Missing license for $Name at $Folder" }
    $licenses.Add("`n=== $Name ===")
    foreach ($file in $files) { $licenses.Add([IO.File]::ReadAllText($file.FullName)) }
}

$env:GOTOOLCHAIN = $build.go
$sums = [Collections.Generic.HashSet[string]]::new([string[]](Get-Content -LiteralPath "$root/upstream/go.sum"), [StringComparer]::Ordinal)
$modules = foreach ($name in $goFiles) {
    $info = go version -m (Join-Path $Bin $name)
    if ($LASTEXITCODE -or !$info -or !$info[0].EndsWith(": $($build.go)")) { throw "Unexpected Go compiler for $name." }
    foreach ($line in $info) {
        if ($line -match '^\s+(mod|dep)\s+(\S+)\s+(v\S+)\s+(h1:\S+)') {
            if (!$sums.Contains("$($Matches[2]) $($Matches[3]) $($Matches[4])")) {
                throw "Missing or mismatched Go checksum in $name for $($Matches[2])."
            }
            "$($Matches[2])@$($Matches[3])"
        } elseif ($line -match '^\s+(dep|=>)\s' -or $line -match '^\s+mod\s+\S+\s+v') {
            throw "Unresolved or replaced Go dependency in $name."
        }
    }
}
$cache = go env GOMODCACHE
Add-LicenseText 'Go 1.26.10' (go env GOROOT)
foreach ($name in ($modules | Sort-Object -Unique)) {
    $path = $name -creplace '[A-Z]', { '!' + $_.Value.ToLowerInvariant() }
    Add-LicenseText $name (Join-Path $cache $path)
}
$metadata = cargo metadata --locked --manifest-path "$root/Cargo.toml" --format-version 1 --filter-platform x86_64-pc-windows-msvc | ConvertFrom-Json
if ($LASTEXITCODE) { throw 'Cannot inspect Cargo dependencies.' }
$packages = [Collections.Generic.Dictionary[string,object]]::new([StringComparer]::Ordinal)
foreach ($crate in $metadata.packages) { $packages[$crate.id] = $crate }
foreach ($id in $build.crates) {
    $crate = $packages[$id]
    if (!$crate.source) { throw "Missing release dependency in Cargo metadata: $id" }
    Add-LicenseText "$($crate.name) $($crate.version)" (Split-Path $crate.manifest_path)
}
[IO.File]::WriteAllLines($Destination, $licenses)
