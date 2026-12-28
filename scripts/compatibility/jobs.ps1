#Requires -Version 7.4
# Observe normal namespace deletion without removing finalizers or editing Pod status.
param([Parameter(Mandatory)][string]$Kubectl, [Parameter(Mandatory)][string]$Config)
$ErrorActionPreference = 'Stop'
function Invoke-LabClient {
    $out = & $Kubectl --kubeconfig $Config --request-timeout=60s @args
    if ($LASTEXITCODE) { throw "kubectl $($args[0]) failed" }
    $out
}
if ((Invoke-LabClient config view --minify -o 'jsonpath={.clusters[0].cluster.server}') -ne 'https://127.0.0.1:19460') {
    throw 'Expected a disposable comparison lab'
}
$prefix = 'job-' + [guid]::NewGuid().ToString('N')
foreach ($mode in 'NonIndexed','Indexed') {
    $ns = $prefix + '-' + $mode.ToLowerInvariant()
    Invoke-LabClient create ns $ns
    Invoke-LabClient -n $ns wait --for=create serviceaccount/default --timeout=45s
    $app = @{name='app';image='registry.k8s.io/e2e-test-images/busybox:1.37.0-2';command=@('sh','-c','exit 0')}
    $body = @{apiVersion='batch/v1';kind='Job';metadata=@{name='sample';namespace=$ns};spec=@{
        completions=1;parallelism=1;completionMode=$mode
        template=@{spec=@{containers=@($app);restartPolicy='Never'}}
    }}
    $body | ConvertTo-Json -Depth 12 | & $Kubectl --kubeconfig $Config create -f -
    if ($LASTEXITCODE) { throw 'Job creation failed' }
    $deadline = [DateTime]::UtcNow.AddSeconds(50)
    do {
        $pod = (Invoke-LabClient -n $ns get pods -o json | ConvertFrom-Json).items | Select-Object -First 1
        if ($pod.status.phase -eq 'Succeeded' -or $pod.status.containerStatuses.state.waiting.reason -eq 'CreateContainerConfigError') { break }
        Start-Sleep -Seconds 1
    } while ([DateTime]::UtcNow -lt $deadline)
    if (!$pod) { throw 'Controller did not create a Pod' }
    Write-Host "$mode $($pod.status.phase) $($pod.status.containerStatuses.state.waiting.message)"
    Invoke-LabClient delete ns $ns --wait=false
    $clock = [Diagnostics.Stopwatch]::StartNew()
    while ($clock.Elapsed.TotalSeconds -lt 90) {
        if (!(Invoke-LabClient get ns $ns --ignore-not-found -o name)) { break }
        Start-Sleep -Seconds 3
    }
    if (Invoke-LabClient get ns $ns --ignore-not-found -o name) {
        Write-Host "$mode still terminating after 90 seconds"
        Invoke-LabClient -n $ns get pods -o 'custom-columns=PHASE:.status.phase,DELETE:.metadata.deletionTimestamp,FINALIZERS:.metadata.finalizers'
    } else {
        Write-Host "$mode namespace removed within $([math]::Ceiling($clock.Elapsed.TotalSeconds)) seconds"
    }
}
