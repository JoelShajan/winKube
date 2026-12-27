#Requires -Version 7.0
param([string]$Bin = (Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference='Stop'
$exe = Join-Path $Bin 'winkube.exe'
$root = (Resolve-Path "$PSScriptRoot/../target").Path
$state = Join-Path $root ('hello-test-'+[guid]::NewGuid().ToString('N'))
$lab=Join-Path $state 'winKubeProfiles/lab-smoke'
try {
    $oldLocal=$env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA=$state
        & $exe create smoke --api-port 18661
        if ($LASTEXITCODE) { throw 'Cannot create smoke profile' }
    } finally {$env:LOCALAPPDATA=$oldLocal}
    & $exe --state $lab up --engine docker
    if ($LASTEXITCODE) {throw 'Startup failed'}
    $start=[DateTimeOffset]::UtcNow.AddSeconds(-3).ToUnixTimeSeconds()
    $out = & $exe --state $lab hello --engine docker
    $out
    if ($LASTEXITCODE -or !($out -match 'Hello from Docker!') -or !($out -match ' Succeeded \(exit 0\)')) {
        throw 'The Hello World workload failed'
    }
    $id = ($out -match '^docker://[a-f0-9]{64}$') -replace '^docker://',''
    if (!$id -or $id.Count -ne 1) { throw 'Expected one container ID' }
    Start-Sleep 2
    $until = [DateTimeOffset]::UtcNow.ToUnixTimeSeconds()
    $events = docker events --since $start --until $until --filter "container=$id" --format '{{.Action}}'
    if ($LASTEXITCODE -or ('create','start','die','destroy' | Where-Object {$_ -notin $events})) {
        throw "Incomplete Docker event history: $events"
    }
    $scheduled = & $exe --state $lab kubectl get events -o 'jsonpath={.items[*].reason}'
    if ($LASTEXITCODE -or $scheduled -notmatch 'Scheduled') { throw 'Missing scheduling event' }
    $left = & $exe --state $lab kubectl get pods -o name
    if ($LASTEXITCODE -or $left) { throw "Unexpected remaining resources: $left" }
    Write-Host "Docker event history: $events"
    Write-Host 'Verified scheduler binding and container cleanup.'
} finally {
    & $exe --state $lab down
    if (!$LASTEXITCODE -and (Test-Path $state) -and (Resolve-Path -LiteralPath $state).Path -eq $state -and (Split-Path -Leaf $state) -match '^hello-test-[0-9a-f]{32}$') {
        Remove-Item -LiteralPath $state -Recurse -Force
    }
}
