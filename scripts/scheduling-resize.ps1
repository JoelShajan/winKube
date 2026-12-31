# Use the disposable one-CPU node from test-scheduling.ps1.
function Set-ContainerBudget([string]$Name,[hashtable]$Resources) {
    $change = @{spec=@{containers=@(@{name='app';resources=$Resources})}}
    $patch = $change | ConvertTo-Json -Depth 10 -Compress
    Invoke-Kube patch pod $Name --subresource=resize --type=strategic -p $patch
}

function Wait-ResourceStatus([string]$Name,[string]$CPU) {
    Invoke-Kube wait "pod/$Name" "--for=jsonpath={.status.containerStatuses[0].resources.requests.cpu}=$CPU" --timeout=90s
    $pod = Invoke-Kube get pod $Name -o json | ConvertFrom-Json
    $member = $pod.status.containerStatuses[0]
    if ($member.allocatedResources.cpu -ne $CPU -or $pod.status.observedGeneration -ne $pod.metadata.generation -or
        ($pod.status.conditions | Where-Object type -in 'PodResizePending','PodResizeInProgress')) {
        throw "Unconfirmed resize for $Name"
    }
}

Add-LabPod occupied @{cpu='500m'}
Add-LabPod grow @{cpu='250m';memory='32Mi'}
Wait-Ready occupied
Wait-Ready grow
$initial = Invoke-Kube get pod grow -o json | ConvertFrom-Json
$id = $initial.status.containerStatuses[0].containerID
# Upstream admission rejects a request above the entire node budget.
$tooLarge = '{"spec":{"containers":[{"name":"app","resources":{"requests":{"cpu":"2"}}}]}}'
$denial = & $k patch pod grow --subresource=resize --type=strategic -p $tooLarge 2>&1
if (!$LASTEXITCODE -or "$denial" -notmatch 'allocatable') {throw 'Expected an admission denial for excessive CPU'}
Set-ContainerBudget grow @{requests=@{cpu='750m'}}
Invoke-Kube wait pod/grow '--for=jsonpath={.status.conditions[?(@.type=="PodResizePending")].reason}=Deferred' --timeout=90s
$pending = (Invoke-Kube get pod grow -o json | ConvertFrom-Json).status.containerStatuses[0]
if (!$pending.ready -or $pending.allocatedResources.cpu -ne '250m' -or $pending.resources.requests.cpu -ne '250m') {
    throw 'A pending request displaced the admitted resources'
}
Invoke-Kube delete pod occupied
Wait-ResourceStatus grow 750m
Set-ContainerBudget grow @{requests=@{cpu='500m';memory='64Mi'};limits=@{cpu='750m';memory='128Mi'}}
Wait-ResourceStatus grow 500m
$updated = Invoke-Kube get pod grow -o json | ConvertFrom-Json
$member = $updated.status.containerStatuses[0]
if ($member.containerID -ne $id -or $member.restartCount -or $updated.metadata.uid -ne $initial.metadata.uid) {
    throw 'An in-place update replaced the running attempt'
}
$actual = (docker inspect ($id -replace '^docker://','') | ConvertFrom-Json)[0]
if ($actual.Config.Labels.'io.winkube.cluster' -ne $owner -or $actual.HostConfig.CpuQuota -ne 75000 -or
    $actual.HostConfig.CpuShares -ne 512 -or $actual.HostConfig.Memory -ne 128MB) {
    throw 'Runtime limits differ from the resized Pod'
}
Set-ContainerBudget grow @{requests=@{cpu='250m'};limits=@{cpu='500m';memory='96Mi'}}
Wait-ResourceStatus grow 250m
if ((Invoke-Kube exec grow '--' cat /sys/fs/cgroup/memory.max) -ne '100663296') {throw 'Memory decrease did not reach cgroup v2'}
Invoke-Kube delete pod grow
Write-Host 'Resize admission, retry, CPU and memory updates passed'

$restartable = @{name='app';image='alpine:3.22';command=@('sleep','600')
    resources=@{requests=@{cpu='250m'}}
    resizePolicy=@(@{resourceName='cpu';restartPolicy='RestartContainer'})}
Add-Object @{apiVersion='v1';kind='Pod';metadata=@{name='restart-resize'};spec=@{
    terminationGracePeriodSeconds=1;automountServiceAccountToken=$false;containers=@($restartable)}}
Wait-Ready restart-resize
Set-ContainerBudget restart-resize @{requests=@{cpu='500m'}}
Invoke-Kube wait pod/restart-resize '--for=jsonpath={.status.containerStatuses[0].restartCount}=1' --timeout=90s
Wait-Ready restart-resize
Wait-ResourceStatus restart-resize 500m
Invoke-Kube delete pod restart-resize
Write-Host 'Explicit restart policy passed'

Invoke-Kube patch node winkube-local --subresource=status --type=merge -p '{"status":{"capacity":{"example.org/seat":"1"}}}'
Invoke-Kube wait node/winkube-local '--for=jsonpath={.status.allocatable.example\.org/seat}=1' --timeout=90s
Add-LabPod holder @{'example.org/seat'='1'}
Wait-Ready holder
Add-LabPod queued @{'example.org/seat'='1'}
Assert-Pending queued 'example.org/seat'
Add-LabPod bound @{'example.org/seat'='1'} @{nodeName='winkube-local'}
Invoke-Kube wait pod/bound '--for=jsonpath={.status.phase}=Failed' --timeout=90s
$r = Get-Summary
if ($r.requested.'example.org/seat' -ne '1' -or $r.remaining.'example.org/seat' -ne '0') {throw 'Wrong scalar reservation'}
Invoke-Kube delete pod holder bound
Wait-Ready queued
Invoke-Kube delete pod queued
Invoke-Kube patch node winkube-local --subresource=status --type=merge -p '{"status":{"capacity":{"example.org/seat":null},"allocatable":{"example.org/seat":null}}}'
Write-Host 'Extended resource advertisement, exhaustion, direct binding and release passed'
