#Requires -Version 7.0
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference='Stop'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('scheduling-test-'+[guid]::NewGuid().ToString('N'))
$binPath=(Resolve-Path $Bin).Path
$w=Join-Path $binPath winkube.exe
$k=Join-Path $binPath kubectl.exe
$state="$root/winKubeProfiles/lab-scheduling"
$original=$env:KUBECONFIG,$env:KUBECACHEDIR
$env:KUBECACHEDIR=Join-Path $root 'cache'
$env:KUBECONFIG="$state/pki/admin.conf"
$owner=$null
function Invoke-Kube {
    $out=& $k @args
    if($LASTEXITCODE){throw "kubectl $($args[0]) failed"}
    $out
}
function Invoke-Lab {
    & $w --state $state @args
    if($LASTEXITCODE){throw "Lab command failed: $args"}
}

function Add-Object($Document) {
    $Document | ConvertTo-Json -Depth 24 | & $k create -f -
    if($LASTEXITCODE){throw 'Manifest rejected'}
}
function Add-LabPod([string]$Name,[hashtable]$Requests=@{},[hashtable]$Extra=@{}){
    $container=@{name='app';image='alpine:3.22';command=@('sleep','600');resources=@{requests=$Requests}}
    foreach ($key in $Requests.Keys) {
        if ($key -like '*/*') {
            if (!$container.resources.limits) { $container.resources.limits = @{} }
            $container.resources.limits[$key] = $Requests[$key]
        }
    }
    $spec=@{automountServiceAccountToken=$false;terminationGracePeriodSeconds=1;containers=@($container)}+$Extra
    Add-Object @{apiVersion='v1';kind='Pod';metadata=@{name=$Name;labels=@{demo=$Name}};spec=$spec}
}
function Wait-Ready([string]$Name) {
    Invoke-Kube wait "pod/$Name" --for=condition=Ready --timeout=90s
}
function Assert-Pending([string]$Name,[string]$Reason){
    $deadline=[DateTime]::UtcNow.AddSeconds(35)
    do {
        $pod=Invoke-Kube get pod $Name -o json | ConvertFrom-Json
        if($pod.spec.nodeName){throw "$Name was scheduled unexpectedly"}
        $condition=$pod.status.conditions|Where-Object type -eq PodScheduled
        if($pod.status.phase -eq 'Pending' -and $condition.reason -eq 'Unschedulable' -and $condition.message -match $Reason){
            Write-Host "$Name blocked as expected ($Reason)"
            return
        }
        Start-Sleep -Milliseconds 500
    }while([DateTime]::UtcNow -lt $deadline)
    throw "Expected $Reason for $Name. $($condition.message)"
}
function Get-Summary {
    Invoke-Lab resources --json | ConvertFrom-Json
}
function Get-Bytes([string]$Quantity){
    if($Quantity -notmatch '^([0-9]+)(Ki|Mi|Gi|Ti)?$'){throw 'Unexpected memory quantity'}
    $unit=@{''=1;Ki=1KB;Mi=1MB;Gi=1GB;Ti=1TB}
    [long]$Matches[1]*$unit[[string]$Matches[2]]
}
function Test-Capacity {
    $info=docker info --format '{{.NCPU}} {{.MemTotal}}'
    if($LASTEXITCODE){throw 'Engine capacity unavailable'}
    $cpu,$mem=$info.Split(' ')
    $r=Get-Summary
    Invoke-Lab resources
    if(!$r.ready -or $r.node -ne 'winkube-local' -or $r.capacity.cpu -ne $cpu -or
        (Get-Bytes $r.capacity.memory) -ne [long]$mem -or $r.capacity.pods -ne '110'){throw 'Wrong provider capacity'}
    if($r.allocatable.cpu -ne '1' -or $r.allocatable.memory -ne '256Mi' -or $r.allocatable.pods -ne '3'){throw 'Wrong scheduling budget'}
}
function Test-Requests {
    Invoke-Kube apply -f "$PSScriptRoot/../docs/examples/scheduling.yaml"
    Wait-Ready reserved
    $r=Get-Summary
    if($r.requested.cpu -ne '600m' -or $r.requested.memory -ne '128Mi' -or $r.requested.pods -ne '1' -or
        $r.limits.cpu -ne '1' -or $r.limits.memory -ne '256Mi' -or $r.remaining.cpu -ne '400m' -or
        $r.remaining.memory -ne '128Mi' -or $r.remaining.pods -ne '2'){Invoke-Lab resources;throw 'Incorrect effective init or regular requests'}
    $pod=Invoke-Kube get pod reserved -o json|ConvertFrom-Json
    foreach($member in $pod.status.containerStatuses) {
        $id=$member.containerID -replace '^docker://',''
        if($id -notmatch '^[a-f0-9]{64}$'){throw 'Missing runtime ID'}
        $actual=(docker inspect $id|ConvertFrom-Json)[0]
        if($actual.Config.Labels.'io.winkube.cluster' -ne $owner -or $actual.HostConfig.CpuQuota -ne 40000 -or
            $actual.HostConfig.CpuShares -ne 204 -or $actual.HostConfig.Memory -ne 128MB){throw 'Container resource settings mismatch'}
    }
    Invoke-Kube apply -f "$PSScriptRoot/../docs/examples/waiting.yaml"
    Add-LabPod memory @{memory='129Mi'}
    Assert-Pending waiting 'Insufficient cpu'
    Assert-Pending memory 'Insufficient memory'
    Add-LabPod direct @{cpu='500m'} @{nodeName='winkube-local'}
    Invoke-Kube wait pod/direct '--for=jsonpath={.status.phase}=Failed' --timeout=30s
    $failed=Invoke-Kube get pod direct -o json|ConvertFrom-Json
    if($failed.status.reason -ne 'OutOfcpu' -or (docker ps -aq --filter $label --filter "label=io.winkube.pod=$($failed.metadata.uid)")){throw 'Direct assignment bypassed admission'}
    Invoke-Kube delete pod direct reserved --timeout=45s
    Wait-Ready waiting
    Wait-Ready memory
    Add-LabPod third
    Wait-Ready third
    Add-LabPod fourth
    Assert-Pending fourth 'Too many pods'
    Invoke-Kube delete pod third
    Wait-Ready fourth
    Invoke-Kube delete pod waiting memory fourth --timeout=45s
    if((Get-Summary).remaining.pods -ne '3'){throw 'Pod reservations not released'}
    Write-Host 'CPU, memory, Pod count, direct assignment and reservation release passed'
}
function Test-Taints {
    Invoke-Kube taint nodes winkube-local dedicated=lab:NoSchedule
    Add-LabPod blocked
    Assert-Pending blocked 'taint'
    $tolerations=@(@{key='dedicated';value='lab';effect='NoSchedule'},@{key='leave';operator='Exists';effect='NoExecute'})
    Add-LabPod allowed @{} @{tolerations=$tolerations}
    Wait-Ready allowed
    Invoke-Kube taint nodes winkube-local dedicated-
    Wait-Ready blocked
    Invoke-Kube taint nodes winkube-local soft=yes:PreferNoSchedule
    Add-LabPod soft
    Wait-Ready soft
    Invoke-Kube taint nodes winkube-local soft-
    Invoke-Kube taint nodes winkube-local leave=now:NoExecute
    Invoke-Kube wait pod/blocked pod/soft --for=delete --timeout=35s
    Wait-Ready allowed
    $reasons=Invoke-Kube get events --field-selector involvedObject.name=blocked -o 'jsonpath={.items[*].reason}'
    if($reasons -notmatch 'FailedScheduling' -or $reasons -notmatch 'TaintManagerEviction'){throw 'Missing scheduling or eviction event'}
    Invoke-Kube taint nodes winkube-local leave-
    Invoke-Kube delete pod allowed
    Write-Host 'Taints, tolerations and eviction passed'
}
function Test-Affinity {
    Add-LabPod selected @{} @{nodeSelector=@{pool='blue'}}
    Assert-Pending selected 'affinity|selector'
    Invoke-Kube label nodes winkube-local pool=blue
    Wait-Ready selected
    $rule=@{matchExpressions=@(@{key='pool';operator='In';values=@('green')})}
    $required=@{requiredDuringSchedulingIgnoredDuringExecution=@{nodeSelectorTerms=@($rule)}}
    Add-LabPod green @{} @{affinity=@{nodeAffinity=$required}}
    Assert-Pending green 'affinity|selector'
    Invoke-Kube label nodes winkube-local pool=green --overwrite
    Wait-Ready green
    $term=@{labelSelector=@{matchLabels=@{demo='selected'}};topologyKey='kubernetes.io/hostname'}
    $near=@{requiredDuringSchedulingIgnoredDuringExecution=@($term)}
    Add-LabPod peer @{} @{affinity=@{podAffinity=$near}}
    Wait-Ready peer
    Invoke-Kube delete pod green
    Add-LabPod separate @{} @{affinity=@{podAntiAffinity=$near}}
    Assert-Pending separate 'anti-affinity|anti affinity'
    Invoke-Kube delete pod selected
    Wait-Ready separate
    Invoke-Kube delete pod peer separate
    Write-Host 'Selectors, node affinity and inter-Pod affinity passed'
}
function Test-Priority {
    Add-Object @{apiVersion='scheduling.k8s.io/v1';kind='PriorityClass';metadata=@{name='lab-high'};value=1000}
    Add-LabPod low @{cpu='750m'}
    Wait-Ready low
    Add-LabPod high @{cpu='750m'} @{priorityClassName='lab-high'}
    Invoke-Kube wait pod/low --for=delete --timeout=40s
    Wait-Ready high
    if((Get-Summary).remaining.cpu -ne '250m'){throw 'Incorrect requests after preemption'}
    Invoke-Kube delete pod high
    Invoke-Kube delete priorityclass lab-high
    Write-Host 'Priority preemption and reservation transfer passed'
}
function Test-Drain {
    Invoke-Kube create deployment recover --image=alpine:3.22 '--' sleep 3600
    Invoke-Kube rollout status deployment/recover --timeout=90s
    $before=Invoke-Kube get pods -l app=recover -o 'jsonpath={.items[0].metadata.uid}'
    Invoke-Kube drain winkube-local --ignore-daemonsets --grace-period=1 --timeout=60s
    if(!(Get-Summary).cordoned){throw 'Drain lost the cordon'}
    $replacement=Invoke-Kube get pods -l app=recover -o 'jsonpath={.items[0].metadata.name}'
    Assert-Pending $replacement 'unschedulable'
    Invoke-Kube uncordon winkube-local
    Invoke-Kube rollout status deployment/recover --timeout=90s
    $after=Invoke-Kube get pods -l app=recover -o 'jsonpath={.items[0].metadata.uid}'
    if(!$before -or !$after -or $before -eq $after){throw 'Expected a replacement Pod'}
    Invoke-Kube delete deployment recover --cascade=foreground --timeout=45s
    Write-Host 'Drain, cordon and replacement scheduling passed'
}

