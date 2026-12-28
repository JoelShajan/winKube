#Requires -Version 7.0
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference='Stop'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('logging-test-'+[guid]::NewGuid().ToString('N'))
$binPath=(Resolve-Path $Bin).Path
$w=Join-Path $binPath winkube.exe
$k=Join-Path $binPath kubectl.exe
$state="$root/winKubeProfiles/lab-logging"
$original=$env:LOCALAPPDATA,$env:USERPROFILE,$env:HOME,$env:KUBECONFIG,$env:DOCKER_CONFIG
if (!$env:DOCKER_CONFIG){$env:DOCKER_CONFIG=Join-Path $env:USERPROFILE '.docker'}
$env:LOCALAPPDATA=$env:USERPROFILE=$env:HOME=$root
$env:KUBECONFIG="$state/pki/admin.conf"
$owner=$null
function Invoke-Kube {
    $out=& $k @args
    if($LASTEXITCODE){throw "kubectl $($args[0]) failed"}
    $out
}
function Add-TestPod($Name,$Container,$Policy='Never',$Extra=@{}){
    $spec=@{restartPolicy=$Policy;automountServiceAccountToken=$false;containers=@($Container)}+$Extra
    $doc=@{apiVersion='v1';kind='Pod';metadata=@{name=$Name};spec=$spec}
    $doc | ConvertTo-Json -Depth 20 | & $k create -f -
    if($LASTEXITCODE){throw "Cannot submit $Name"}
}
function Wait-TestPod($Name,$Phase){
    Invoke-Kube wait "pod/$Name" "--for=jsonpath={.status.phase}=$Phase" --timeout=150s
}
function Invoke-Lab {
    & $w --cluster logging @args
    if($LASTEXITCODE){throw "Lab command failed: $args"}
}
function Get-Reasons([string]$Name){
    $events=Invoke-Kube get events --field-selector "involvedObject.name=$Name" -o json | ConvertFrom-Json
    $events.items | Where-Object { $_.source.component -eq 'winkube-worker' } | ForEach-Object reason
}
function Wait-Reasons([string]$Name,[string[]]$Expected){
    $deadline=[DateTime]::UtcNow.AddSeconds(24)
    do {
        $reasons=@(Get-Reasons $Name)
        if(!($Expected | Where-Object {$_ -notin $reasons})){Write-Host "$Name events verified: $Expected";return}
        Start-Sleep -Milliseconds 500
    }while([DateTime]::UtcNow -lt $deadline)
    throw "Expected $Expected for $Name, found $reasons"
}
function Test-Follow {
    $stdout="$root/follow.txt"
    $stderr="$root/follow.err"
    $proc=Start-Process $k -WindowStyle Hidden -PassThru -ArgumentList @('logs','history','--follow','--tail=0','--limit-bytes=6') -RedirectStandardOutput $stdout -RedirectStandardError $stderr
    try{
        if(!$proc.WaitForExit(16000) -or $proc.ExitCode -ne 0 -or (Get-Content $stdout -Raw).Trim() -ne 'pulse'){throw 'Follow did not stop at the byte boundary'}
    }finally{
        if(!$proc.HasExited){$proc.Kill();$proc.WaitForExit()}
    }
}
try {
    & $w create logging --api-port 18870 --log-mib 1 --audit
    if($LASTEXITCODE){throw 'Create failed'}
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    $label="label=io.winkube.cluster=$owner"
    Invoke-Lab up --engine docker
    $marker='private-'+[guid]::NewGuid().ToString('N')
    Invoke-Kube create secret generic example --from-literal="value=$marker"
    $mount=@{name='work';mountPath='/work'}
    $script='if ! test -e /work/once; then touch /work/once; yes archive-padding | head -n 30000; sleep 1; echo first; echo warning >&2; exit 7; fi; echo current; while :; do sleep 1; echo pulse; done'
    $app=@{name='test';image='alpine:3.22';command=@('sh','-ec',$script);volumeMounts=@($mount);env=@(@{name='TEST_VALUE';value=$marker})}
    Add-TestPod history $app OnFailure @{volumes=@(@{name='work';emptyDir=@{}})}
    Invoke-Kube wait pod/history '--for=jsonpath={.status.containerStatuses[0].restartCount}=1' --timeout=70s
    Invoke-Kube wait pod/history --for=condition=Ready --timeout=40s
    $last=@(Invoke-Kube logs history -c test --previous --tail=2)
    if($last.Count -ne 2 -or 'first' -notin $last -or 'warning' -notin $last){throw 'Previous stdout/stderr missing'}
    if((Invoke-Kube logs history --previous --tail=1) -ne $last[-1]){throw 'Previous tail failed'}
    if((Invoke-Kube logs history --previous --tail=2 --limit-bytes=3) -ne $last[0].Substring(0,3)){throw 'Previous byte limit failed'}
    if((Invoke-Kube logs history --limit-bytes=3) -ne 'cur'){throw 'Live byte limit failed'}
    if((Invoke-Kube logs history --previous --timestamps --tail=1 --since=2m) -notmatch '^\d{4}-\d{2}-\d{2}T'){throw 'Previous timestamps failed'}
    if((Invoke-Kube logs history --since=2m --timestamps --tail=1) -notmatch '^\d{4}-\d{2}-\d{2}T'){throw 'Live timestamps failed'}
    if(Invoke-Kube logs history --previous --since-time=2099-01-01T00:00:00Z){throw 'Previous since-time failed'}
    Test-Follow
    Wait-Reasons history @('Pulled','Created','Started','BackOff')
    $files=@(Get-ChildItem -LiteralPath "$state/pod-logs" -Filter '*.log')
    if($files.Count -ne 1 -or $files[0].Length -gt 1MB -or $files[0].Length -lt 1000KB -or !(Select-String -LiteralPath $files[0].FullName -Quiet -Pattern ' stdout F first') -or !(Select-String -LiteralPath $files[0].FullName -Quiet -Pattern ' stderr F warning')){throw 'Invalid CRI log records'}
    Write-Host 'Previous attempt, tail, byte limits, follow and timestamp filters passed'
    $bad=@{name='bad';image='example.invalid/missing:v1';imagePullPolicy='Never'}
    Add-TestPod unavailable $bad
    Wait-Reasons unavailable @('ErrImageNeverPull','BackOff')
    $probe=@{name='probe';image='alpine:3.22';command=@('sleep','300');readinessProbe=@{exec=@{command=@('false')};failureThreshold=1;periodSeconds=1}}
    Add-TestPod unready $probe Never @{terminationGracePeriodSeconds=1}
    Wait-Reasons unready @('Unhealthy')
    $missing=@{name='missing';image='alpine:3.22';command=@('sleep','300');volumeMounts=@($mount)}
    Add-TestPod missing-input $missing Never @{volumes=@(@{name='work';configMap=@{name='absent-input'}})}
    Wait-Reasons missing-input @('FailedMount')
    $report="$root/report.json"
    Invoke-Lab diagnose --output $report
    $raw=Get-Content $report -Raw
    $info=$raw | ConvertFrom-Json
    if(!$info.apiReady -or !$info.auditConfigured -or $info.nodes.counts.Ready -ne 1 -or $info.pods.counts.restarts -lt 1 -or $info.events.counts.BackOff -lt 1 -or $raw.Contains($marker) -or $raw.Contains($root) -or $raw.Contains('example.invalid')){throw 'Diagnostic summary or redaction failed'}
    & $w --cluster logging diagnose --output $report 2>$null
    if(!$LASTEXITCODE){throw 'Overwrote existing report'}
    $structured=Invoke-Lab logs winkube-worker --tail 100
    if(!($structured -match '"reason":"BackOff"') -or ($structured -match $marker)){throw 'Worker event logging failed'}
    Invoke-Kube delete pod history unavailable unready missing-input --timeout=40s
    Wait-Reasons history @('Killing')
    if(Get-ChildItem -LiteralPath "$state/pod-logs" -Filter '*.log'){throw 'History survived Pod deletion'}
    Invoke-Lab down
    $audit=Get-Content "$state/audit.log" -Raw
    if($audit -notmatch '"level":"Metadata"' -or $audit.Contains($marker) -or $audit.Contains('"requestObject":') -or $audit.Contains('"responseObject":')){throw 'Audit metadata check failed'}
    $offline=Invoke-Lab diagnose | ConvertFrom-Json
    if($offline.apiReady -or $offline.running -or $null -ne $offline.pods){throw 'Wrong offline status'}
    Invoke-Lab up --engine docker
    $old=Invoke-Lab logs winkube-worker --previous --tail 100
    if(!($old -match '"reason":"BackOff"')){throw 'Previous component log unavailable'}
    Write-Host 'Worker events, lifecycle, redaction, audit and offline diagnostics passed'
} catch {
    if(Test-Path "$state/ready"){& $k get pods; & $k get events -o 'custom-columns=NAME:.involvedObject.name,REASON:.reason'}
    if(Test-Path "$state/winkube-worker.log"){Get-Content "$state/winkube-worker.log" -Tail 8}
    if(Test-Path "$state/supervisor.log"){Get-Content "$state/supervisor.log" -Tail 6}
    throw
} finally {
    try {
        if(Test-Path "$state/cluster.toml"){Invoke-Lab down}
        if($owner -and ((docker ps -aq --filter $label) -or (docker volume ls -q --filter $label) -or (docker network ls -q --filter $label) -or (docker image ls -q --filter $label))){throw "Resources left for $owner"}
        if((Test-Path $root) -and (Resolve-Path $root).Path -eq $root -and (Split-Path -Leaf $root) -match '^logging-test-[0-9a-f]{32}$'){Remove-Item -LiteralPath $root -Recurse -Force}
    }finally{
        $env:LOCALAPPDATA,$env:USERPROFILE,$env:HOME,$env:KUBECONFIG,$env:DOCKER_CONFIG=$original
    }
}
