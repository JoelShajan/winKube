#Requires -Version 7.0
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference='Stop'
$binPath=(Resolve-Path -LiteralPath $Bin).Path
$w=Join-Path $binPath 'winkube.exe'
$k=Join-Path $binPath 'kubectl.exe'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('nginx-test-'+[guid]::NewGuid().ToString('N'))
$state=Join-Path $root 'winKubeProfiles/lab-nginx'
$original=$env:KUBECONFIG,$env:KUBECACHEDIR
$env:KUBECACHEDIR=Join-Path $root 'cache'
$env:KUBECONFIG=Join-Path $state 'pki/admin.conf'
$owner=$null

function Invoke-Cluster {
    $result=& $w --state $state @args
    if ($LASTEXITCODE) { throw "winkube $args failed" }
    $result
}
function Invoke-Kube {
    $result=& $k --request-timeout=90s @args
    if ($LASTEXITCODE) { throw "kubectl $args failed" }
    $result
}
function Get-Instances {
    $ids=docker ps -a --no-trunc --filter "label=io.winkube.cluster=$owner" --filter "label=io.winkube.pod" --format '{{.ID}}'
    if ($LASTEXITCODE) {throw 'Cannot list Docker containers'}
    $ids
}
function Wait-Replicas([int]$Count) {
    $deadline=[DateTime]::UtcNow.AddSeconds(90)
    do {
        $pods=(Invoke-Kube get pods -l app=nginx -o json | ConvertFrom-Json).items
        $live=@($pods | Where-Object { $_.status.containerStatuses -and $_.status.containerStatuses[0].ready -and !$_.metadata.deletionTimestamp })
        $ids=@(Get-Instances)
        if ($live.Count -eq $Count -and $ids.Count -eq $Count -and $pods.Count -eq $Count) {
            foreach($pod in $live) {
                $id=$pod.status.containerStatuses[0].containerID -replace '^docker://',''
                if ($id -notin $ids -or $pod.spec.nodeName -ne 'winkube-local') {throw 'Pod backend mismatch'}
                $info=(docker inspect $id | ConvertFrom-Json)[0]
                if ($info.Config.Labels.'io.winkube.pod' -ne $pod.metadata.uid -or !$info.State.Running -or
                    $info.NetworkSettings.Ports.'80/tcp' -or $info.HostConfig.NetworkMode -notmatch '^container:([a-f0-9]{64})$') {
                    throw 'Container owner, port or network mode mismatch'
                }
                # The sandbox holds the Pod IP so a debugger can join without replacing nginx.
                $holder=(docker inspect --type container $Matches[1] | ConvertFrom-Json)[0]
                if ($LASTEXITCODE -or !$holder.State.Running -or $holder.Config.Labels.'io.winkube.cluster' -ne $owner -or
                    $holder.Config.Labels.'io.winkube.sandbox' -ne $pod.metadata.uid -or $holder.NetworkSettings.Ports.'80/tcp' -or
                    !$pod.status.podIP -or $holder.NetworkSettings.Networks."winkube-$owner".IPAddress -ne $pod.status.podIP) {
                    throw 'Pod sandbox ownership, address or port mismatch'
                }
            }
            Write-Host "Verified $Count ready Pods and matching Docker containers"
            return
        }
        Start-Sleep -Seconds 1
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "Expected $Count replicas, found $($live.Count) ready and $($ids.Count) containers"
}
function Test-Forward {
    $out=Join-Path $root 'forward.log'
    $err=Join-Path $root 'forward.err'
    $proc=Start-Process -FilePath $k -WindowStyle Hidden -PassThru -ArgumentList @('port-forward','--address=127.0.0.1','deployment/nginx',':80') -RedirectStandardOutput $out -RedirectStandardError $err
    try {
        for ($n=0;$n -lt 100;$n++) {
            $line=Get-Content $out -Raw
            if ($line -match '127\.0\.0\.1:(\d+) -> 80') {
                $url="http://127.0.0.1:$($Matches[1])/"
                foreach ($probe in 1,2) {
                    $response=Invoke-WebRequest -NoProxy -TimeoutSec 8 "$url`?winkube-check=$probe"
                    if ($response.StatusCode -ne 200 -or $response.Content -notmatch 'Welcome to nginx') {throw 'Unexpected Nginx page'}
                }
                Write-Host "Two successful HTTP requests through $url"
                return
            }
            if ($proc.HasExited) {break}
            Start-Sleep -Milliseconds 200
        }
        throw 'kubectl port-forward did not start'
    } finally {
        if (!$proc.HasExited) { $proc.Kill(); $proc.WaitForExit() }
        Get-Content $err | Write-Host
    }
}

try {
    $local=$env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA=$root
        & $w create nginx --api-port 18251
    } finally { $env:LOCALAPPDATA=$local }
    if ($LASTEXITCODE) {throw 'Profile creation failed'}
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    Invoke-Cluster up --engine docker
    Invoke-Kube get nodes
    $blockedSpec=Join-Path $root 'blocked.json'
    @{apiVersion='v1';kind='Pod';metadata=@{name='unsupported';labels=@{app='unsupported'}};spec=@{containers=@(
        @{name='web';image='nginx:alpine'},@{name='invalid';image='alpine:3.22';securityContext=@{allowPrivilegeEscalation=$true}}
    )}} | ConvertTo-Json -Depth 12 | Set-Content $blockedSpec
    Invoke-Kube create -f $blockedSpec
    $limit=[DateTime]::UtcNow.AddSeconds(40)
    do {
        $blocked=Invoke-Kube get pods -l app=unsupported -o name
        if ([DateTime]::UtcNow -gt $limit) {throw 'No Pod for rejection test'}
        Start-Sleep -Milliseconds 300
    } until ($blocked)
    Invoke-Kube wait $blocked '--for=jsonpath={.status.containerStatuses[0].state.waiting.reason}=UnsupportedSpec' --timeout=40s
    if (@(Get-Instances).Count) {throw 'Unexpected container for unsupported workload'}
    Invoke-Kube delete pod unsupported
    Invoke-Kube create deployment nginx --image=nginx:alpine
    Invoke-Kube rollout status deployment/nginx --timeout=80s
    Wait-Replicas 1
    Test-Forward
    $logs=Invoke-Kube logs deployment/nginx --tail=50
    if (!($logs -match 'GET .*winkube-check=2.* 200')) {throw 'Forwarded request missing in Pod logs'}
    Write-Host 'Read port-forward access logs through kubectl'
    Invoke-Kube scale deployment/nginx --replicas=3
    Invoke-Kube rollout status deployment/nginx --timeout=80s
    Wait-Replicas 3
    $pod=(Invoke-Kube get pod -l app=nginx -o json|ConvertFrom-Json).items[0]
    $victim=$pod.status.containerStatuses[0].containerID -replace '^docker://',''
    if ($victim -notin @(Get-Instances)) {throw 'Refusing to stop an unrelated container'}
    docker kill $victim
    if ($LASTEXITCODE) { throw 'Fault injection failed' }
    $deadline=[DateTime]::UtcNow.AddSeconds(90)
    do {
        Start-Sleep 1
        $recovered=Invoke-Kube get pod $pod.metadata.name -o json|ConvertFrom-Json
        $status=$recovered.status.containerStatuses | Select-Object -First 1
        if ([DateTime]::UtcNow -gt $deadline) {throw 'Container recovery timeout'}
    } until ($status.ready -and $status.restartCount -gt 0 -and $status.containerID -ne "docker://$victim")
    if ($recovered.metadata.uid -ne $pod.metadata.uid) {throw 'Pod replaced instead of container restart'}
    Wait-Replicas 3
    Invoke-Kube scale deployment/nginx --replicas=1
    Wait-Replicas 1
    Test-Forward
    Invoke-Kube delete deployment/nginx
    Wait-Replicas 0
    Invoke-Kube create deployment nginx --image=nginx:alpine
    Wait-Replicas 1
    foreach ($cycle in 1..2) {
        $old = @(Get-Instances)
        Invoke-Cluster restart
        Invoke-Kube rollout status deployment/nginx --timeout=80s
        Wait-Replicas 1
        if ((Get-Instances) -in $old) {throw 'Expected a fresh instance after restart'}
        Test-Forward
    }
    Invoke-Cluster down
    if (@(Get-Instances).Count) {throw 'Containers survived shutdown'}
    Write-Host 'Nginx acceptance test passed.'
} catch {
    if (Test-Path "$state/winkube-worker.log.1") {Get-Content "$state/winkube-worker.log.1" -Tail 8 | Write-Host}
    if (Test-Path "$state/winkube-worker.log") {Get-Content "$state/winkube-worker.log" -Tail 15 | Write-Host}
    if (Test-Path "$state/supervisor.log") {Get-Content "$state/supervisor.log" -Tail 10 | Write-Host}
    if (Test-Path "$state/ready") {& $k get pods -o wide; & $k get events | Select-Object -Last 8}
    throw
} finally {
    try {
        if(Test-Path "$state/cluster.toml"){ Invoke-Cluster down }
        if ($owner -and @(Get-Instances).Count) {throw "Check remaining containers for isolated lab $owner"}
        if ((Test-Path $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and (Split-Path -Leaf $root) -match '^nginx-test-[0-9a-f]{32}$') {
            Remove-Item -LiteralPath $root -Recurse -Force
        }
    } finally { $env:KUBECONFIG,$env:KUBECACHEDIR=$original }
}
