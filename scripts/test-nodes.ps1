#Requires -Version 7.0
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference='Stop'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('nodes-test-'+[guid]::NewGuid().ToString('N'))
$binPath=(Resolve-Path $Bin).Path
$w=Join-Path $binPath winkube.exe
$k=Join-Path $binPath kubectl.exe
$state="$root/winKubeProfiles/lab-nodes"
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

$first='winkube-local'
$second='winkube-local-2'
$example="$PSScriptRoot/../docs/examples/nodes.yaml"
function Test-Nodes {
    Invoke-Kube wait nodes --all --for=condition=Ready --timeout=45s
    Invoke-Lab node list
    $list=(Invoke-Kube get nodes -o json|ConvertFrom-Json).items
    if($list.Count -ne 2 -or $first -notin $list.metadata.name -or $second -notin $list.metadata.name){throw 'Expected two workers'}
    if(@($list | ForEach-Object { $_.status.addresses | Where-Object type -eq InternalIP | ForEach-Object address } | Sort-Object -Unique).Count -ne 2){throw 'Duplicate node IP'}
    $reports=Invoke-Lab resources --json|ConvertFrom-Json
    if($reports.Count -ne 2 -or ($reports | Where-Object {!$_.ready -or $_.allocatable.pods -ne '4'})){throw 'Wrong worker resource reports'}
    $cpu=0
    foreach($report in $reports){
        if($report.capacity.cpu -match '^(\d+)m$'){$cpu+=[int]$Matches[1]}else{$cpu+=1000*[int]$report.capacity.cpu}
    }
    if($cpu -ne 1000*[int](docker info --format '{{.NCPU}}') -or ($reports | Where-Object { $_.capacity.pods -ne '4' })){throw 'Wrong shared CPU capacity or per-node Pod slots'}
    if((Invoke-Lab resources --node $second --json|ConvertFrom-Json).node -ne $second){throw 'Wrong node report'}
}
function Test-Spread {
    Invoke-Kube rollout status deployment/wk-spread --timeout=90s
    $pods=(Invoke-Kube get pods -l app=wk-spread -o json|ConvertFrom-Json).items
    $a=$pods|Where-Object {$_.spec.nodeName -eq $first}
    $b=$pods|Where-Object {$_.spec.nodeName -eq $second}
    $ipA=Invoke-Kube get node $first -o 'jsonpath={.status.addresses[?(@.type=="InternalIP")].address}'
    $ipB=Invoke-Kube get node $second -o 'jsonpath={.status.addresses[?(@.type=="InternalIP")].address}'
    if (!$a -or !$b -or !$ipA -or !$ipB -or $ipA -eq $ipB -or $ipA -like '127.*' -or $ipB -like '127.*' -or
        $a.status.hostIP -ne $ipA -or $b.status.hostIP -ne $ipB) {throw 'Incorrect spread or host IP'}
    foreach($pod in $pods){
        if((Invoke-Kube logs $pod.metadata.name) -ne $pod.spec.nodeName){throw 'Logs crossed nodes'}
        if((Invoke-Kube exec $pod.metadata.name '--' cat /www/index.html) -ne $pod.spec.nodeName){throw 'Exec target mismatch'}
        $id=$pod.status.containerStatuses[0].containerID -replace '^docker://',''
        $labels=(docker inspect $id|ConvertFrom-Json)[0].Config.Labels
        if($labels.'io.winkube.cluster' -ne $owner -or $labels.'io.winkube.node' -ne $pod.spec.nodeName){throw 'Runtime node ownership mismatch'}
    }
    if((Invoke-Kube exec $a.metadata.name '--' wget -T 5 -qO- "http://$($b.status.podIP):8080/") -ne $second){throw 'Cross-node IP failure'}
    $deadline=[DateTime]::UtcNow.AddSeconds(30)
    do{
        $answers=@(& $k exec $b.metadata.name -- sh -ec 'for i in 1 2 3 4; do wget -T 3 -qO- http://wk-spread/; done' 2>$null)
        if(!$LASTEXITCODE -and $first -in $answers -and $second -in $answers){break}
        if([DateTime]::UtcNow -gt $deadline){throw 'Service did not route to both nodes'}
        Start-Sleep -Milliseconds 500
    }while($true)
    Write-Host 'Replica placement, runtime ownership, logs, exec, network and Service DNS passed'
}
function New-NodeConfig($Subdir,$Name){
    $file="$root/$Name.conf"
    $cluster=@{server='https://127.0.0.1:18980';'certificate-authority'="$state/pki/ca.crt"}
    $user=@{'client-certificate'="$state/pki/$Subdir/node.crt";'client-key'="$state/pki/$Subdir/node.key"}
    @{apiVersion='v1';kind='Config';'current-context'='node';contexts=@(@{name='node';context=@{cluster='test';user='node'}})
    clusters=@(@{name='test';cluster=$cluster});users=@(@{name='node';user=$user})} | ConvertTo-Json -Depth 8 | Set-Content -LiteralPath $file
    $who=Invoke-Kube --kubeconfig $file auth whoami -o 'jsonpath={.status.userInfo.username}'
    if($who -ne "system:node:$Name"){throw 'Unexpected node identity'}
    $file
}
function Test-Storage {
    Invoke-Kube create secret generic second-only --from-literal=value=fixture
    Add-Object @{apiVersion='v1';kind='PersistentVolumeClaim';metadata=@{name='move-data'};spec=@{
        storageClassName='winkube-local';accessModes=@('ReadWriteOnce');resources=@{requests=@{storage='64Mi'}}}}
    Invoke-Kube wait pvc/move-data '--for=jsonpath={.status.phase}=Bound' --timeout=40s
    $pv=Invoke-Kube get pvc move-data -o 'jsonpath={.spec.volumeName}'
    Invoke-Lab node cordon $first
    $container=@{name='app';image='alpine:3.22';command=@('sh','-ec','test -f /data/node || echo "$NODE" > /data/node; exec sleep 600')
        env=@(@{name='NODE';valueFrom=@{fieldRef=@{fieldPath='spec.nodeName'}}},@{name='VALUE';valueFrom=@{secretKeyRef=@{name='second-only';key='value'}}})
        volumeMounts=@(@{name='data';mountPath='/data'})}
    $volumes=@(@{name='data';persistentVolumeClaim=@{claimName='move-data'}})
    $spec=@{automountServiceAccountToken=$false;terminationGracePeriodSeconds=1;containers=@($container);volumes=$volumes}
    Add-Object @{apiVersion='apps/v1';kind='Deployment';metadata=@{name='move'};spec=@{replicas=1;selector=@{matchLabels=@{app='move'}}
        template=@{metadata=@{labels=@{app='move'}};spec=$spec}}}
    Invoke-Kube rollout status deployment/move --timeout=75s
    $before=(Invoke-Kube get pods -l app=move -o json|ConvertFrom-Json).items[0]
    if($before.spec.nodeName -ne $second -or (Invoke-Kube exec $before.metadata.name '--' cat /data/node) -ne $second){throw 'Original data missing'}
    $one=New-NodeConfig worker $first
    $two=New-NodeConfig worker-2 $second
    Invoke-Kube --kubeconfig $two get secret second-only -o name
    Invoke-Kube --kubeconfig $two get pvc move-data -o name
    foreach($kind in 'secret/second-only','pvc/move-data'){
        $denied=& $k --kubeconfig $one get $kind -o name 2>&1
        if(!$LASTEXITCODE -or "$denied" -notmatch 'Forbidden'){throw "Unexpected access to $kind"}
    }
    $denied=& $k --kubeconfig $two get pods --field-selector "spec.nodeName=$first" -o name 2>&1
    if(!$LASTEXITCODE -or "$denied" -notmatch 'Forbidden'){throw 'Cross-node Pod listing permitted'}
    Write-Host 'Separate client identities and node-scoped Pod, Secret and claim reads passed'
    Invoke-Lab node uncordon $first
    $reader=@{name='reader';image='alpine:3.22';command=@('sleep','600');volumeMounts=$container.volumeMounts}
    Add-Object @{kind='Pod';apiVersion='v1';metadata=@{name='contender'};spec=@{nodeSelector=@{'kubernetes.io/hostname'=$first};volumes=$volumes;containers=@($reader);terminationGracePeriodSeconds=1}}
    Invoke-Kube wait pod/contender '--for=jsonpath={.status.containerStatuses[0].state.waiting.reason}=FailedMount' --timeout=30s
    $waiting=Invoke-Kube get pod contender -o json|ConvertFrom-Json
    if($waiting.status.containerStatuses[0].state.waiting.message -notmatch 'ReadWriteOnce' -or (docker ps -aq --filter $label --filter "label=io.winkube.pod=$($waiting.metadata.uid)")){throw 'Cross-node claim access not blocked'}
    Invoke-Kube delete pod contender --timeout=35s
    Invoke-Lab node stop $second
    $paused=Invoke-Lab resources --node $second --json|ConvertFrom-Json
    if($paused.ready -or !$paused.cordoned -or $paused.allocatable.pods -ne '0'){throw 'Stopped node still available'}
    Invoke-Kube rollout status deployment/move --timeout=75s
    $after=(Invoke-Kube get pods -l app=move -o json|ConvertFrom-Json).items[0]
    if($after.spec.nodeName -ne $first -or $after.metadata.uid -eq $before.metadata.uid -or (Invoke-Kube exec $after.metadata.name '--' cat /data/node) -ne $second){throw 'Replacement lost data or ran on wrong node'}
    Invoke-Kube --kubeconfig $one get secret second-only -o name
    Invoke-Lab restart
    $paused=Invoke-Lab resources --node $second --json|ConvertFrom-Json
    if($paused.ready -or !$paused.cordoned){throw 'Maintenance did not persist across restart'}
    Invoke-Kube rollout status deployment/move --timeout=75s
    Invoke-Lab node start $second
    Test-Nodes
    Invoke-Kube delete deployment move --cascade=foreground --timeout=45s
    Invoke-Kube delete pvc move-data --timeout=45s
    Invoke-Kube wait "pv/$pv" --for=delete --timeout=45s
    Invoke-Kube delete secret second-only
    Write-Host 'ReadWriteOnce exclusion, drain, replacement with data and node start passed'
}
try{
    $local=$env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA=$root
        & $w create nodes --api-port 18980 --nodes 2 --max-pods 4
    } finally { $env:LOCALAPPDATA=$local }
    if($LASTEXITCODE){throw 'Profile creation failed'}
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    $label="label=io.winkube.cluster=$owner"
    Invoke-Lab up --engine docker
    Test-Nodes
    $key=(Get-FileHash "$state/pki/worker-2/node.key").Hash
    Invoke-Kube apply -f $example
    Test-Spread
    Invoke-Lab restart
    Test-Nodes
    if((Get-FileHash "$state/pki/worker-2/node.key").Hash -ne $key){throw 'Node keys changed'}
    Test-Spread
    Invoke-Kube delete -f $example --cascade=foreground --timeout=50s
    Test-Storage
    $uid=Invoke-Kube get node $second -o 'jsonpath={.metadata.uid}'
    Invoke-Kube delete node $second --timeout=30s
    Invoke-Kube wait "node/$second" --for=create --timeout=30s
    Invoke-Kube wait "node/$second" --for=condition=Ready --timeout=30s
    if($uid -eq (Invoke-Kube get node $second -o 'jsonpath={.metadata.uid}')){throw 'The node did not register again'}
    Write-Host 'Deleted node registration recovered'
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
        if($owner){
            foreach($volume in @(docker volume ls -q --filter $label)){
                if($volume -match "^winkube-pvc-$owner-[0-9a-f-]{36}$"){docker volume rm $volume}
            }
        }
        if($owner -and ((docker ps -aq --filter $label) -or (docker volume ls -q --filter $label) -or (docker network ls -q --filter $label) -or (docker image ls -q --filter $label))){throw "Resources left for $owner"}
        if((Test-Path $root) -and (Resolve-Path $root).Path -eq $root -and (Split-Path -Leaf $root) -match '^nodes-test-[0-9a-f]{32}$'){Remove-Item -LiteralPath $root -Recurse -Force}
    }finally{
        $env:KUBECONFIG,$env:KUBECACHEDIR=$original
    }
}
