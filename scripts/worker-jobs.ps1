#Requires -Version 7.4
# Test only the disposable profile created by test-worker-fields.ps1.
param([Parameter(Mandatory)][string]$Kubectl,[Parameter(Mandatory)][string]$Config)
$ErrorActionPreference='Stop'
function Invoke-JobClient {
    $result=& $Kubectl --kubeconfig $Config --request-timeout=100s @args
    if ($LASTEXITCODE) { throw "kubectl $($args[0]) failed" }
    $result
}
if ((Invoke-JobClient config view --minify -o 'jsonpath={.clusters[0].cluster.server}') -ne 'https://127.0.0.1:19510') { throw 'Expected field test profile' }
$ns='job-'+[guid]::NewGuid().ToString('N')
function Submit-Job($Name,$Command) {
    $container=@{name='task';image='alpine:3.22';command=@('sh','-ec',$Command)
        securityContext=@{capabilities=@{drop=@('ALL')};allowPrivilegeEscalation=$false}}
    $body=@{apiVersion='batch/v1';kind='Job';metadata=@{name=$Name;namespace=$ns};spec=@{
        completions=3;parallelism=2;completionMode='Indexed';backoffLimitPerIndex=1
        template=@{spec=@{containers=@($container);restartPolicy='Never';terminationGracePeriodSeconds=1
            securityContext=@{runAsNonRoot=$true;runAsUser=1001;seccompProfile=@{type='RuntimeDefault'}}}}
    }}
    $body | ConvertTo-Json -Depth 16 | & $Kubectl --kubeconfig $Config create -f -
    if ($LASTEXITCODE) {throw 'Job creation failed'}
}
Invoke-JobClient create ns $ns
Invoke-JobClient -n $ns wait --for=create serviceaccount/default --timeout=45s
Submit-Job complete 'test -n "$JOB_COMPLETION_INDEX"; echo "$JOB_COMPLETION_INDEX"'
Invoke-JobClient -n $ns wait job/complete --for=condition=Complete --timeout=90s
$pods=(Invoke-JobClient -n $ns get pods -l job-name=complete -o json | ConvertFrom-Json).items
if ($pods.Count -ne 3) {throw 'Unexpected Job Pod count'}
$indexes=foreach ($pod in $pods) {
    $index=$pod.metadata.labels.'batch.kubernetes.io/job-completion-index'
    if ($pod.status.phase -ne 'Succeeded' -or (Invoke-JobClient -n $ns logs $pod.metadata.name) -cne $index) {throw 'Wrong completion index'}
    $index
}
if (($indexes | Sort-Object) -join ',' -ne '0,1,2') {throw 'Missing or duplicate index'}
Submit-Job partial 'test "$JOB_COMPLETION_INDEX" != 1'
Invoke-JobClient -n $ns wait job/partial --for=condition=Failed --timeout=95s
$job=Invoke-JobClient -n $ns get job partial -o json | ConvertFrom-Json
if ($job.status.completedIndexes -ne '0,2' -or $job.status.failedIndexes -ne '1' -or $job.status.failed -lt 2) {throw 'Per-index backoff mismatch'}
Submit-Job active 'sleep 180'
Invoke-JobClient -n $ns wait --for=create '--selector=job-name=active' pods --timeout=40s
Invoke-JobClient -n $ns wait --for=condition=Ready '--selector=job-name=active' pods --timeout=45s
Invoke-JobClient delete ns $ns --wait=false
# A per-index retry can keep a Job tracking finalizer while the terminating
# namespace prevents a replacement. Only the owning controller may clear it.
$deadline=[DateTime]::UtcNow.AddSeconds(35)
do {
    $pending=(Invoke-JobClient -n $ns get pods -l job-name=active -o json | ConvertFrom-Json).items
    if (!$pending.Count -or !($pending | Where-Object { $_.status.phase -ne 'Failed' })) { break }
    Start-Sleep -Seconds 1
} while ([DateTime]::UtcNow -lt $deadline)
if ($pending.Count) {
    foreach ($p in $pending) {
        if ($p.status.phase -ne 'Failed' -or !$p.metadata.deletionTimestamp -or
            'batch.kubernetes.io/job-tracking' -notin $p.metadata.finalizers) {throw 'Unexpected terminating Job state'}
    }
    Write-Host 'Terminating Pods accounted for. Deleting their Job through the API.'
    Invoke-JobClient -n $ns delete job active --ignore-not-found --cascade=background --timeout=60s
}
if (Invoke-JobClient get ns $ns --ignore-not-found -o name) {
    Invoke-JobClient wait --for=delete "namespace/$ns" --timeout=75s
}
Write-Host 'Indexed completion, failed index, retry and explicit cleanup passed'
