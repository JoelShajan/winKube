# Exercise the Job controller with ordinary containers on a private node
# filesystem. These checks are independent of the upstream privileged Jobs.
function New-PolicyJob($Name,$Command,$Rule) {
    $template = @{restartPolicy='Never';terminationGracePeriodSeconds=1;automountServiceAccountToken=$false
        nodeSelector=@{'kubernetes.io/hostname'=$primary}
        volumes=@(@{name='data';hostPath=@{path="/tmp/$Name";type='DirectoryOrCreate'}})
        containers=@(@{name='task';image=$image;securityContext=$private;command=@('sh','-ec',$Command)
            volumeMounts=@(@{name='data';mountPath='/data'})})}
    $spec = @{template=@{spec=$template};backoffLimit=1;podFailurePolicy=@{rules=@($Rule)}}
    Submit-Object @{apiVersion='batch/v1';kind='Job';metadata=@{name=$Name};spec=$spec}
}
New-PolicyJob stop-early 'touch /data/started; exit 42' @{
    action='FailJob';onExitCodes=@{operator='In';values=@(42)}}
Invoke-Kube wait job/stop-early --for=condition=Failed --timeout=90s
$failed = Invoke-Kube get job stop-early -o json | ConvertFrom-Json
if (($failed.status.conditions | Where-Object type -eq Failed).reason -ne 'PodFailurePolicy') {
    throw 'Exit code did not trigger the failure policy'
}
Invoke-Kube delete job stop-early --timeout=45s

New-PolicyJob ignore-eviction 'if test -f /data/started; then exit 0; fi; touch /data/started; exec sleep 600' @{
    action='Ignore';onPodConditions=@(@{type='DisruptionTarget';status='True'})}
Invoke-Kube wait --for=create pod -l job-name=ignore-eviction --timeout=45s
Invoke-Kube wait --for=condition=Ready pod -l job-name=ignore-eviction --timeout=90s
$name = Invoke-Kube get pod -l job-name=ignore-eviction -o 'jsonpath={.items[0].metadata.name}'
Invoke-Kube exec $name '--' test -f /data/started
$eviction = @{apiVersion='policy/v1';kind='Eviction';metadata=@{name=$name;namespace='default'}}
$eviction | ConvertTo-Json | & $k --kubeconfig $env:KUBECONFIG create --raw "/api/v1/namespaces/default/pods/$name/eviction" -f -
if ($LASTEXITCODE) { throw 'Eviction failed' }
Invoke-Kube wait job/ignore-eviction --for=condition=Complete --timeout=90s
$job = Invoke-Kube get job ignore-eviction -o json | ConvertFrom-Json
if ($job.status.failed -or $job.status.succeeded -ne 1) { throw 'Eviction counted as a failure' }
Invoke-Kube delete job ignore-eviction --timeout=45s
Write-Host 'Ordinary Job exit policy and eviction with node-local data passed'
