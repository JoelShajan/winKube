#Requires -Version 7.0
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'),[switch]$Failure)
$ErrorActionPreference='Stop'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('join-test-'+[guid]::NewGuid().ToString('N'))
$binPath=(Resolve-Path $Bin).Path
$w=Join-Path $binPath winkube.exe
$k=Join-Path $binPath kubectl.exe
$state="$root/winKubeProfiles/lab-join"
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


function Submit-Object($Object){
    $Object | ConvertTo-Json -Depth 30 | & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" apply -f -
    if($LASTEXITCODE){throw 'Could not submit test object'}
}
$join="$root/agent"
$proc=$null
function Invoke-Peer {
    & $w --state $join worker @args
    if($LASTEXITCODE){throw "worker $($args[0]) failed"}
}
function Start-Peer {
    $p=Start-Process -FilePath $w -WorkingDirectory $root -PassThru -WindowStyle Hidden -RedirectStandardError "$root/peer.log" -ArgumentList '--state agent worker run wk-east --engine docker --node-cpu-millis 500 --node-memory-mib 256 --max-pods 5'
    if($p.WaitForExit(2500)){throw "Worker exited early ($($p.ExitCode))"}
    return $p
}
function Stop-Peer {
    if($proc -and !$proc.HasExited){
        Invoke-Peer stop wk-east
        if(!$proc.WaitForExit(15000) -or $proc.ExitCode){throw 'Unclean peer shutdown'}
        if(Test-Path "$join/worker.cleanup"){throw 'Successful shutdown left a cleanup record'}
    }
}
function Test-PeerPermissions {
    $identity=@('--as=system:node:wk-east','--as-group=system:authenticated','--as-group=system:nodes')
    $allowed=Invoke-Kube auth can-i list networkpolicies.networking.k8s.io --all-namespaces @identity
    if($allowed -ne 'yes'){throw 'Peer lacks policy access'}
    $forbidden=& $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" auth can-i list namespaces @identity 2>$null
    if($LASTEXITCODE -ne 1 -or ($forbidden -split ' ')[0] -ne 'no'){throw 'Unexpected peer namespace access'}
}
function Submit-Server($Name,$Node){
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name=$Name;labels=@{app=$Name}}
        spec=@{terminationGracePeriodSeconds=1;nodeSelector=@{'kubernetes.io/hostname'=$Node}
            containers=@(@{name='server';image='busybox:1.37';command=@('sh','-ec',"echo $Name; echo $Name > /tmp/index.html; exec httpd -f -p 8080 -h /tmp")})}}
    Submit-Object @{apiVersion='v1';kind='Service';metadata=@{name=$Name};spec=@{selector=@{app=$Name};ports=@(@{port=80;targetPort=8080})}}
}
function Test-Traffic($Source,$Destination){
    $ip=Invoke-Kube get pod $Destination -o 'jsonpath={.status.podIP}'
    foreach($addr in "$($ip):8080",$Destination){
        $until=[DateTime]::UtcNow.AddSeconds(25)
        do{
            $value=& $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" exec $Source -- wget -T 2 -qO- "http://$addr/" 2>$null
            if(!$LASTEXITCODE -and $value -eq $Destination){break}
            Start-Sleep -Seconds 1
        }while([DateTime]::UtcNow -lt $until)
        if($value -ne $Destination){throw "No response from $Source to $addr"}
        Write-Host "$Source reached $Destination through $addr"
    }
}
try{
    New-Item -ItemType Directory -Path $root|Out-Null
    $local=$env:LOCALAPPDATA
    try{
        $env:LOCALAPPDATA=$root
        & $w create join --api-port 19410
        if($LASTEXITCODE){throw 'Profile setup failed'}
    }finally{$env:LOCALAPPDATA=$local}
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    $label="label=io.winkube.cluster=$owner"
    Invoke-Peer request wk-east --address 127.0.0.11 --out "$root/request"
    $digest=(Get-FileHash "$root/request").Hash
    Invoke-Lab worker approve wk-east --request "$root/request" --sha256 $digest --address 127.0.0.11 --listen 127.0.0.1:19420 --out "$root/approval"
    Invoke-Peer join wk-east --approval "$root/approval" --sha256 (Get-FileHash "$root/approval").Hash
    $peerOwner=(Get-FileHash "$join/pki/worker/node.crt").Hash.Substring(0,24).ToLowerInvariant()
    foreach($s in 'admin.conf','admin.key','worker/proxy.key','ca.key','sa.key'){
        if(Test-Path "$join/pki/$s"){throw 'Privileged material on peer'}
    }
    Invoke-Lab up --engine docker
    $proc=Start-Peer
    Invoke-Kube wait node/wk-east --for=create --timeout=20s
    Invoke-Kube wait node/wk-east --for=condition=Ready --timeout=25s
    Test-PeerPermissions
    Invoke-Kube get nodes -o wide
    $node=Invoke-Kube get node wk-east -o json|ConvertFrom-Json
    if($node.status.allocatable.pods -ne 5 -or $node.status.allocatable.cpu -ne '500m' -or $node.status.addresses[0].address -ne '127.0.0.11'){throw 'Incorrect worker identity or budget'}
    Invoke-Kube wait -n kube-node-lease lease/wk-east --for=create --timeout=25s
    $lease=Invoke-Kube get lease wk-east -n kube-node-lease -o json |ConvertFrom-Json
    if($lease.spec.holderIdentity -ne 'wk-east' -or $lease.metadata.ownerReferences[0].uid -ne $node.metadata.uid){throw 'Node Lease ownership mismatch'}
    # Compare renewTime in a single process lifetime. Object changes during
    # a restart do not demonstrate periodic renewal.
    $until=[DateTime]::UtcNow.AddSeconds(30)
    do{
        Start-Sleep -Milliseconds 750
        $renewal=Invoke-Kube get lease wk-east -n kube-node-lease -o json |ConvertFrom-Json
        if($renewal.spec.renewTime -gt $lease.spec.renewTime){break}
    }while([DateTime]::UtcNow -lt $until)
    if($proc.HasExited -or $renewal.metadata.uid -ne $lease.metadata.uid -or $renewal.spec.renewTime -le $lease.spec.renewTime){throw 'Lease did not renew in one session'}
    Submit-Server east wk-east
    Submit-Server west winkube-local
    Invoke-Kube wait pod/east pod/west --for=condition=Ready --timeout=45s
    if((Invoke-Kube logs east) -notcontains 'east'){throw 'Remote log read failed'}
    Test-Traffic west east
    Test-Traffic east west
    $westID=Invoke-Kube get pod west -o 'jsonpath={.status.containerStatuses[0].containerID}'
    $eastID=Invoke-Kube get pod east -o 'jsonpath={.status.containerStatuses[0].containerID}'
    if(!(docker ps -q --filter "label=io.winkube.cluster=$peerOwner" --filter "id=$($eastID.Split('/')[-1])")){throw 'Unknown peer container owner'}
    Stop-Peer
    if(docker ps -aq --filter "label=io.winkube.cluster=$peerOwner"){throw 'Worker resources leaked'}
    if((Invoke-Kube exec west '--' cat /tmp/index.html) -ne 'west'){throw 'Local worker interrupted'}
    $proc=Start-Peer
    $until=[DateTime]::UtcNow.AddSeconds(45)
    do{
        Start-Sleep -Milliseconds 800
        $app=(Invoke-Kube get pod east -o json|ConvertFrom-Json).status.containerStatuses
        if($app -and $app[0].ready -and $app[0].containerID -ne $eastID){break}
    }while([DateTime]::UtcNow -lt $until)
    if(!$app -or !$app[0].ready -or $app[0].containerID -eq $eastID){throw 'Peer workload recovery failed'}
    if((Invoke-Kube get pod west -o 'jsonpath={.status.containerStatuses[0].containerID}') -ne $westID){throw 'Local instance replaced'}
    Test-Traffic west east
    if($Failure){
        # Kill only the parent process returned by Start-Peer. Its job must
        # close the child listener without running graceful provider teardown.
        $childId=[int]((Get-Content "$join/worker.ready" -Raw).Split(' ')[0])
        if($proc.HasExited -or $proc.Path -ne $w){throw 'Lost disposable worker identity'}
        $proc.Kill()
        if(!$proc.WaitForExit(10000)){throw 'Worker launcher did not exit'}
        Start-Sleep -Seconds 1
        if(Get-Process -Id $childId -ErrorAction SilentlyContinue){throw 'Worker outlived its launcher'}
        if(!(Test-Path "$join/worker.cleanup")){throw 'Lost cleanup record after abrupt exit'}
        Invoke-Kube wait node/wk-east '--for=jsonpath={.status.conditions[?(@.type=="Ready")].status}=Unknown' --timeout=110s
        $stopped=Invoke-Kube get lease wk-east -n kube-node-lease -o json |ConvertFrom-Json
        if((Invoke-Kube exec west '--' cat /tmp/index.html) -ne 'west'){throw 'Healthy worker unavailable after failure'}
        Start-Sleep -Seconds 12
        $readBack=Invoke-Kube get lease wk-east -n kube-node-lease -o json |ConvertFrom-Json
        if($readBack.metadata.uid -ne $stopped.metadata.uid -or $readBack.spec.renewTime -ne $stopped.spec.renewTime){throw 'Stale node still renewing'}
        $proc=Start-Peer
        Invoke-Kube wait node/wk-east --for=condition=Ready --timeout=45s
        Invoke-Kube wait pod/east --for=condition=Ready --timeout=60s
        Test-Traffic west east
        Write-Host 'Lost heartbeat and worker recovery verified. Both workers used the same Windows host.'
    }
    Invoke-Kube delete pod east west --timeout=45s
    if($Failure){
        # Leave the retired enrollment's marker for the offline recovery
        # check below. All Pods have been deleted from the disposable lab.
        if($proc.HasExited -or $proc.Path -ne $w){throw 'Lost disposable worker identity'}
        $proc.Kill()
        if(!$proc.WaitForExit(10000) -or !(Test-Path "$join/worker.cleanup")){throw 'Missing recovery record'}
    }else{Stop-Peer}
    Invoke-Kube delete node wk-east --wait=false
    # Recreate only the disposable lab's previous grant to check migration.
    Invoke-Kube delete clusterrolebinding winkube-policy-reader-wk-east
    Invoke-Kube create clusterrolebinding winkube-policy-reader-wk-east --clusterrole=winkube-policy-reader --user=system:node:wk-east
    Invoke-Lab down
    Invoke-Lab worker revoke wk-east
    $retired="$root/retired"
    $oldCA=[Text.Encoding]::ASCII.GetString([Convert]::FromBase64String((Get-Content "$root/approval" -Raw | ConvertFrom-Json).Authority)).Trim()
    if((Resolve-Path -LiteralPath $join).Path -ne "$root\agent" -or (Test-Path $retired)){throw 'Unexpected identity path'}
    Rename-Item -LiteralPath $join -NewName 'retired'
    Invoke-Peer request wk-east --address 127.0.0.11 --out "$root/renew"
    Invoke-Lab worker approve wk-east --request "$root/renew" --sha256 (Get-FileHash "$root/renew").Hash --address 127.0.0.11 --listen 127.0.0.1:19420 --out "$root/renewed"
    Invoke-Peer join wk-east --approval "$root/renewed" --sha256 (Get-FileHash "$root/renewed").Hash
    $newOwner=(Get-FileHash "$join/pki/worker/node.crt").Hash.Substring(0,24).ToLowerInvariant()
    if($peerOwner -eq $newOwner){throw 'Enrollment reused runtime scope'}
    Invoke-Lab up --engine docker
    foreach($bundle in 'node-clients.crt','node-servers.crt'){
        if((Get-Content "$state/pki/$bundle" -Raw).Contains($oldCA)){throw 'Issuer still trusted'}
    }
    $proc=Start-Peer
    Invoke-Kube wait node/wk-east --for=create --timeout=25s
    Invoke-Kube wait node/wk-east --for=condition=Ready --timeout=25s
    if((Invoke-Kube get clusterrolebinding winkube-policy-reader-wk-east -o 'jsonpath={.roleRef.name}') -ne 'winkube-peer-policy-reader'){throw 'Legacy peer grant persisted'}
    Test-PeerPermissions
    Submit-Server renewed wk-east
    Invoke-Kube wait pod/renewed --for=condition=Ready --timeout=45s
    $id=Invoke-Kube get pod renewed -o 'jsonpath={.status.containerStatuses[0].containerID}'
    $stale=Start-Process -FilePath $w -WorkingDirectory $root -PassThru -WindowStyle Hidden -RedirectStandardError "$root/stale.log" -ArgumentList '--state retired worker run wk-east --engine docker'
    if(!$stale.WaitForExit(20000)){
        & $w --state $retired worker stop wk-east
        throw 'Revoked worker remained active'
    }
    if(!$stale.ExitCode -or !(Select-String -Quiet -SimpleMatch 'worker authentication failed' -Path "$root/stale.log")){throw 'Expected revoked worker authentication failure'}
    if($Failure){
        & $w --state $retired worker stop wk-east
        if($LASTEXITCODE -or (Test-Path "$retired/worker.cleanup")){throw 'Retired worker cleanup failed'}
    }
    if((Invoke-Kube get pod renewed -o 'jsonpath={.status.containerStatuses[0].containerID}') -ne $id -or (Invoke-Kube exec renewed '--' cat /tmp/index.html) -ne 'renewed'){throw 'Stale worker affected the replacement'}
    Invoke-Kube delete pod renewed --timeout=30s
    Write-Host 'Enrollment, identity, logs, exec, network, restart and revocation passed on one PC.'
}catch{
    if(Test-Path "$root/peer.log"){Get-Content "$root/peer.log" -Tail 6}
    foreach($file in 'winkube-worker','supervisor'){if(Test-Path "$state/$file.log"){Get-Content "$state/$file.log" -Tail 5}}
    if(Test-Path "$state/ready"){
        & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" get pods -o wide
        & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" get events |Select-Object -Last 6
    }
    throw
}finally{
    Stop-Peer
    foreach($dir in "$root/agent","$root/retired"){
        if(Test-Path "$dir/worker.cleanup"){
            & $w --state $dir worker stop wk-east
            if($LASTEXITCODE){throw 'Could not clean up the disposable worker'}
        }
    }
    if(Test-Path "$state/cluster.toml"){Invoke-Lab down}
    foreach($id in @($owner,$peerOwner,$newOwner)){
      $label="label=io.winkube.cluster=$id"
      if($id -and ((docker ps -aq --filter $label) -or (docker volume ls -q --filter $label) -or (docker network ls -q --filter $label) -or (docker image ls -q --filter $label))){throw "Resources left for $id"}
    }
    if((Test-Path -LiteralPath $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and (Split-Path -Parent $root) -eq $base -and !((Get-Item -LiteralPath $root).Attributes -band [IO.FileAttributes]::ReparsePoint) -and (Split-Path -Leaf $root) -match '^join-test-[0-9a-f]{32}$'){Remove-Item -LiteralPath $root -Recurse -Force}
}
