#Requires -Version 7.0
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'),[switch]$Matrix)
$ErrorActionPreference='Stop'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('pod-test-'+[guid]::NewGuid().ToString('N'))
$binPath=(Resolve-Path $Bin).Path
$w=Join-Path $binPath winkube.exe
$k=Join-Path $binPath kubectl.exe
$state="$root/winKubeProfiles/lab-pods"
$original=$env:KUBECONFIG,$env:KUBECACHEDIR
$env:KUBECACHEDIR=Join-Path $root 'cache'
$env:KUBECONFIG="$state/pki/admin.conf"
$owner=$null
function Invoke-Kube {
    $out=& $k @args
    if($LASTEXITCODE){throw "kubectl $($args[0]) failed"}
    $out
}
function Add-TestPod($Name,$Container,$Policy='Never',$Extra=@{}){
    $spec=@{restartPolicy=$Policy;automountServiceAccountToken=$false;containers=@($Container)}+$Extra
    $doc=@{apiVersion='v1';kind='Pod';metadata=@{name=$Name};spec=$spec}
    $doc | ConvertTo-Json -Depth 20 | & $k create -f -
    if($LASTEXITCODE){throw "Cannot submit $Name"}
}
function Wait-TestPod($Name,$Phase){
    Invoke-Kube wait "pod/$Name" "--for=jsonpath={.status.phase}=$Phase" --timeout=150s
}
function Wait-NetworkRelease($Pod) {
    # The status update can precede the next sandbox inventory.
    $until = [DateTime]::UtcNow.AddSeconds(150)
    do {
        $holder = docker ps -aq --filter $label --filter "label=io.winkube.sandbox=$($Pod.metadata.uid)"
        if ($LASTEXITCODE) { throw 'Cannot list sandbox holders' }
        if (!$holder) { return }
        Start-Sleep -Seconds 1
    } while ([DateTime]::UtcNow -lt $until)
    throw "Completed Pod $($Pod.metadata.name) retained its network"
}
function Invoke-Lab {
    & $w --state $state @args
    if($LASTEXITCODE){throw "Lab command failed: $args"}
}
function Get-Pair {
    Invoke-Kube get pod wk-pair -o json | ConvertFrom-Json
}
function Wait-Pair {
    Invoke-Kube wait pod/wk-pair --for=condition=Ready --timeout=120s | Write-Host
    $pod=Get-Pair
    if (!$pod.status.podIP -or $pod.status.containerStatuses.Count -ne 2 -or
        $pod.status.initContainerStatuses.Count -ne 2 -or
        ($pod.status.initContainerStatuses | Where-Object {$_.state.terminated.exitCode -ne 0}) -or
        ($pod.status.containerStatuses | Where-Object {!$_.ready})){throw 'Incomplete Pod status'}
    $pod
}
function Test-Content($Text) {
    $result=Invoke-Kube exec wk-pair -c editor '--' wget -qO- http://127.0.0.1:8080/
    if ($result -ne $Text){throw "Unexpected page: $result"}
}
function Test-Grant($Identity,$Verb,$Resource,$Expected){
    $groups=@('--as-group=system:authenticated')
    if($Identity -like 'system:node:*'){$groups+='--as-group=system:nodes'}
    $result=& $k "--as=$Identity" @groups auth can-i $Verb $Resource
    if(($result -split ' ')[0] -ne $Expected){throw "Unexpected $Identity permission for $Verb $Resource ($result)"}
}

function Test-ReadinessGate {
    $gate='tests.winkube.local/approved'
    Add-TestPod gated @{name='app';image='alpine:3.22';command=@('sleep','300')} Never @{
        readinessGates=@(@{conditionType=$gate})
        terminationGracePeriodSeconds=1
    }
    Invoke-Kube label pod gated app=gated
    Invoke-Kube expose pod gated --port=80 --target-port=8080
    Invoke-Kube wait pod/gated --for=condition=ContainersReady --timeout=60s
    foreach($stateName in 'Missing','True','False','Unknown','True'){
        if($stateName -ne 'Missing'){
            $patch=@{status=@{conditions=@(@{type=$gate;status=$stateName})}} | ConvertTo-Json -Compress -Depth 6
            Invoke-Kube patch pod gated --subresource=status --type=strategic -p $patch
        }
        $ready=$stateName -eq 'True'
        Invoke-Kube wait pod/gated "--for=condition=Ready=$ready" --timeout=30s
        $until=[DateTime]::UtcNow.AddSeconds(25)
        do{
            $slices=Invoke-Kube get endpointslices -l kubernetes.io/service-name=gated -o json |ConvertFrom-Json
            $ep=@($slices.items.endpoints | Where-Object { $_.targetRef.name -eq 'gated' })
            if($ep.Count -eq 1 -and $ep[0].conditions.ready -eq $ready){break}
            if([DateTime]::UtcNow -gt $until){throw "Endpoint readiness disagrees with gate $stateName"}
            Start-Sleep -Milliseconds 500
        }while($true)
    }
    Invoke-Kube delete service/gated pod/gated --timeout=45s
    Write-Host 'Readiness gates agree with EndpointSlice membership'
}

