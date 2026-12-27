#Requires -Version 7.0
param([Parameter(Mandatory)][string]$Destination,[Parameter(Mandatory)][string]$Bin)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$licenses = [Collections.Generic.List[string]]::new()
function Add-LicenseText([string]$Name, [string]$Folder) {
    $files = @(Get-ChildItem -LiteralPath $Folder -File | Where-Object Name -Match '^(licen[cs]e|notice|copying|copyright)([.-].*)?$' | Sort-Object Name)
    if (!$files) { throw "Missing license for $Name at $Folder" }
    $licenses.Add("`n=== $Name ===")
    foreach ($file in $files) { $licenses.Add([IO.File]::ReadAllText($file.FullName)) }
}

$env:GOTOOLCHAIN = 'go1.26.10'
$modules = foreach ($exe in Get-ChildItem -LiteralPath $Bin -File | Where-Object { $_.Name -eq 'winkube-netd' -or ($_.Extension -eq '.exe' -and $_.Name -ne 'winkube.exe') }) {
    foreach ($line in (go version -m $exe.FullName)) {
        if ($line -match '^\s+(mod|dep)\s+(\S+)\s+(v\S+)') { "$($Matches[2])@$($Matches[3])" }
    }
    if ($LASTEXITCODE) { throw "Cannot inspect $exe" }
}
$cache = go env GOMODCACHE
Add-LicenseText 'Go 1.26.10' (go env GOROOT)
foreach ($name in ($modules | Sort-Object -Unique)) {
    $path = $name -creplace '[A-Z]', { '!' + $_.Value.ToLowerInvariant() }
    Add-LicenseText $name (Join-Path $cache $path)
}
$metadata = cargo metadata --locked --manifest-path "$root/Cargo.toml" --format-version 1 --filter-platform x86_64-pc-windows-msvc | ConvertFrom-Json
if ($LASTEXITCODE) { throw 'Cannot inspect Cargo dependencies.' }
$runtime = cargo tree --locked --manifest-path "$root/Cargo.toml" --edges normal --prefix none --format '{p}' --target x86_64-pc-windows-msvc
if ($LASTEXITCODE -or !$runtime) { throw 'Cannot resolve runtime dependencies.' }
foreach ($crate in $metadata.packages | Sort-Object name,version) {
    if ($crate.source -and $runtime -contains "$($crate.name) v$($crate.version)") {
        Add-LicenseText "$($crate.name) $($crate.version)" (Split-Path $crate.manifest_path)
    }
}
[IO.File]::WriteAllLines($Destination, $licenses)
