#Requires -Version 7.0
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference='Stop'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('metrics-test-'+[guid]::NewGuid().ToString('N'))
$binPath=(Resolve-Path $Bin).Path
$w=Join-Path $binPath winkube.exe
$k=Join-Path $binPath kubectl.exe
$state="$root/winKubeProfiles/lab-metrics"
$owner=$null
function Invoke-Kube {
    $out=& $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" @args
    if($LASTEXITCODE){throw "kubectl $($args[0]) failed"}
    $out
}
function Invoke-Lab {
    & $w --state $state @args
    if($LASTEXITCODE){throw "Lab command failed: $args"}
}

try{
    $local=$env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA=$root
        & $w create metrics --api-port 19010 --nodes 9
    } finally { $env:LOCALAPPDATA=$local }
    if($LASTEXITCODE){throw 'Profile creation failed'}
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    $label="label=io.winkube.cluster=$owner"
    Invoke-Lab up --engine docker
    # Aggregated servers consume these standard request-header settings.
    $auth=(Invoke-Kube get configmap extension-apiserver-authentication -n kube-system -o json|ConvertFrom-Json).data
    $names=@($auth.'requestheader-allowed-names'|ConvertFrom-Json)
    # Kubernetes serializes the PEM bundle with LF, including on Windows.
    $published=$auth.'requestheader-client-ca-file'.Trim() -replace '\r\n',"`n"
    $expected=(Get-Content "$state/pki/metrics/ca.crt" -Raw).Trim() -replace '\r\n',"`n"
    if($names.Count -ne 1 -or $names[0] -cne 'winkube-metrics-proxy' -or $published -cne $expected){
        throw 'Unexpected aggregation trust configuration'
    }

    Invoke-Kube wait apiservice/v1.metrics.k8s.io apiservice/v1beta1.metrics.k8s.io --for=condition=Available --timeout=45s
    $deadline=[DateTime]::UtcNow.AddSeconds(45)
    do{
        $nodes=@(Invoke-Kube top nodes --no-headers)
        if($nodes.Count -eq 9){break}
        Start-Sleep 1
    }while([DateTime]::UtcNow -lt $deadline)
    if($nodes.Count -ne 9){throw 'Expected metrics for nine nodes'}
    $manifest=Join-Path $PSScriptRoot '../docs/examples/autoscaling.yaml'
    Invoke-Kube apply -f $manifest
    Invoke-Kube rollout status deployment/wk-scale --timeout=90s
    $pod=Invoke-Kube get pods -l app=wk-scale -o 'jsonpath={.items[0].metadata.name}'
    $deadline=[DateTime]::UtcNow.AddSeconds(50)
    do{
        $response=Invoke-Kube get --raw '/apis/metrics.k8s.io/v1beta1/namespaces/default/pods?labelSelector=app%3Dwk-scale'|ConvertFrom-Json
        if($response.items.Count -eq 1){break}
        if([DateTime]::UtcNow -gt $deadline){throw 'No workload sample'}
        Start-Sleep 2
    }while($true)
    $item=$response.items[0]
    if($item.metadata.name -ne $pod -or !$item.containers[0].usage.memory -or !$item.window){throw 'Incomplete sample'}
    $none=Invoke-Kube get --raw '/apis/metrics.k8s.io/v1/namespaces/default/pods?labelSelector=app%3Dmissing'|ConvertFrom-Json
    if($none.items.Count -ne 0){throw 'Ignored label selector'}
    $other=Invoke-Kube get --raw '/apis/metrics.k8s.io/v1/namespaces/kube-system/pods'|ConvertFrom-Json
    if($other.items.Count){throw 'Metrics crossed namespaces'}
    $denied=& $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" --as=system:serviceaccount:default:default get --raw /apis/metrics.k8s.io/v1/nodes 2>&1
    if(!$LASTEXITCODE -or "$denied" -notmatch 'Forbidden'){throw 'Unexpected metrics authorization'}
    $byName=Invoke-Kube top pod $pod --containers --no-headers
    if("$byName" -notmatch 'sample'){throw 'Named container unavailable'}
    Invoke-Kube top pods -A --use-protocol-buffers=false
    Invoke-Kube top node winkube-local
    Write-Host 'Nine nodes, metrics v1 and v1beta1, protobuf, JSON, selectors and RBAC passed'
    Invoke-Kube exec $pod '--' touch /tmp/load
    Invoke-Kube wait deployment/wk-scale '--for=jsonpath={.status.readyReplicas}=3' --timeout=150s
    Invoke-Kube get hpa wk-scale
    Invoke-Kube top pods -l app=wk-scale --containers
    $hpa=Invoke-Kube get hpa wk-scale -o json|ConvertFrom-Json
    if($hpa.status.desiredReplicas -ne 3 -or $hpa.status.currentMetrics[0].resource.current.averageUtilization -le 50){throw 'Scale-up did not use measured CPU'}
    Invoke-Kube exec $pod '--' rm -f /tmp/load
    Invoke-Kube wait deployment/wk-scale '--for=jsonpath={.status.replicas}=1' --timeout=180s
    Invoke-Kube rollout status deployment/wk-scale --timeout=60s
    Invoke-Kube get hpa wk-scale
    $reasons=Invoke-Kube get events --field-selector involvedObject.kind=HorizontalPodAutoscaler -o 'jsonpath={.items[*].reason}'
    if($reasons -notmatch 'SuccessfulRescale'){throw 'Missing HPA rescale events'}
    Write-Host 'Upstream CPU HPA scaled 1 -> 3 -> 1'
    $memory='[{"op":"replace","path":"/spec/metrics","value":[{"type":"Resource","resource":{"name":"memory","target":{"type":"AverageValue","averageValue":"12Mi"}}}]}]'
    Invoke-Kube patch hpa wk-scale --type=json -p $memory
    $deadline=[DateTime]::UtcNow.AddSeconds(45)
    do {
        $active=@((Invoke-Kube get pods -l app=wk-scale -o json | ConvertFrom-Json).items | Where-Object { !$_.metadata.deletionTimestamp -and $_.status.containerStatuses[0].ready })
        if($active.Count -eq 1){break}
        Start-Sleep 1
    }while([DateTime]::UtcNow -lt $deadline)
    if($active.Count -ne 1){throw 'No stable replica after downscale'}
    $pod=$active[0].metadata.name
    Write-Host "Applying a bounded memory load to $pod"
    Invoke-Kube exec $pod '--' dd if=/dev/zero of=/dev/shm/load bs=1M count=32
    Invoke-Kube wait deployment/wk-scale '--for=jsonpath={.status.readyReplicas}=3' --timeout=150s
    Invoke-Kube top pods -l app=wk-scale
    Invoke-Kube exec $pod '--' rm -f /dev/shm/load
    Invoke-Kube wait deployment/wk-scale '--for=jsonpath={.status.replicas}=1' --timeout=180s
    Write-Host 'Upstream memory HPA scaled 1 -> 3 -> 1'
    Invoke-Kube delete -f $manifest --cascade=foreground --timeout=45s
    Invoke-Lab restart
    Invoke-Kube wait apiservice/v1.metrics.k8s.io apiservice/v1beta1.metrics.k8s.io --for=condition=Available --timeout=45s
    $empty=Invoke-Kube get --raw /apis/metrics.k8s.io/v1/pods|ConvertFrom-Json
    if($empty.items.Count){throw 'Stale metrics after deletion'}
    Invoke-Lab down
    Invoke-Lab up
    if(Invoke-Kube get apiservices -o name | Select-String 'metrics.k8s.io'){throw 'Metrics left registered without the worker'}
    Invoke-Lab down
    $cfg="$state/cluster.toml"
    $text=Get-Content $cfg -Raw
    if($text -notmatch 'nodes = 9'){throw 'Missing node setting'}
    # Request one node more than the engine can give a whole millicore.
    $excess = 1000 * [int](docker info --format '{{.NCPU}}') + 1
    if ($LASTEXITCODE -or $excess -le 1) { throw 'Cannot read engine capacity' }
    $text.Replace('nodes = 9',"nodes = $excess") | Set-Content $cfg
    $refused=& $w --state $state up --engine docker 2>&1
    if(!$LASTEXITCODE -or "$refused" -notmatch 'Pod slots' -or (Test-Path "$state/pki/worker-10")){throw "Oversized lab was not rejected before worker provisioning: $refused"}
    Write-Host 'Restart, control-plane-only discovery and oversized profile rejection passed'
 } catch {
    if(Test-Path "$state/ready"){
        & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" get apiservices | Select-String 'metrics.k8s.io'
        & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" get pods,hpa -A
        & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" get events --sort-by=.metadata.creationTimestamp | Select-Object -Last 8
    }
    foreach($name in 'winkube-worker','kube-apiserver','kube-controller-manager','supervisor'){
        if(Test-Path "$state/$name.log"){Get-Content "$state/$name.log" -Tail 6|ForEach-Object {$_.Substring(0,[math]::Min($_.Length,400))}}
    }
    throw
} finally {
        if(Test-Path "$state/cluster.toml"){Invoke-Lab down}
        if($owner -and ((docker ps -aq --filter $label) -or (docker volume ls -q --filter $label) -or (docker network ls -q --filter $label) -or (docker image ls -q --filter $label))){throw "Resources left for $owner"}
        if((Test-Path -LiteralPath $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and (Split-Path -Parent $root) -eq $base -and !((Get-Item -LiteralPath $root).Attributes -band [IO.FileAttributes]::ReparsePoint) -and (Split-Path -Leaf $root) -match '^metrics-test-[0-9a-f]{32}$'){Remove-Item -LiteralPath $root -Recurse -Force}
}
