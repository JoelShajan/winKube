function Test-Discovery {
    # Check discovery directly so removing the original v1 registration cannot
    # hide a version that the upstream server actually provides.
    $direct = & $k --kubeconfig "$pki/experiment.conf" --server=https://127.0.0.1:19366 --tls-server-name=winkube-metrics.kube-system.svc --certificate-authority="$pki/metrics/ca.crt" --request-timeout=5s get --raw /apis/metrics.k8s.io
    if ($LASTEXITCODE -or (($direct | ConvertFrom-Json).versions.version -join ',') -ne 'v1beta1') {
        throw 'Unexpected upstream API discovery'
    }
    $versions = (Invoke-Kube get --raw /apis/metrics.k8s.io | ConvertFrom-Json).versions.version
    if (@($versions).Count -ne 1 -or $versions -ne 'v1beta1') { throw "Unexpected versions $versions" }
    $missing = & $k --kubeconfig "$pki/admin.conf" get --raw '/apis/metrics.k8s.io/v1/nodes' 2>&1
    if (!$LASTEXITCODE -or "$missing" -notmatch 'NotFound|not find') { throw 'Expected v1 to be absent' }
    $denied = & $k --kubeconfig "$pki/admin.conf" --as=system:serviceaccount:default:default get --raw "$api/nodes" 2>&1
    if (!$LASTEXITCODE -or "$denied" -notmatch 'Forbidden') { throw 'Unexpected metrics permission' }
    if ((Invoke-Kube get --raw "$api/namespaces/kube-system/pods" | ConvertFrom-Json).items.Count) { throw 'Cross-namespace result' }
    if ((Invoke-Kube get --raw "$api/pods?labelSelector=app%3Dmissing" | ConvertFrom-Json).items.Count) { throw 'Label filter ignored' }
    $byName = Invoke-Kube top pod $pod --containers --no-headers
    if ("$byName" -notmatch 'sample') { throw 'Missing container sample' }
    Invoke-Kube top pods -A --use-protocol-buffers=false
    Invoke-Kube top nodes
    $nodes = (Invoke-Kube get --raw "$api/nodes" | ConvertFrom-Json).items
    $assigned = Invoke-Kube get pod $pod -o 'jsonpath={.spec.nodeName}'
    if ($nodes.Count -ne 1 -or $assigned -notin $nodes.metadata.name) { throw 'Unexpected active node set' }
    Write-Host "Candidate reported $($nodes.Count) of nine nodes with one workload"
    $server.Refresh()
    $source.Refresh()
    Write-Host "Working set MiB: server $([math]::Round($server.WorkingSet64/1MB,1)), test adapter $([math]::Round($source.WorkingSet64/1MB,1))"
    Write-Host 'Discovery, authorization, namespace, selector and kubectl top checks passed'
}

