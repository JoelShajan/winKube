#Requires -Version 7.0
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference='Stop'
$exe = Join-Path $Bin 'winkube.exe'
$original = $env:LOCALAPPDATA
$base = (Resolve-Path "$PSScriptRoot/../target").Path
$root = Join-Path $base ('profile-test-'+[guid]::NewGuid().ToString('N'))
$env:LOCALAPPDATA = $root
function Invoke-ProfileTest {
    $out = & $exe @args
    if ($LASTEXITCODE) { throw "Failed: $args" }
    $out
}
try {
    & $exe create a --probe-concurrency 0 2>$null
    if (!$LASTEXITCODE -or (Test-Path "$root/winKubeProfiles/lab-a")) { throw 'Invalid probe limit created a profile' }
    Invoke-ProfileTest create a --api-port 18001 --cpu-percent 65 --memory-mib 2048 --probe-concurrency 64
    $config = Get-Content "$root/winKubeProfiles/lab-a/cluster.toml" -Raw
    if ($config -notmatch '(?m)^probe_concurrency = 64\s*$') { throw 'Probe limit was not saved' }
    & $exe create b --api-port 18002 2>$null
    if (!$LASTEXITCODE) { throw 'Port collision accepted' }
    Invoke-ProfileTest create b
    Invoke-ProfileTest use a
    Invoke-ProfileTest list
    Invoke-ProfileTest up
    Invoke-ProfileTest kubectl create namespace alpha-test
    Invoke-ProfileTest --cluster b up
    if ((Invoke-ProfileTest --cluster b kubectl get namespaces -o name) -contains 'namespace/alpha-test') { throw 'Data leaked between profiles' }
    Invoke-ProfileTest --cluster b down
    Invoke-ProfileTest kubectl get namespace alpha-test
    Invoke-ProfileTest down
    Invoke-ProfileTest use default
    Write-Output 'Cluster isolation verified.'
} finally {
    foreach ($name in 'a','b') {
        if (Test-Path "$root/winKubeProfiles/lab-$name") { & $exe --cluster $name down }
    }
    $env:LOCALAPPDATA=$original
    if ((Test-Path $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and (Split-Path -Leaf $root) -match '^profile-test-[0-9a-f]{32}$') {
        Remove-Item -LiteralPath $root -Recurse -Force
    }
}
