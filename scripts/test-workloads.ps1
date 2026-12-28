#Requires -Version 7.0
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'),[switch]$Matrix,[switch]$DiscardMatrixImages)
$ErrorActionPreference='Stop'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('workload-test-'+[guid]::NewGuid().ToString('N'))
$binPath=(Resolve-Path $Bin).Path
$w=Join-Path $binPath winkube.exe
$k=Join-Path $binPath kubectl.exe
$state="$root/winKubeProfiles/lab-work"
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
function Get-Backend($Name){
    $pod=Invoke-Kube get "pod/$Name" -o json|ConvertFrom-Json
    $id=($pod.status.containerStatuses[0].containerID -replace '^docker://','')
    if($id -notmatch '^[a-f0-9]{64}$'){throw "No runtime ID for $Name"}
    $info=(docker inspect $id|ConvertFrom-Json)[0]
    if($info.Config.Labels.'io.winkube.cluster' -ne $owner -or $info.Config.Labels.'io.winkube.pod' -ne $pod.metadata.uid){throw 'Unexpected container owner'}
    $info
}
function Test-WebPorts {
    $out=Join-Path $root forward.txt
    $err=Join-Path $root errors.txt
    $proc=Start-Process $k -WindowStyle Hidden -PassThru -ArgumentList @('port-forward','--address=127.0.0.1','deployment/wk-web',':8000',':9000') -RedirectStandardOutput $out -RedirectStandardError $err
    try {
        foreach($n in 1..100) {
            $lines=Get-Content $out -Raw
            if($lines -match ' -> 9000'){break}
            if($proc.HasExited){throw 'port-forward stopped'}
            Start-Sleep -Milliseconds 150
        }
        foreach($remote in 8000,9000){
            if($lines -notmatch "127\.0\.0\.1:(\d+) -> $remote"){throw "No binding for $remote"}
            $result=Invoke-WebRequest -NoProxy -TimeoutSec 10 "http://127.0.0.1:$($Matches[1])/"
            if($result.Content.Trim() -ne "Hello from winKube on port $remote"){throw "Wrong response on $remote"}
            Write-Host "HTTP verified on $remote"
        }
    } finally {
        if(!$proc.HasExited){$proc.Kill();$proc.WaitForExit()}
        Get-Content $err|Write-Host
    }
}
function Test-ApplicationMatrix {
    $token=[guid]::NewGuid().ToString('N')
    $cases=@(
        @{name='redis';image='redis:alpine';port=6379;check=@('redis-cli','ping');expect='PONG'},
        @{name='apache';image='httpd:alpine';port=80},
        @{name='database';image='postgres:17-alpine';port=5432;env=@(@{name='POSTGRES_PASSWORD';value=$token});check=@('pg_isready','-h','127.0.0.1','-U','postgres');expect='accepting connections'},
        @{name='nodejs';image='node:22-bookworm-slim';port=3000;command=@('node','-e',"require('http').createServer((q,s)=>s.end('ready')).listen(3000)")},
        @{name='rabbit';image='rabbitmq:management-alpine';port=5672;readyLog='Server startup complete|started TCP listener on .*5672';check=@('rabbitmq-diagnostics','-q','ping');expect='succeeded'},
        @{name='mysql';image='mysql:8.4';port=3306;env=@(@{name='MYSQL_ROOT_PASSWORD';value=$token});check=@('sh','-ec','MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysqladmin --host=127.0.0.1 -uroot ping');expect='alive'},
        @{name='mongo';image='mongo:8';port=27017;check=@('mongosh','--quiet','--eval','db.runCommand({ping:1}).ok');expect='1'}
    )
    foreach($case in $cases) {
        $name=$case.name
        $downloaded=$null
        if($DiscardMatrixImages){
            # Only remove an image this run pulled. Preserve every existing tag.
            $before=@(docker image ls -q --no-trunc --filter "reference=$($case.image)")
            if($LASTEXITCODE){throw 'Cannot verify original image inventory'}
            if(!$before.Count){
                docker pull --quiet $case.image | Out-Host
                if($LASTEXITCODE){throw "Cannot pull $name"}
                $downloaded=docker image inspect $case.image --format '{{.Id}}'
                if($LASTEXITCODE -or $downloaded -notmatch '^sha256:[a-f0-9]{64}$'){throw "Unknown image for $name"}
            }
        }
        $container=@{name='service';image=$case.image;imagePullPolicy='IfNotPresent';readinessProbe=@{tcpSocket=@{port=$case.port};periodSeconds=2;timeoutSeconds=2}}
        if ($case.env){$container.env=$case.env}
        if ($case.command){$container.command=$case.command}
        Add-TestPod $name $container Always @{terminationGracePeriodSeconds=5}
        Invoke-Kube wait "pod/$name" --for=condition=Ready --timeout=180s
        $info=Get-Backend $name
        if (!$info.State.Running) {throw "$name did not run"}
        if($case.readyLog){
            # Wait for the broker to initialize its own credentials before
            # starting a second Erlang process for the application check.
            $limit=[DateTime]::UtcNow.AddSeconds(90)
            do {
                $logs=Invoke-Kube logs $name --tail=100
                if ($logs -match $case.readyLog) {break}
                if ([DateTime]::UtcNow -gt $limit){throw "$name failed to initialize"}
                Start-Sleep 2
            } while ($true)
        }
        if($case.check){
            $check=$case.check
            $deadline=[DateTime]::UtcNow.AddSeconds(120)
            do {
                $response=& $k exec $name -- @check 2>$null
                if (!$LASTEXITCODE -and ($response -match $case.expect)) {break}
                if ([DateTime]::UtcNow -gt $deadline){throw "$name did not answer the application check"}
                Start-Sleep 2
            } while ($true)
            Write-Host "$name application check passed"
        }
        Write-Host "$($case.image) accepted TCP on $($case.port)"
        Invoke-Kube delete pod $name --timeout=60s
        if($downloaded -and $info.Image -eq $downloaded){
            $current=docker image inspect $case.image --format '{{.Id}}'
            if($LASTEXITCODE -or $current -ne $downloaded){continue}
            $users=@(docker ps -aq --filter "ancestor=$downloaded")
            if(!$LASTEXITCODE -and !$users.Count){
                docker image rm $case.image | Out-Null
                if($LASTEXITCODE){throw "Cannot release fixture image $name"}
            }
        }
    }
    Add-TestPod shell @{name='main';image='busybox:1.37';command=@('sh','-ec');args=@('echo "$(GREETING)"; exit 0');env=@(@{name='GREETING';value='expanded'})}
    Wait-TestPod shell Succeeded
    if ((Invoke-Kube logs shell) -ne 'expanded'){throw 'Variable expansion failed'}
    Invoke-Kube delete pod shell
    Write-Host 'Additional application matrix passed'
}
try {
    $local=$env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA=$root
        & $w create work --api-port 18651
    } finally { $env:LOCALAPPDATA=$local }
    if($LASTEXITCODE){throw 'Create failed'}
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    & $w --state $state up --engine docker
    if($LASTEXITCODE){throw 'Start failed'}
    Invoke-Kube apply -f "$PSScriptRoot/../docs/examples/web.yaml"
    Invoke-Kube create secret generic wk-token "--from-literal=token=$([guid]::NewGuid())"
    Invoke-Kube apply -f "$PSScriptRoot/../docs/examples/job.yaml"
    Invoke-Kube rollout status deployment/wk-web --timeout=120s
    Test-WebPorts
    $pod=Invoke-Kube get pod -l app=wk-web -o 'jsonpath={.items[0].metadata.name}'
    $info=Get-Backend $pod
    if ($info.HostConfig.Memory -ne 128MB -or $info.HostConfig.CpuQuota -ne 50000){throw 'Resource limits not applied'}
    if ((Invoke-Kube exec $pod '--' printenv GREETING) -ne 'Hello from winKube'){throw 'Exec output mismatch'}
    & $k exec $pod -- sh -c 'exit 7' 2>$null
    if($LASTEXITCODE -ne 7){throw "Exec status mismatch $LASTEXITCODE"}
    Invoke-Kube wait --for=condition=complete job/wk-batch --timeout=100s
    if ((Invoke-Kube logs job/wk-batch) -ne 'Batch input received'){throw 'Job did not read config'}
    Invoke-Kube scale deployment/wk-web --replicas=2
    Invoke-Kube rollout status deployment/wk-web --timeout=120s
    Invoke-Kube delete deployment/wk-web job/wk-batch
    Add-TestPod failed @{name='main';image='alpine:3.23';imagePullPolicy='Never';command=@('sh','-c','echo failure; exit 9')}
    Wait-TestPod failed Failed
    if((Invoke-Kube get pod failed -o 'jsonpath={.status.containerStatuses[0].state.terminated.exitCode}') -ne '9'){throw 'Wrong exit code'}
    if ((Invoke-Kube logs failed) -ne 'failure'){throw 'Failed Pod logs lost'}
    Add-TestPod missing @{name='main';image='example.invalid/missing:v1';imagePullPolicy='Never'}
    Invoke-Kube wait pod/missing '--for=jsonpath={.status.containerStatuses[0].state.waiting.reason}=ErrImageNeverPull' --timeout=30s
    Invoke-Kube delete pods failed missing
    $mounts=@(@{name='scratch';mountPath='/scratch'},@{name='input';mountPath='/input'},@{name='secret';mountPath='/credentials'})
    $volumes=@(@{name='scratch';emptyDir=@{}},@{name='input';configMap=@{name='wk-input'}},@{name='secret';secret=@{secretName='wk-token'}})
    Add-TestPod retry @{name='main';image='alpine:3.23';command=@('sh','-ec');args=@('test -s /credentials/token; if ! test -f flag; then touch flag; exit 5; fi; cat /input/message');workingDir='/scratch';volumeMounts=$mounts} OnFailure @{volumes=$volumes}
    Wait-TestPod retry Succeeded
    if((Invoke-Kube get pod retry -o 'jsonpath={.status.containerStatuses[0].restartCount}') -ne '1'){throw 'Expected exactly one retry'}
    if((Invoke-Kube logs retry) -ne 'Batch input received'){throw 'Volume content mismatch'}
    Invoke-Kube delete pod retry
    $probe=@{exec=@{command=@('test','-f','/tmp/started')};periodSeconds=1;failureThreshold=12}
    $live=@{exec=@{command=@('test','-f','/tmp/healthy')};periodSeconds=1;failureThreshold=2}
    Add-TestPod health @{name='watch';image='busybox:1.37';command=@('sh','-c');args=@('touch /tmp/healthy; sleep 2; touch /tmp/started; exec sleep 600');startupProbe=$probe;livenessProbe=$live} Always @{terminationGracePeriodSeconds=1}
    Invoke-Kube wait pod/health --for=condition=Ready --timeout=60s
    Invoke-Kube exec health '--' rm /tmp/healthy
    Invoke-Kube wait pod/health '--for=jsonpath={.status.containerStatuses[0].restartCount}=1' --timeout=60s
    Invoke-Kube wait pod/health --for=condition=Ready --timeout=60s
    Invoke-Kube delete pod health
    Write-Host 'Startup and liveness recovery passed'
    if($Matrix){Test-ApplicationMatrix}
    Write-Host 'Single-container acceptance passed'
} catch {
    if(Test-Path "$state/ready"){
        & $k get pods -o wide
        & $k get pods -o 'jsonpath={range .items[*]}{.metadata.name}{" "}{.status.containerStatuses[0].state}{"\n"}{end}'
    }
    if(Test-Path "$state/winkube-worker.log"){Get-Content "$state/winkube-worker.log" -Tail 14|Write-Host}
    throw
} finally {
    try{
        if(Test-Path "$state/cluster.toml"){ & $w --state $state down; if($LASTEXITCODE){throw 'Test teardown failed'} }
        if($owner -and ((docker ps -aq --filter "label=io.winkube.cluster=$owner") -or (docker volume ls -q --filter "label=io.winkube.cluster=$owner"))){throw "Leaked test resources for $owner"}
        if((Test-Path $root) -and (Resolve-Path $root).Path -eq $root -and (Split-Path $root -Leaf) -match '^workload-test-[a-f0-9]{32}$'){Remove-Item -LiteralPath $root -Recurse -Force}
    }finally{
        $env:KUBECONFIG,$env:KUBECACHEDIR=$original
    }
}
