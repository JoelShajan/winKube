#Requires -Version 7.0
param([string]$Bin = (Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference = 'Stop'
$Bin = (Resolve-Path -LiteralPath $Bin).Path
$exe = Join-Path $Bin 'winkube.exe'
$root = (Split-Path -Parent $Bin)
$state = Join-Path $root ("test-lifecycle-" + [guid]::NewGuid().ToString('N'))

function Invoke-LabCommand {
    $result = & $exe --state $state @args
    if ($LASTEXITCODE) { throw "Command failed: $args" }
    return $result
}

function Assert-LabFailure {
    & $exe --state $state @args 2>$null
    if (!$LASTEXITCODE) { throw "Unexpected success: $args" }
}

try {
    $saved = $env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA = "$state-profile"
        & $exe create lifecycle --api-port 18330
        if ($LASTEXITCODE) { throw 'Cannot create test profile' }
        Move-Item -LiteralPath "$state-profile/winKubeProfiles/lab-lifecycle" -Destination $state
        Remove-Item -LiteralPath "$state-profile/winKubeProfiles/profiles.lock"
        [IO.Directory]::Delete("$state-profile/winKubeProfiles")
        [IO.Directory]::Delete("$state-profile")
    } finally { $env:LOCALAPPDATA = $saved }
    Invoke-LabCommand doctor
    Invoke-LabCommand down
    Invoke-LabCommand up
    $first = Get-Content "$state/ready" -Raw
    Invoke-LabCommand up
    if ($first -ne (Get-Content "$state/ready" -Raw)) { throw 'Duplicate launch' }
    Invoke-LabCommand doctor
    Assert-LabFailure reset --yes
    Assert-LabFailure logs '../unrelated'
    Invoke-LabCommand kubectl create namespace lifecycle-test
    Invoke-LabCommand restart
    Invoke-LabCommand kubectl get namespace lifecycle-test
    if (!(Test-Path "$state/etcd.log.1")) { throw 'Logs did not rotate' }
    $ready = Get-Content "$state/ready" -Raw
    if ($ready -notmatch '(?m)^kube-scheduler (\d+)$') { throw 'No scheduler PID' }
    $child = Get-Process -Id ([int]$Matches[1])
    if ($child.Path -ne (Join-Path $Bin 'kube-scheduler.exe')) { throw 'Unexpected executable' }
    $child.Kill()
    $child.WaitForExit()
    $deadline = [DateTime]::UtcNow.AddSeconds(90)
    do {
        Start-Sleep -Milliseconds 500
        if ([DateTime]::UtcNow -gt $deadline) { throw 'Recovery timeout' }
        $after = Get-Content "$state/ready" -Raw -ErrorAction SilentlyContinue
    } until ($after -and $after -ne $ready)
    Invoke-LabCommand status
    Invoke-LabCommand kubectl get namespace lifecycle-test
    Invoke-LabCommand down
    Invoke-LabCommand down
    Invoke-LabCommand logs --tail 10
    Assert-LabFailure reset
    Invoke-LabCommand reset --yes
    if (!(Get-ChildItem -LiteralPath $state -Directory -Filter 'backup-*')) { throw 'Missing backup' }
    Invoke-LabCommand up
    $names = Invoke-LabCommand kubectl get namespaces -o name
    if ($names -contains 'namespace/lifecycle-test') { throw 'Reset did not isolate previous state' }
    Write-Output 'Lifecycle test passed.'
} finally {
    if (Test-Path -LiteralPath $state) {
        Invoke-LabCommand down
        $resolved = (Resolve-Path -LiteralPath $state).Path
        if ($resolved -eq $state -and (Split-Path -Leaf $resolved) -match '^test-lifecycle-[a-f0-9]{32}$') {
            Remove-Item -LiteralPath $resolved -Recurse -Force
        }
    }
}