$example="$PSScriptRoot/../docs/examples/pod.yaml"
try {
    $local=$env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA=$root
        & $w create pods --api-port 18851
    } finally { $env:LOCALAPPDATA=$local }
    if ($LASTEXITCODE){throw 'Cannot create profile'}
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    $label="label=io.winkube.cluster=$owner"
    Invoke-Lab up --engine docker
    Test-Grant winkube-provisioner create persistentvolumes yes
    Test-Grant winkube-provisioner list secrets no
    Test-Grant winkube-provisioner create pods no
    Test-Grant winkube-provisioner get secrets no
    Test-Grant winkube-provisioner create clusterrolebindings no
    Test-Grant system:node:winkube-local get nodes/winkube-local yes
    Test-Grant system:node:winkube-local create persistentvolumes no
    Test-Grant system:node:winkube-local delete persistentvolumes no
    Test-ReadinessGate
    Invoke-Kube apply -f $example
    Invoke-Kube wait pvc/wk-data '--for=jsonpath={.status.phase}=Bound' --timeout=45s
    $claim=Invoke-Kube get pvc wk-data -o json|ConvertFrom-Json
    $pv=$claim.spec.volumeName
    if($pv -ne "pvc-$($claim.metadata.uid)"){throw 'Wrong volume binding'}
    $pod=Wait-Pair
    if((Invoke-Kube logs wk-pair -c check) -ne 'verified' -or (Invoke-Kube logs wk-pair -c editor) -ne 'seeded'){throw 'Log stream mismatch'}
    Test-Content 'Hello from winKube'
    Invoke-Kube exec wk-pair -c web '--' sh -ec 'if touch /data/forbidden 2>/dev/null; then exit 1; fi'
    Invoke-Kube exec wk-pair -c editor '--' sh -ec 'echo saved > /data/index.html'
    Test-Content saved
    Write-Host 'Init order, shared storage, named streams and Pod loopback passed'
    $before=$pod.status.containerStatuses
    $editor=($before|Where-Object name -eq editor).containerID -replace '^docker://',''
    if($editor -notmatch '^[0-9a-f]{64}$' -or $editor -notin @(docker ps -q --no-trunc --filter $label --filter "label=io.winkube.pod=$($pod.metadata.uid)")){throw 'Unknown test container'}
    $config=(docker inspect $editor|ConvertFrom-Json)[0].HostConfig
    if($config.Privileged -or $config.NetworkMode -notlike 'container:*' -or $config.SecurityOpt -notcontains 'no-new-privileges' -or !($config.CapDrop -match '^(CAP_)?NET_RAW$')){throw 'Missing container protection'}
    docker kill $editor
    if($LASTEXITCODE){throw 'Cannot stop test container'}
    Invoke-Kube wait pod/wk-pair '--for=jsonpath={.status.containerStatuses[?(@.name=="editor")].restartCount}=1' --timeout=45s
    $after=Wait-Pair
    if($after.status.podIP -ne $pod.status.podIP -or ($after.status.containerStatuses|Where-Object name -eq web).containerID -ne ($before|Where-Object name -eq web).containerID){throw 'Restart affected another container'}
    Test-Content saved
    Write-Host 'Independent member restart passed'
    Invoke-Kube delete pod wk-pair --timeout=45s
    Invoke-Kube apply -f $example
    $new=Wait-Pair
    if($new.metadata.uid -eq $pod.metadata.uid){throw 'Pod UID did not change'}
    Test-Content saved
    Invoke-Lab down
    if(@(docker volume ls -q --filter $label).Count -ne 1){throw 'Expected only the persistent volume after shutdown'}
    # Renewal changes the TLS roots, never the storage identity.
    Invoke-Lab renew --yes
    if((Get-FileHash "$state/pki/runtime-owner.pem").Hash.Substring(0,24).ToLowerInvariant() -ne $owner){throw 'Lost runtime identity during renewal'}
    Invoke-Lab up --engine docker
    $null=Wait-Pair
    Test-Content saved
    Write-Host 'The same claim and volume data survived certificate renewal'
    Invoke-Kube delete pod wk-pair --timeout=45s
    Invoke-Kube delete pvc wk-data --timeout=45s
    Invoke-Kube wait "pv/$pv" --for=delete --timeout=45s
    if(docker volume ls -q --filter $label){throw 'Claim storage leaked'}
    Write-Host 'Pod replacement, shutdown, recovery and claim deletion passed'
    $app=@{name='app';image='alpine:3.22';command=@('echo','unexpected')}
    $bad=@{name='bad';image='alpine:3.22';command=@('sh','-c','exit 7')}
    Add-TestPod failed-init $app Never @{initContainers=@($bad)}
    Wait-TestPod failed-init Failed
    $failed=Invoke-Kube get pod failed-init -o json|ConvertFrom-Json
    if($failed.status.initContainerStatuses[0].state.terminated.exitCode -ne 7 -or $failed.status.containerStatuses[0].containerID){throw 'Failed init allowed application start'}
    $condition=$failed.status.conditions | Where-Object type -eq Initialized
    if ($condition.status -ne 'False' -or $condition.reason -ne 'ContainersNotInitialized' -or
        $failed.status.containerStatuses[0].state.waiting.reason -ne 'PodInitializing') {
        throw 'Failed init status mismatch'
    }
    Wait-NetworkRelease $failed
    Invoke-Kube delete pod failed-init
    $bad.securityContext=@{allowPrivilegeEscalation=$true}
    Add-TestPod unsafe-init $app Never @{initContainers=@($bad)}
    Invoke-Kube wait pod/unsafe-init '--for=jsonpath={.status.initContainerStatuses[0].state.waiting.reason}=UnsupportedSpec' --timeout=30s
    if(docker ps -aq --filter $label --filter 'label=io.winkube.pod'){throw 'Unexpected container after rejection'}
    Invoke-Kube delete pod unsafe-init
    Write-Host 'Init failure and elevated spec rejection passed'
    $mount=@{name='scratch';mountPath='/work'}
    $retry=@{name='retry';image='alpine:3.22';command=@('sh','-ec','if ! test -e /work/once; then touch /work/once; exit 9; fi');volumeMounts=@($mount)}
    $app.command=@('sh','-ec','cat /work/once && echo completed')
    $app.volumeMounts=@($mount)
    Add-TestPod retry-init $app OnFailure @{initContainers=@($retry);volumes=@(@{name='scratch';emptyDir=@{}})}
    Wait-TestPod retry-init Succeeded
    $retried=Invoke-Kube get pod retry-init -o json|ConvertFrom-Json
    $status=$retried.status.initContainerStatuses[0]
    if($status.restartCount -ne 1 -or $status.lastState.terminated.exitCode -ne 9 -or $retried.status.containerStatuses[0].restartCount -ne 0){throw 'Incorrect init retry accounting'}
    Wait-NetworkRelease $retried
    if ((Invoke-Kube logs retry-init -c $app.name) -ne 'completed') { throw 'Lost completed logs' }
    Invoke-Kube delete pod retry-init
    Write-Host 'Init retry and completion passed'
    Invoke-Kube apply -f $example
    $null=Wait-Pair
    Test-Content 'Hello from winKube'
    $other=Invoke-Kube get pvc wk-data -o json|ConvertFrom-Json
    if($other.metadata.uid -eq $claim.metadata.uid){throw 'Reused old claim'}
    $retained=$other.spec.volumeName
    Invoke-Kube patch "pv/$retained" --type=merge -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'
    Invoke-Kube delete pod wk-pair --timeout=45s
    Invoke-Kube delete pvc wk-data --timeout=45s
    Invoke-Kube wait "pv/$retained" '--for=jsonpath={.status.phase}=Released' --timeout=45s
    Invoke-Kube delete "pv/$retained" --timeout=45s
    if("winkube-pvc-$owner-$($other.metadata.uid)" -notin @(docker volume ls -q --filter $label)){throw 'Retained claim lost its data'}
    Write-Host 'Fresh claim identity and Retain policy passed'
} catch {
    if(Test-Path "$state/ready"){
        & $k get pods,pv,pvc -o wide
        & $k get pods -o 'jsonpath={range .items[*]}{.metadata.name}{" "}{.status.initContainerStatuses[*].state}{.status.containerStatuses[*].state}{"\n"}{end}'
        & $k get events --sort-by=.metadata.creationTimestamp | Select-Object -Last 8
    }
    if(Test-Path "$state/winkube-worker.log"){Get-Content "$state/winkube-worker.log" -Tail 12}
    throw
} finally {
    try {
        if(Test-Path "$state/cluster.toml"){Invoke-Lab down}
        if($owner){
            $volumes=@(docker volume ls -q --filter $label)
            if($LASTEXITCODE){throw 'Volume inventory failed'}
            foreach($volume in $volumes){
                if($volume -match "^winkube-pvc-$owner-[0-9a-f-]{36}$"){docker volume rm $volume}
            }
            if((docker ps -aq --filter $label) -or (docker volume ls -q --filter $label) -or (docker network ls -q --filter $label) -or (docker image ls -q --filter $label)){throw "Leaked resources for $owner"}
        }
        if((Test-Path $root) -and (Resolve-Path $root).Path -eq $root -and (Split-Path $root -Leaf) -match '^pod-test-[a-f0-9]{32}$'){Remove-Item -LiteralPath $root -Recurse -Force}
    }finally{
        $env:KUBECONFIG,$env:KUBECACHEDIR=$original
    }
}