function Test-IdleNode {
    # Use an idle Node and its corresponding loopback endpoint. Verify the
    # source before comparing upstream NodeMetrics with kubectl's presentation.
    $assigned = Invoke-Kube get pod $pod -o 'jsonpath={.spec.nodeName}'
    $target = if ($assigned -eq 'winkube-local-9') { 8 } else { 9 }
    $node = "winkube-local-$target"
    $url = "https://127.0.0.$($target):19365"
    $zero = & $k --kubeconfig "$pki/experiment.conf" --server=$url --certificate-authority="$pki/scrape-ca.crt" --request-timeout=5s get --raw /metrics/resource
    if ($LASTEXITCODE -or "$zero" -notmatch 'node_cpu_usage_seconds_total 0\.000000000 ' -or "$zero" -notmatch 'node_memory_working_set_bytes 0 ') {
        throw 'Missing idle counters'
    }
    $containers = foreach ($name in 'main','sidecar') {
        @{name=$name;image='alpine:3.22';command=@('sleep','300');securityContext=@{runAsUser=65534;allowPrivilegeEscalation=$false;capabilities=@{drop=@('ALL')}}}
    }
    $fixture = @{apiVersion='v1';kind='Pod';metadata=@{name='pair'};spec=@{
        containers=$containers;nodeName=$node;automountServiceAccountToken=$false;terminationGracePeriodSeconds=1}}
    $fixture | ConvertTo-Json -Depth 10 | & $k --kubeconfig "$pki/admin.conf" create -f -
    if ($LASTEXITCODE) { throw 'Cannot create two-container fixture' }
    Invoke-Kube wait pod/pair --for=condition=Ready --timeout=60s
    $deadline = [DateTime]::UtcNow.AddSeconds(50)
    do {
        $active = (Invoke-Kube get --raw "$api/nodes" | ConvertFrom-Json).items
        $pair = (Invoke-Kube get --raw "$api/pods" | ConvertFrom-Json).items | Where-Object { $_.metadata.name -eq 'pair' }
        if ($node -in $active.metadata.name -and ($pair.containers.name | Sort-Object) -join ',' -eq 'main,sidecar') { break }
        if ([DateTime]::UtcNow -gt $deadline) { throw 'No measurements for the activated node and both containers' }
        Start-Sleep -Seconds 2
    } while ($true)
    Invoke-Kube top pod pair --containers
    Invoke-Kube delete pod pair --timeout=45s
    $deadline = [DateTime]::UtcNow.AddSeconds(40)
    do {
        $active = (Invoke-Kube get --raw "$api/nodes" | ConvertFrom-Json).items
        if ($active.Count -eq 1 -and $active[0].metadata.name -eq $assigned) { break }
        if ([DateTime]::UtcNow -gt $deadline) { throw 'Node retained data after returning to idle' }
        Start-Sleep -Seconds 2
    } while ($true)
    Write-Host "Verified $node returned zero counters, appeared with two containers and disappeared on idle"
}

function Test-Scaling {
    foreach ($resource in 'cpu','memory') {
        if ($resource -eq 'memory') {
            $memory = '[{"op":"replace","path":"/spec/metrics","value":[{"type":"Resource","resource":{"name":"memory","target":{"type":"AverageValue","averageValue":"12Mi"}}}]}]'
            Invoke-Kube patch hpa wk-scale --type=json -p $memory
        }
        $active = @((Invoke-Kube get pods -l app=wk-scale -o json | ConvertFrom-Json).items | Where-Object { !$_.metadata.deletionTimestamp -and $_.status.containerStatuses[0].ready })
        if ($active.Count -ne 1) { throw 'Expected one ready Pod' }
        $name = $active[0].metadata.name
        if ($resource -eq 'cpu') {
            Invoke-Kube exec $name '--' touch /tmp/load
        } else {
            Invoke-Kube exec $name '--' dd if=/dev/zero of=/dev/shm/load bs=1M count=32
        }
        Invoke-Kube wait deployment/wk-scale '--for=jsonpath={.status.readyReplicas}=3' --timeout=150s
        $hpa = Invoke-Kube get hpa wk-scale -o json | ConvertFrom-Json
        $metric = $hpa.status.currentMetrics[0].resource
        if ($hpa.status.desiredReplicas -ne 3 -or $metric.name -ne $resource -or !$metric.current.averageValue) {
            throw "Missing $resource HPA decision"
        }
        Invoke-Kube get hpa wk-scale
        Invoke-Kube top pods -l app=wk-scale
        Invoke-Kube exec $name '--' rm -f /tmp/load /dev/shm/load
        Invoke-Kube wait deployment/wk-scale '--for=jsonpath={.status.replicas}=1' --timeout=180s
        Invoke-Kube rollout status deployment/wk-scale --timeout=60s
        Write-Host "Candidate $resource HPA scaled 1 -> 3 -> 1"
    }
}

function Test-Recovery {
    $remaining = (Invoke-Kube get pods -l app=wk-scale -o json | ConvertFrom-Json).items | Where-Object { !$_.metadata.deletionTimestamp -and $_.status.containerStatuses[0].ready }
    $pod = $remaining.metadata.name
    Stop-Fixture $server
    $offline = & $k --kubeconfig "$pki/admin.conf" --request-timeout=8s get --raw "$api/pods" 2>&1
    if (!$LASTEXITCODE) { throw 'The built-in server masked the outage' }
    Invoke-Kube get --raw /readyz
    Start-Candidate
    Wait-Sample
    Invoke-Kube top pod $pod
    Write-Host 'Loss and restart of the candidate verified'
}
