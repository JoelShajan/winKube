#Requires -Version 7.0
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference='Stop'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('cri-test-'+[guid]::NewGuid().ToString('N'))
$binPath=(Resolve-Path $Bin).Path
$w=Join-Path $binPath winkube.exe
$k=Join-Path $binPath kubectl.exe
$state="$root/winKubeProfiles/lab-cri"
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
function Wait-Reason($Pod) {
    $until=[DateTime]::UtcNow.AddSeconds(30)
    do {
        $s=(Invoke-Kube get pod $Pod -o json | ConvertFrom-Json).status
        if($s.containerStatuses -and $s.containerStatuses[0].state.waiting.reason -eq 'UnsupportedSpec'){return}
        Start-Sleep -Milliseconds 500
    } while([DateTime]::UtcNow -lt $until)
    throw "Expected UnsupportedSpec on $Pod"
}
$server=$null
$pipe='npipe://./pipe/'+(Split-Path -Leaf $root)
try {
    New-Item -ItemType Directory -Path $root | Out-Null
    $local=$env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA=$root
        & $w create cri --network runtime --api-port 19040 --cri-endpoint $pipe --cri-image-endpoint "$pipe-images" --cri-handler lab --node-cpu-millis 1000 --node-memory-mib 512 --max-pods 4
        if($LASTEXITCODE){throw 'Profile setup failed'}
    } finally { $env:LOCALAPPDATA=$local }
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    $label="label=io.winkube.cluster=$owner"
    Invoke-Lab up
    $before=Get-Content "$state/ready" -Raw
    & $w --state $state up --engine docker 2>&1 | Out-Null
    if(!$LASTEXITCODE -or (Get-Content "$state/ready" -Raw) -ne $before){throw 'Incompatible network changed the running control plane'}
    & $w --state $state up --engine cri 2>&1 | Out-Null
    if(!$LASTEXITCODE -or (Get-Content "$state/ready" -Raw) -ne $before){throw 'Failed runtime switch changed the running control plane'}
    Invoke-Kube get --raw=/readyz
    $cgo=$env:CGO_ENABLED
    $toolchain=$env:GOTOOLCHAIN
    Push-Location "$PSScriptRoot/../upstream"
    try {
        $env:GOTOOLCHAIN='go1.26.10'
        $env:CGO_ENABLED='0'
        go build -trimpath -mod=readonly -buildvcs=false -ldflags '-s -w' -o "$root/fixture.exe" ./test/cripipe
        if($LASTEXITCODE){throw 'CRI test server build failed'}
    } finally {
        Pop-Location
        $env:CGO_ENABLED=$cgo
        $env:GOTOOLCHAIN=$toolchain
    }
    Copy-Item -LiteralPath "$binPath/winkube-netd" -Destination $root
    $server=Start-Process -FilePath "$root/fixture.exe" -WorkingDirectory $root -WindowStyle Hidden -PassThru -RedirectStandardError "$root/fixture.log"
    $until=[DateTime]::UtcNow.AddSeconds(55)
    while(!(Test-Path "$root/ready")){
        if($server.HasExited -or [DateTime]::UtcNow -gt $until){throw 'CRI test server failed to start'}
        Start-Sleep -Milliseconds 250
    }
    $caps=Invoke-Lab capabilities --engine cri | ConvertFrom-Json
    $f=$caps.features
    if ($f.Privileged -or $f.SELinux -or $f.SELinuxRelabel -or $f.HostPath -or 'kernel.shm_rmid_forced' -notin $f.Sysctls) {throw 'Unexpected CRI isolation capabilities'}
    if($caps.network -ne 'runtime' -or $caps.runtime -ne 'pipe-lab' -or !$f.CRILogFiles -or !$f.ResourceMetrics -or !$f.Exec -or $f.TCP -or $f.InteractiveExec -or $f.Volume -or $f.IdentityFiles -or $f.ClusterEgress -or $f.Services -or $f.NetworkPolicy -or $f.MultiNode){throw 'Wrong capabilities'}
    Invoke-Lab up --engine cri
    if(Invoke-Kube get storageclass winkube-local --ignore-not-found -o name){throw 'Unexpected local provisioner'}
    $node=(Invoke-Kube get node winkube-local -o json | ConvertFrom-Json).status
    if($node.nodeInfo.containerRuntimeVersion -ne 'pipe-lab://cri-v1' -or $node.allocatable.pods -ne 4){throw 'Incorrect runtime or node budget'}
    Invoke-Kube wait serviceaccount/default --for=create --timeout=30s
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name='sample';labels=@{app='sample'}}
        spec=@{automountServiceAccountToken=$false;terminationGracePeriodSeconds=1;securityContext=@{seccompProfile=@{type='RuntimeDefault'};sysctls=@(@{name='kernel.shm_rmid_forced';value='1'})}
            initContainers=@(@{name='init';image='alpine:3.22';command=@('sh','-c','echo preparing; echo initialized')},
                @{name='companion';image='alpine:3.22';restartPolicy='Always';command=@('sleep','600')})
            containers=@(@{name='app';image='alpine:3.22';resources=@{requests=@{cpu='100m'}};ports=@(@{containerPort=8080});command=@('sh','-c','echo started; echo diagnostic >&2; exec sleep 600')
                env=@(@{name='POD_IP';valueFrom=@{fieldRef=@{fieldPath='status.podIP'}}})
                lifecycle=@{postStart=@{exec=@{command=@('touch','/tmp/started-by-hook')}}}
                readinessProbe=@{exec=@{command=@('test','-f','/tmp/started-by-hook')};periodSeconds=2}})}}
    Invoke-Kube wait pod/sample --for=condition=Ready --timeout=65s
    $pod=Invoke-Kube get pod sample -o json | ConvertFrom-Json
    if (!$pod.status.podIP -or (Invoke-Kube exec sample -c app '--' printenv POD_IP) -ne $pod.status.podIP) {throw 'CRI sandbox address mismatch'}
    if((Invoke-Kube exec sample -c app '--' echo exec-ok) -ne 'exec-ok'){throw 'ExecSync failed'}
    if ((Invoke-Kube exec sample -c app '--' cat /proc/sys/kernel/shm_rmid_forced) -ne '1') {throw 'CRI sandbox sysctl missing'}
    if (!$pod.status.initContainerStatuses[1].started) {throw 'CRI sidecar did not start'}
    Invoke-Kube patch pod sample --subresource=resize --type=strategic -p '{"spec":{"containers":[{"name":"app","resources":{"requests":{"cpu":"250m"},"limits":{"cpu":"500m"}}}]}}'
    Invoke-Kube wait pod/sample '--for=jsonpath={.status.containerStatuses[0].resources.requests.cpu}=250m' --timeout=65s
    $resized=Invoke-Kube get pod sample -o json | ConvertFrom-Json
    if ($resized.status.containerStatuses[0].containerID -ne $pod.status.containerStatuses[0].containerID -or
        (Invoke-Kube exec sample -c app '--' cat /sys/fs/cgroup/cpu.max) -ne '50000 100000') {throw 'CRI resize did not reach the same container'}
    $patch=@{spec=@{ephemeralContainers=@(@{name='inspect';image='alpine:3.22';command=@('sleep','600')})}} | ConvertTo-Json -Depth 10 -Compress
    Invoke-Kube patch pod sample --subresource=ephemeralcontainers --type=merge -p $patch
    Invoke-Kube wait pod/sample '--for=jsonpath={.status.ephemeralContainerStatuses[0].state.running}' --timeout=65s
    if ((Invoke-Kube exec sample -c inspect '--' echo debug-ok) -ne 'debug-ok') {throw 'CRI debugger exec failed'}
    # Readiness and log delivery are independent. Check tail order with
    # stdout only. Docker may multiplex stdout and stderr in either order.
    $until=[DateTime]::UtcNow.AddSeconds(15)
    do{
        $init=@(Invoke-Kube logs sample -c init)
        $app=@(Invoke-Kube logs sample -c app)
        if($init.Count -ge 2 -and $app.Count -ge 2){break}
        Start-Sleep -Milliseconds 250
    }while([DateTime]::UtcNow -lt $until)
    if(($init -join ',') -ne 'preparing,initialized'){throw "Incomplete init output ($($init.Count) lines)"}
    if((Invoke-Kube logs sample -c init --tail=1) -ne 'initialized'){throw 'Wrong final line in the init stdout stream'}
    if($app.Count -ne 2 -or 'started' -notin $app -or 'diagnostic' -notin $app){throw "Missing app stdout or stderr ($($app.Count) lines)"}
    if((Invoke-Kube logs sample -c app --tail=1) -ne $app[-1]){throw 'App tail differs from the recorded order'}
    Write-Host 'Verified both streams and single-stream tail order'
    $until=[DateTime]::UtcNow.AddSeconds(50)
    do {
        $usage=& $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" top pod sample 2>$null
        if(!$LASTEXITCODE -and $usage -match 'sample'){break}
        Start-Sleep -Seconds 2
    } while([DateTime]::UtcNow -lt $until)
    if(!($usage -match 'sample')){throw 'Missing CRI metrics'}
    $usage
    # Verify that the user-facing kubectl wrapper preserves the separator.
    if((Invoke-Lab kubectl --cache-dir "$root/cache" exec sample -c app '--' uname -m) -ne 'x86_64'){throw 'kubectl wrapper failed'}
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name='identity'};spec=@{
        containers=@(@{name='app';image='alpine:3.22';command=@('true')})}}
    Wait-Reason identity
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name='selinux'};spec=@{
        automountServiceAccountToken=$false
        securityContext=@{seLinuxOptions=@{level='s0'}}
        containers=@(@{name='app';image='example.invalid/unavailable:test';imagePullPolicy='Never'})}}
    Wait-Reason selinux
    $reason=Invoke-Kube get pod selinux -o jsonpath='{.status.containerStatuses[0].state.waiting.message}'
    if ($reason -notmatch 'SELinux') {throw 'Missing SELinux diagnostic'}
    Invoke-Kube delete pod selinux
    Invoke-Kube delete pod identity
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name='storage'};spec=@{automountServiceAccountToken=$false;volumes=@(@{name='cache';emptyDir=@{}})
        containers=@(@{name='app';image='alpine:3.22';volumeMounts=@(@{name='cache';mountPath='/cache'})})}}
    Wait-Reason storage
    Invoke-Kube delete pod storage --ignore-not-found
    Submit-Object @{apiVersion='v1'; kind='Pod'; metadata=@{name='node-storage'}; spec=@{
        automountServiceAccountToken=$false
        volumes=@(@{name='local';hostPath=@{path='/tmp/fixture';type='DirectoryOrCreate'}})
        containers=@(@{name='app';image='alpine:3.22';command=@('true')
            volumeMounts=@(@{name='local';mountPath='/work'})})}}
    Wait-Reason node-storage
    Invoke-Kube delete pod node-storage
    Submit-Object @{apiVersion='networking.k8s.io/v1';kind='NetworkPolicy';metadata=@{name='block'};spec=@{podSelector=@{matchLabels=@{app='sample'}};policyTypes=@('Ingress')}}
    Wait-Reason sample
    if(docker ps -q --filter $label --filter "label=io.kubernetes.pod.uid=$($pod.metadata.uid)"){throw 'Selected member still running'}
    Invoke-Kube delete networkpolicy block
    Invoke-Kube wait pod/sample --for=condition=Ready --timeout=50s
    $pod=Invoke-Kube get pod sample -o json | ConvertFrom-Json
    Invoke-Lab restart
    Invoke-Kube wait pod/sample --for=condition=Ready --timeout=60s
    $until=[DateTime]::UtcNow.AddSeconds(35)
    do {
        $current=(Invoke-Kube get pod sample -o json | ConvertFrom-Json).status.containerStatuses
        if($current -and $current[0].ready -and $current[0].containerID -ne $pod.status.containerStatuses[0].containerID){break}
        Start-Sleep -Seconds 1
    } while([DateTime]::UtcNow -lt $until)
    if(!$current -or !$current[0].ready -or $current[0].containerID -eq $pod.status.containerStatuses[0].containerID){throw 'Runtime did not restore the Pod'}
    $restored=Invoke-Kube get pod sample -o json | ConvertFrom-Json
    if (!$restored.status.podIP -or (Invoke-Kube exec sample -c app '--' printenv POD_IP) -ne $restored.status.podIP) {throw 'Stale address after restart'}
    if((Invoke-Kube get node winkube-local -o json | ConvertFrom-Json).status.nodeInfo.containerRuntimeVersion -ne 'pipe-lab://cri-v1'){throw 'Restart changed engine'}
    # The session must retain its original cleanup endpoint.
    $profile=Get-Content "$state/cluster.toml" -Raw
    Set-Content "$state/cluster.toml" ($profile.Replace($pipe,"$pipe-changed"))
    Invoke-Lab down
    if($server.HasExited){throw 'Worker stopped an external service'}
    if(Get-ChildItem "$state/cri-logs" -File){throw 'Leaked CRI logs'}
    Write-Host 'External CRI services, runtime identity, init, exec, logs, metrics, unsupported features restart and cleanup passed'
} catch {
    if(Test-Path "$root/fixture.log"){Get-Content "$root/fixture.log" -Tail 8}
    if(Test-Path "$state/ready"){
        & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" get networkpolicy -A
        & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" get pods -A -o wide
        & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" get events --sort-by=.metadata.creationTimestamp | Select-Object -Last 8
    }
    foreach($name in 'winkube-worker','kube-apiserver','kube-controller-manager','supervisor'){
        if(Test-Path "$state/$name.log"){Get-Content "$state/$name.log" -Tail 6|ForEach-Object {$_.Substring(0,[math]::Min($_.Length,400))}}
    }
    throw
} finally {
    try {
        if(Test-Path "$state/cluster.toml"){Invoke-Lab down}
    } finally {
        if($server){
            New-Item -ItemType File -Path "$root/stop" | Out-Null
            if(!$server.WaitForExit(30000)){throw 'Test server shutdown timed out'}
            if($server.ExitCode){Get-Content "$root/fixture.log" -Tail 8; throw 'Test server failed'}
        }
    }
    if($owner -and ((docker ps -aq --filter $label) -or (docker volume ls -q --filter $label) -or (docker network ls -q --filter $label) -or (docker image ls -q --filter $label))){throw "Resources left for $owner"}
    if((Test-Path -LiteralPath $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and (Split-Path -Parent $root) -eq $base -and !((Get-Item -LiteralPath $root).Attributes -band [IO.FileAttributes]::ReparsePoint) -and (Split-Path -Leaf $root) -match '^cri-test-[0-9a-f]{32}$'){Remove-Item -LiteralPath $root -Recurse -Force}
}
