#Requires -Version 7.0
[CmdletBinding()]
param([string]$Bin = (Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$bin = (Resolve-Path -LiteralPath $Bin).Path
$version = (& "$bin/winkube.exe" --version) -replace '^winkube ', ''
if ($LASTEXITCODE -or $version -notmatch '^\d+\.\d+\.\d+$') { throw 'Build winKube before packaging.' }
$out = Join-Path $root "target/packages/$version"
$stage = Join-Path $root "target/pack-$([guid]::NewGuid().ToString('N'))"
New-Item -ItemType Directory -Path $out -Force | Out-Null
New-Item -ItemType Directory -Path $stage | Out-Null
$nuget = Join-Path $root 'target/nuget.exe'
$expected = '92DBED160DDEE0F64B901E907439E021211B428E57C089ECC12FC38DCC4BD9A5'
$tools = 'winkube-worker','winkube','kubectl','kube-apiserver','kube-controller-manager','kube-scheduler','etcd'
$oldToolchain = $env:GOTOOLCHAIN
try {
    if (!(Test-Path $nuget)) {
        Invoke-WebRequest https://dist.nuget.org/win-x86-commandline/v6.14.0/nuget.exe -OutFile $nuget
    }
    if ((Get-FileHash $nuget).Hash -ne $expected) { throw 'Unexpected NuGet CLI checksum.' }
    foreach ($tool in $tools) { Copy-Item -LiteralPath "$bin/$tool.exe" -Destination $stage }
    Copy-Item -LiteralPath "$bin/winkube-netd" -Destination $stage
    Copy-Item -LiteralPath "$root/LICENSE","$root/packaging/README.md" -Destination $stage
    & "$PSScriptRoot/notices.ps1" -Bin $bin -Destination "$stage/THIRD-PARTY-NOTICES.txt"
    $zip = Join-Path $out "winKube-$version-windows-x64.zip"
    $package = Join-Path $out "JoelShajan.winKube.Windows.x64.$version.nupkg"
    if (Test-Path $zip) { Remove-Item -LiteralPath $zip }
    [IO.Compression.ZipFile]::CreateFromDirectory($stage, $zip)
    & $nuget pack "$root/packaging/winkube.nuspec" -Version $version -BasePath $stage -OutputDirectory $out -NoPackageAnalysis -NonInteractive
    if ($LASTEXITCODE) { throw 'NuGet pack failed.' }
    $setup = Join-Path $out "winKube-$version-windows-x64-setup.exe"
    & "$PSScriptRoot/build-installer.ps1" -Zip $zip -Output $setup
    $hashes = foreach ($path in $zip,$package) {
        $archive = [IO.Compression.ZipFile]::OpenRead($path)
        try {
            foreach ($file in Get-ChildItem -LiteralPath $stage -File) {
                $entryName = if ($path -eq $zip) { $file.Name } else { "tools/$($file.Name)" }
                $entry = $archive.GetEntry($entryName)
                if (!$entry) { throw "Missing $entryName in $path" }
                $stream = $entry.Open()
                try {
                    if ((Get-FileHash -InputStream $stream).Hash -ne (Get-FileHash $file.FullName).Hash) {
                        throw "Invalid content in $entryName"
                    }
                } finally { $stream.Dispose() }
            }
        } finally { $archive.Dispose() }
        "$((Get-FileHash $path).Hash.ToLowerInvariant())  $(Split-Path -Leaf $path)"
    }
    $hashes += "$((Get-FileHash $setup).Hash.ToLowerInvariant())  $(Split-Path -Leaf $setup)"
    $hashes | Set-Content -Encoding ascii -Path "$out/SHA256SUMS"
    Write-Host "Verified $out"
} finally {
    $env:GOTOOLCHAIN = $oldToolchain
    $resolved = (Resolve-Path -LiteralPath $stage).Path
    if ((Split-Path $resolved) -eq (Join-Path $root 'target') -and (Split-Path -Leaf $resolved) -match '^pack-[0-9a-f]{32}$') {
        Remove-Item -LiteralPath $resolved -Recurse -Force
    }
}