try {
    $local=$env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA=$root
        & $w create scheduling --api-port 18960 --node-cpu-millis 1000 --node-memory-mib 256 --pods-per-core 3
    } finally { $env:LOCALAPPDATA=$local }
    if($LASTEXITCODE){throw 'Cannot create test lab'}
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    $label="label=io.winkube.cluster=$owner"
    Invoke-Lab up --engine docker
    Test-Capacity
    Test-Requests
    & "$PSScriptRoot/scheduling-resize.ps1"
    Test-Taints
    Test-Affinity
    Test-Priority
    Test-Drain
    Invoke-Lab restart
    Test-Capacity
} catch {
    if(Test-Path "$state/ready"){
        & $k get pods -o wide
        & $k get events --sort-by=.metadata.creationTimestamp | Select-Object -Last 10
        & $w --state $state resources
    }
    if(Test-Path "$state/winkube-worker.log"){Get-Content "$state/winkube-worker.log" -Tail 5}
    throw
} finally {
    try {
        if(Test-Path "$state/cluster.toml"){Invoke-Lab down}
        if($owner -and ((docker ps -aq --filter $label) -or (docker volume ls -q --filter $label) -or (docker network ls -q --filter $label) -or (docker image ls -q --filter $label))){throw "Resources left for $owner"}
        if((Test-Path $root) -and (Resolve-Path $root).Path -eq $root -and (Split-Path -Leaf $root) -match '^scheduling-test-[0-9a-f]{32}$'){Remove-Item -LiteralPath $root -Recurse -Force}
    }finally{
        $env:KUBECONFIG,$env:KUBECACHEDIR=$original
    }
}
