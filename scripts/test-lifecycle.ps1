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
    Assert-LabFailure renew --yes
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
    # A damaged session may represent unfinished runtime cleanup. All
    # mutating commands must preserve it and leave the old database in place.
    $session=Join-Path $state 'worker.session'
    if(Test-Path -LiteralPath $session){throw 'Unexpected session in a control-plane-only lab'}
    foreach($record in 'unknown','cri',("docker"+[Environment]::NewLine+"extra")){
        [IO.File]::WriteAllText($session,$record)
        Assert-LabFailure down
        Assert-LabFailure up
        Assert-LabFailure restart
        Assert-LabFailure reset --yes
        if([IO.File]::ReadAllText($session) -cne $record -or
            !(Test-Path -LiteralPath "$state/data/member") -or
            (Get-ChildItem -LiteralPath $state -Directory -Filter 'backup-*')){
            throw 'Damaged session or database changed before cleanup'
        }
    }
    [IO.File]::Delete($session)
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash
    $aggregation=(Get-FileHash "$state/pki/metrics/ca.crt").Hash
    $sa=(Get-FileHash "$state/pki/sa.key").Hash
    $cidr=Get-Content "$state/pki/service-cidr" -Raw
    Assert-LabFailure renew
    Invoke-LabCommand renew --yes
    if((Get-FileHash "$state/pki/metrics/ca.crt").Hash -eq $aggregation){throw 'Aggregation CA was not renewed'}
    if((Get-FileHash "$state/pki/ca.crt").Hash -eq $owner -or
       (Get-FileHash "$state/pki/runtime-owner.pem").Hash -ne $owner -or
       (Get-FileHash "$state/pki/sa.key").Hash -ne $sa -or
       (Get-Content "$state/pki/service-cidr" -Raw) -ne $cidr){throw 'Certificate renewal changed the lab identity'}
    Invoke-LabCommand doctor
    Invoke-LabCommand up
    Invoke-LabCommand kubectl get namespace lifecycle-test
    Invoke-LabCommand down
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
