#Requires -Version 7.4
# Exercise the real provider in one disposable lab. No host mounts or host commands.
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference='Stop'
if ((docker context show) -ne 'desktop-linux' -or $env:DOCKER_HOST) {throw 'Use Docker Desktop in Linux mode'}
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('hooks-test-'+[guid]::NewGuid().ToString('N'))
$state="$root/winKubeProfiles/lab-hooks"
$w=Join-Path (Resolve-Path $Bin) winkube.exe
$k=Join-Path (Resolve-Path $Bin) kubectl.exe
$old=$env:LOCALAPPDATA,$env:KUBECONFIG,$env:KUBECACHEDIR
$env:KUBECONFIG="$state/pki/admin.conf"
$env:KUBECACHEDIR="$root/cache"
$owner=$null
function Invoke-Kube {
    $out=& $k --kubeconfig $env:KUBECONFIG --request-timeout=90s @args
    if ($LASTEXITCODE) {throw "kubectl $($args[0]) failed"}
    $out
}
function Submit-Object($Object) {
    $Object | ConvertTo-Json -Depth 24 | & $k --kubeconfig $env:KUBECONFIG create -f -
    if ($LASTEXITCODE) {throw "Failed to create $($Object.metadata.name)"}
}
function New-TestPod($Name,$Container,$Spec=@{}) {
    $config=@{name='app';image='alpine:3.22';command=@('sleep','600')}
    foreach ($key in $Container.Keys) {$config[$key]=$Container[$key]}
    $pod=@{terminationGracePeriodSeconds=5;automountServiceAccountToken=$false;restartPolicy='Never';containers=@($config)}
    foreach ($key in $Spec.Keys) {$pod[$key]=$Spec[$key]}
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name=$Name};spec=$pod}
}
function Wait-Exit($Name,$Phase,$Message) {
    Invoke-Kube wait "pod/$Name" "--for=jsonpath={.status.phase}=$Phase" --timeout=65s
    $pod=Invoke-Kube get pod $Name -o json | ConvertFrom-Json
    if ([string]$pod.status.containerStatuses[0].state.terminated.message -cne $Message) {
        throw "Unexpected termination message for $Name"
    }
}
function Test-HookEvent($Name,$Reason) {
    $deadline=[DateTime]::UtcNow.AddSeconds(15)
    do {
        $events=Invoke-Kube get events --field-selector "involvedObject.name=$Name" -o json
        if ("$events" -match 'private-hook-data') {throw 'Hook output in event'}
        if ($Reason -in ($events|ConvertFrom-Json).items.reason) {return}
        Start-Sleep -Milliseconds 500
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "Missing $Reason event"
}
try {
    $env:LOCALAPPDATA=$root
    & $w create hooks --api-port 19530
    if ($LASTEXITCODE) {throw 'Profile creation failed'}
    $env:LOCALAPPDATA=$old[0]
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    & $w --state $state up --engine docker
    if ($LASTEXITCODE) {throw 'Worker startup failed'}
    Invoke-Kube wait --for=create serviceaccount/default --timeout=40s

    New-TestPod message @{command=@('sh','-c','printf complete >/dev/termination-log; echo ignored');terminationMessagePolicy='FallbackToLogsOnError'}
    New-TestPod custom @{command=@('sh','-ec','printf nonroot >/dev/termination-custom-log')
        securityContext=@{runAsUser=1001;runAsNonRoot=$true;readOnlyRootFilesystem=$true;allowPrivilegeEscalation=$false;capabilities=@{drop=@('ALL')}}
        terminationMessagePath='/dev/termination-custom-log'}
    New-TestPod fallback @{command=@('sh','-c','printf failure; exit 7');terminationMessagePolicy='FallbackToLogsOnError'}
    New-TestPod clean @{command=@('echo','ordinary output');terminationMessagePolicy='FallbackToLogsOnError'}
    Wait-Exit message Succeeded 'complete'
    Wait-Exit custom Succeeded 'nonroot'
    Wait-Exit fallback Failed 'failure'
    Wait-Exit clean Succeeded ''
    Write-Host 'Default and custom files, log fallback and successful exit passed'

    New-TestPod failed-start @{lifecycle=@{postStart=@{exec=@{command=@('sh','-c','echo private-hook-data; exit 3')}}}}
    Wait-Exit failed-start Failed ''
    Test-HookEvent failed-start FailedPostStartHook
    if (Select-String -Path "$state/winkube-worker.log" -SimpleMatch 'private-hook-data' -Quiet) {throw 'Hook data in worker log'}
    New-TestPod failed-stop @{lifecycle=@{preStop=@{exec=@{command=@('false')}}}}
    Invoke-Kube wait pod/failed-stop --for=condition=Ready --timeout=40s
    Invoke-Kube delete pod failed-stop --timeout=35s
    Test-HookEvent failed-stop FailedPreStopHook
    Write-Host 'Failed hooks, shutdown and event redaction passed'

    $hooks=@{postStart=@{exec=@{command=@('sh','-ec','echo start >>/work/history; touch /tmp/live')}}
             preStop=@{exec=@{command=@('sh','-ec','echo stop >>/work/history')}}}
    New-TestPod cycle @{lifecycle=$hooks;volumeMounts=@(@{name='work';mountPath='/work'})
        livenessProbe=@{exec=@{command=@('test','-f','/tmp/live')};periodSeconds=1;failureThreshold=1}} @{
        volumes=@(@{name='work';emptyDir=@{}});restartPolicy='Always';terminationGracePeriodSeconds=2}
    Invoke-Kube wait pod/cycle --for=condition=Ready --timeout=45s
    Invoke-Kube exec cycle '--' rm /tmp/live
    Invoke-Kube wait pod/cycle '--for=jsonpath={.status.containerStatuses[0].restartCount}=1' --timeout=65s
    Invoke-Kube wait pod/cycle --for=condition=Ready --timeout=45s
    $order=(Invoke-Kube exec cycle '--' cat /work/history) -join ','
    if ($order -cne 'start,stop,start') {throw "Unexpected hook sequence: $order"}
    Write-Host 'PostStart and PreStop ran in order across a liveness restart'

    # The API bounds sleep actions by the declared grace. Shorten the
    # deadline at deletion to verify an actual cancellation in the worker.
    $started=[Diagnostics.Stopwatch]::StartNew()
    New-TestPod slow @{lifecycle=@{postStart=@{sleep=@{seconds=4}};preStop=@{sleep=@{seconds=25}}}} @{terminationGracePeriodSeconds=25}
    Invoke-Kube wait pod/slow --for=condition=Ready --timeout=40s
    if ($started.Elapsed.TotalSeconds -lt 4) {throw 'Ready before PostStart completed'}
    $watch=[Diagnostics.Stopwatch]::StartNew()
    Invoke-Kube delete pod slow --grace-period=2 --timeout=18s
    if ($watch.Elapsed.TotalSeconds -ge 18) {throw 'Sleep exceeded the shutdown budget'}
    Test-HookEvent slow FailedPreStopHook
    New-TestPod foreign @{lifecycle=@{preStop=@{httpGet=@{port=80;host='example.invalid'}}}}
    Invoke-Kube wait pod/foreign '--for=jsonpath={.status.containerStatuses[0].state.waiting.reason}=UnsupportedSpec' --timeout=40s
    Write-Host 'Bounded sleep and custom destination rejection passed'

    & "$PSScriptRoot/hook-network.ps1"
    & "$PSScriptRoot/hook-members.ps1"
} catch {
    if (Test-Path "$state/ready") {
        & $k get pods -o wide
        & $k get events --sort-by=.metadata.creationTimestamp | Select-Object -Last 8
    }
    throw
} finally {
    $env:LOCALAPPDATA,$env:KUBECONFIG,$env:KUBECACHEDIR=$old
    if ($owner) {
        & $w --state $state down
        if ($LASTEXITCODE) {throw "Shutdown failed. Retained $root"}
        foreach ($resource in 'container','volume','image','network') {
            $options=if ($resource -eq 'container') {'-aq'} else {'-q'}
            $left=docker $resource ls $options --filter "label=io.winkube.cluster=$owner"
            if ($LASTEXITCODE -or $left) {throw "Check cleanup for $resource"}
        }
    }
    if ((Test-Path -LiteralPath $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and
        (Split-Path -Parent $root) -eq $base -and (Split-Path -Leaf $root) -match '^hooks-test-[a-f0-9]{32}$' -and
        !((Get-Item -LiteralPath $root).Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        Remove-Item -LiteralPath $root -Recurse -Force
    }
}
