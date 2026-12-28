#Requires -Version 7.4
# Diagnostic controls for the local compatibility run. These are separate from
# the official suite. Use one option per Pod to isolate rejected combinations.
param([Parameter(Mandatory)][string]$Kubectl, [Parameter(Mandatory)][string]$Config)
$ErrorActionPreference = 'Stop'
$ns = 'controls-' + [guid]::NewGuid().ToString('N')
function Invoke-Control {
    $out = & $Kubectl --kubeconfig $Config --request-timeout=60s -n $ns @args
    if ($LASTEXITCODE) { throw "kubectl $($args[0]) failed" }
    $out
}
if ((Invoke-Control config view --minify -o 'jsonpath={.clusters[0].cluster.server}') -ne 'https://127.0.0.1:19420') {
    throw 'Expected isolated comparison lab'
}
$pods = [Collections.Generic.List[object]]::new()
function Add-Probe($Name, $Spec=@{}, $Options=@{}, $Volume=$null) {
    $container = @{name='app';image='registry.k8s.io/e2e-test-images/busybox:1.37.0-2'
        command=@('sh','-c','sleep 300')}
    foreach ($key in $Options.Keys) { $container[$key] = $Options[$key] }
    if ($Volume) {
        $Spec.volumes = @(@{name='input'} + $Volume)
        $container.volumeMounts = @(@{name='input';mountPath='/input';readOnly=$true})
    }
    $Spec.containers = @($container)
    $Spec.restartPolicy = 'Never'
    $pods.Add(@{apiVersion='v1';kind='Pod';metadata=@{name=$Name;namespace=$ns};spec=$Spec})
}
$source = @{name='fixture'}
Add-Probe baseline @{nodeName='winkube-local-2'}
Add-Probe server @{nodeName='winkube-local'} @{command=@('sh','-c','echo lab-ok >/tmp/index.html; exec httpd -f -p 8080 -h /tmp')}
Add-Probe seccomp @{securityContext=@{seccompProfile=@{type='RuntimeDefault'}}}
Add-Probe fs-group @{securityContext=@{fsGroup=1000}}
Add-Probe selinux @{securityContext=@{seLinuxOptions=@{level='s0'}}}
Add-Probe custom-dns @{dnsConfig=@{options=@(@{name='ndots';value='2'})}}
Add-Probe hooks -Options @{lifecycle=@{postStart=@{exec=@{command=@('true')}}}}
Add-Probe grpc -Options @{readinessProbe=@{grpc=@{port=9090}}}
Add-Probe https -Options @{readinessProbe=@{httpGet=@{port=8443;scheme='HTTPS'}}}
Add-Probe stdin -Options @{stdin=$true}
Add-Probe host-port -Options @{ports=@(@{containerPort=8050;hostPort=28050;hostIP='127.0.0.1'})}
Add-Probe local-storage -Options @{resources=@{requests=@{'ephemeral-storage'='1Mi'}}}
Add-Probe indexed-label -Options @{env=@(@{name='INDEX';valueFrom=@{fieldRef=@{fieldPath="metadata.labels['batch.kubernetes.io/job-completion-index']"}}})}
Add-Probe resource-env -Options @{env=@(@{name='LIMIT';valueFrom=@{resourceFieldRef=@{resource='limits.cpu'}}})}
Add-Probe downward -Volume @{downwardAPI=@{items=@(@{path='name';fieldRef=@{fieldPath='metadata.name'}})}}
Add-Probe projected -Volume @{projected=@{sources=@(@{configMap=$source})}}
Add-Probe mapped -Volume @{configMap=@{name='fixture';items=@(@{key='key';path='renamed'})}}
Add-Probe memory -Volume @{emptyDir=@{medium='Memory'}}
Add-Probe disk -Volume @{emptyDir=@{}}
Add-Probe limited -Volume @{emptyDir=@{sizeLimit='1Mi'}}
Add-Probe subpath @{volumes=@(@{name='input';configMap=$source})} @{volumeMounts=@(@{name='input';mountPath='/file';subPath='key'})}
Add-Probe config -Volume @{configMap=$source}
Add-Probe token @{automountServiceAccountToken=$true}
Add-Probe hosts @{hostAliases=@(@{ip='192.0.2.12';hostnames=@('alias.test')})}
Add-Probe termination -Options @{command=@('sh','-c','echo from-log; exit 7');terminationMessagePolicy='FallbackToLogsOnError'}
Invoke-Control create namespace $ns | Out-Null
try {
    Invoke-Control wait --for=create serviceaccount/default --timeout=45s | Out-Null
    Invoke-Control create configmap fixture --from-literal=key=present | Out-Null
    Invoke-Control create service clusterip fixture --tcp=80:8080 | Out-Null
    @{apiVersion='v1';kind='List';items=$pods} | ConvertTo-Json -Depth 18 | & $Kubectl --kubeconfig $Config -n $ns create -f - | Out-Null
    if ($LASTEXITCODE) { throw 'Control manifests failed' }
    $deadline = [DateTime]::UtcNow.AddSeconds(95)
    do {
        $items = (Invoke-Control get pods -o json | ConvertFrom-Json).items
        $waiting = @($items | Where-Object {
            $_.status.phase -eq 'Pending' -and 'Unschedulable' -notin $_.status.conditions.reason -and
                $_.status.containerStatuses.state.waiting.reason -notin 'UnsupportedSpec','CreateContainerConfigError'
        })
        if (!$waiting.Count -and $items.Count -eq $pods.Count) { break }
        Start-Sleep -Seconds 2
    } while ([DateTime]::UtcNow -lt $deadline)
    if ($waiting.Count -or $items.Count -ne $pods.Count) { throw 'Incomplete controls' }
    foreach ($pod in $items) {
        $status = $pod.status.containerStatuses.state
        $schedule = $pod.status.conditions | Where-Object reason -eq 'Unschedulable'
        Write-Output "$($pod.metadata.name) $($pod.status.phase) $($status.waiting.reason) $($status.waiting.message) $($schedule.message)"
    }
    Invoke-Control exec baseline '--' sh -c 'echo service_env=${FIXTURE_SERVICE_HOST:-absent}'
    Invoke-Control exec token '--' sh -c 'if test -r /var/run/secrets/kubernetes.io/serviceaccount/token; then echo token-present; else echo token-absent; fi'
    Invoke-Control exec hosts '--' sh -c 'if grep -q alias.test /etc/hosts; then echo alias-present; else echo alias-absent; fi'
    Invoke-Control exec config '--' cat /input/key
    $term = ($items | Where-Object { $_.metadata.name -eq 'termination' }).status.containerStatuses.state.terminated
    if ($term.exitCode -ne 7) { throw 'Termination control did not run' }
    Write-Output "Termination message matched: $(([string]$term.message).Trim() -eq 'from-log')"
    # Compare the API proxy with requests from another logical node. The
    # destination and the HTTP response body stay the same on all paths.
    Invoke-Control label pod server app=compat-http | Out-Null
    Invoke-Control expose pod server --port=8080 --target-port=8080 | Out-Null
    $ip = Invoke-Control get pod server -o 'jsonpath={.status.podIP}'
    $vip = Invoke-Control get service server -o 'jsonpath={.spec.clusterIP}'
    Start-Sleep -Seconds 3
    foreach ($address in $ip,$vip,'server',"server.$ns.svc.cluster.local") {
        $body = Invoke-Control exec baseline '--' wget -q -T 6 -O - "http://$($address):8080/index.html"
        if ($body -ne 'lab-ok') { throw "Failed direct connection to $address" }
        Write-Output "HTTP from client Pod to $address passed"
    }
    foreach ($target in 'pods','services') {
        $body = & $Kubectl --kubeconfig $Config --request-timeout=10s get --raw "/api/v1/namespaces/$ns/$target/server:8080/proxy/index.html" 2>&1
        Write-Output "API proxy $target exit $LASTEXITCODE $body"
    }
} finally {
    Invoke-Control delete namespace $ns --timeout=90s | Out-Null
}
