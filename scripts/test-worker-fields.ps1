#Requires -Version 7.4
# Verify the packaged worker using an isolated profile and the bundled kubectl.
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'),[switch]$IsolationOnly)
$ErrorActionPreference='Stop'
if ((docker context show) -ne 'desktop-linux' -or $env:DOCKER_HOST) { throw 'Use Docker Desktop in Linux mode' }
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('fields-test-'+[guid]::NewGuid().ToString('N'))
$state="$root/winKubeProfiles/lab-fields"
$w=Join-Path (Resolve-Path $Bin) winkube.exe
$k=Join-Path (Resolve-Path $Bin) kubectl.exe
$original=$env:LOCALAPPDATA,$env:KUBECONFIG,$env:KUBECACHEDIR
$env:KUBECONFIG="$state/pki/admin.conf"
$env:KUBECACHEDIR="$root/cache"
$owner=$null
$image='alpine:3.22'
function Invoke-Kube {
    $out=& $k --kubeconfig $env:KUBECONFIG --request-timeout=90s @args
    if ($LASTEXITCODE) { throw "kubectl $($args[0]) failed" }
    $out
}
function Submit-Object($Object) {
    $Object | ConvertTo-Json -Depth 20 | & $k --kubeconfig $env:KUBECONFIG create -f -
    if ($LASTEXITCODE) { throw "Cannot create $($Object.metadata.name)" }
}
function Get-Fields($Name) {
    $values=@{}
    foreach($line in (Invoke-Kube exec $Name '--' printenv)) {
        $key,$value=$line -split '=',2
        $values[$key]=$value
    }
    $values
}
function Test-Isolation($Name) {
    $status=(Invoke-Kube exec $Name '--' cat /proc/1/status) -join "`n"
    foreach ($check in 'Seccomp:\s+2','NoNewPrivs:\s+1','CapEff:\s+0+','CapBnd:\s+0+','Uid:\s+1001\s+1001\s+1001\s+1001','Gid:\s+1002\s+1002\s+1002\s+1002') {
        if ($status -notmatch "(?m)^$check\s*$") { throw "Process restriction missing: $check" }
    }
    $p=Invoke-Kube get pod $Name -o json | ConvertFrom-Json
    $id=$p.status.containerStatuses[0].containerID -replace '^docker://',''
    if ($id -notmatch '^[a-f0-9]{64}$') { throw 'Missing Docker ID' }
    $info=(docker inspect --type container $id | ConvertFrom-Json)[0]
    $hostConfig=$info.HostConfig
    if ($info.Config.Labels.'io.winkube.cluster' -ne $owner -or $info.Config.Labels.'io.winkube.pod' -ne $p.metadata.uid -or
        $hostConfig.Privileged -or !$hostConfig.ReadonlyRootfs -or $hostConfig.CapAdd -or 'ALL' -notin $hostConfig.CapDrop -or
        !($hostConfig.SecurityOpt -match 'no-new-privileges') -or ($hostConfig.SecurityOpt -match 'unconfined')) {
        throw 'Docker configuration mismatch'
    }
    Write-Host "$Name process and Docker security checks passed"
}
function Test-Rejection($Name,$Settings) {
    # No runnable image for the rejected member. Even a validation regression
    # must never launch a container with the settings under test.
    $invalid=@{name='blocked';image='example.invalid/absent:test';imagePullPolicy='Never';securityContext=$Settings}
    $first=@{name='first';image=$image;command=@('true')}
    $spec=@{restartPolicy='Never';initContainers=@($first);containers=@($invalid);securityContext=@{seccompProfile=@{type='RuntimeDefault'};runAsNonRoot=$true;runAsUser=1001}}
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name=$Name};spec=$spec}
    Invoke-Kube wait "pod/$Name" '--for=jsonpath={.status.initContainerStatuses[0].state.waiting.reason}=UnsupportedSpec' --timeout=30s
    $pod=Invoke-Kube get pod $Name -o json | ConvertFrom-Json
    $created=docker ps -aq --filter "label=io.winkube.cluster=$owner" --filter "label=io.winkube.pod=$($pod.metadata.uid)"
    if ($LASTEXITCODE -or $created -or $pod.status.initContainerStatuses[0].containerID) { throw "Started part of $Name" }
}
try {
    $env:LOCALAPPDATA=$root
    & $w create fields --api-port 19510 --nodes 2
    if ($LASTEXITCODE) {throw 'Profile creation failed'}
    $env:LOCALAPPDATA=$original[0]
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    & $w --state $state up --engine docker
    if ($LASTEXITCODE) {throw 'Startup failed'}
    Invoke-Kube wait --for=create serviceaccount/default --timeout=40s
    & "$PSScriptRoot/host-isolation.ps1"
    if ($IsolationOnly) { return }
    Invoke-Kube create service clusterip fixture --tcp=8080:8080
    $vip=Invoke-Kube get svc fixture -o 'jsonpath={.spec.clusterIP}'
    $envs=foreach ($pair in @(
        @('ADDRESS','status.podIP'),@('ALL_IPS','status.podIPs'),@('HOST_IP','status.hostIP'),@('HOST_IPS','status.hostIPs'),
        @('MY_NAME','metadata.name'),@('POD_UID','metadata.uid'),@('LABEL',"metadata.labels['example.org/key']"),
        @('NOTE',"metadata.annotations['note']"),@('MISSING',"metadata.labels['absent']")
    )){
        @{name=$pair[0];valueFrom=@{fieldRef=@{fieldPath=$pair[1]}}}
    }
    $envs+=@(
        @{name='CPU';valueFrom=@{resourceFieldRef=@{resource='requests.cpu';divisor='1m'}}},
        @{name='MEMORY';valueFrom=@{resourceFieldRef=@{resource='limits.memory';divisor='1Mi'}}},
        @{name='EXPANDED';value='$(MY_NAME)@$(ADDRESS)'}
    )
    $profile=@{type='RuntimeDefault'}
    $member=@{capabilities=@{drop=@('ALL')};allowPrivilegeEscalation=$false;readOnlyRootFilesystem=$true}
    $app=@{name='app';image=$image;command=@('sleep','600');env=$envs;securityContext=$member
        resources=@{requests=@{cpu='125m'};limits=@{memory='64Mi'}}}
    $podSecurity=@{runAsUser=1001;runAsGroup=1002;runAsNonRoot=$true;seccompProfile=$profile}
    $spec=@{nodeName='winkube-local-2';containers=@($app);securityContext=$podSecurity;terminationGracePeriodSeconds=1}
    $meta=@{name='restricted';labels=@{'example.org/key'='abc'};annotations=@{note='literal-$(MY_NAME)'}}
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=$meta;spec=$spec}
    Invoke-Kube wait pod/restricted --for=condition=Ready --timeout=80s
    Test-Isolation restricted
    $p=Invoke-Kube get pod restricted -o json | ConvertFrom-Json
    $values=Get-Fields restricted
    $nodeIP=Invoke-Kube get node winkube-local-2 -o 'jsonpath={.status.addresses[?(@.type=="InternalIP")].address}'
    if (!$nodeIP -or $nodeIP -like '127.*' -or $nodeIP -ne $p.status.hostIP) {throw 'Wrong node network address'}
    $expected=@{ADDRESS=$p.status.podIP;ALL_IPS=$p.status.podIP;HOST_IP=$nodeIP;HOST_IPS=$nodeIP
        MY_NAME='restricted';POD_UID=$p.metadata.uid;LABEL='abc';NOTE='literal-$(MY_NAME)';MISSING=''
        CPU='125';MEMORY='64';EXPANDED="restricted@$($p.status.podIP)";FIXTURE_SERVICE_HOST=$vip;FIXTURE_SERVICE_PORT='8080'}
    foreach ($name in $expected.Keys) {
        if (!$values.ContainsKey($name) -or $values[$name] -cne $expected[$name]) { throw "Incorrect field $name" }
    }
    if (!$p.status.podIP -or $p.status.hostIPs[0].ip -ne $p.status.hostIP -or $p.status.observedGeneration -ne $p.metadata.generation) { throw 'Missing Pod status' }
    $patch='{"spec":{"tolerations":[{"key":"fields","operator":"Exists","effect":"NoSchedule"}]}}'
    Invoke-Kube patch pod restricted --type=merge -p $patch
    $gen=Invoke-Kube get pod restricted -o 'jsonpath={.metadata.generation}'
    if ([int]$gen -le $p.metadata.generation) {throw 'Spec update did not advance generation'}
    Invoke-Kube wait pod/restricted "--for=jsonpath={.status.observedGeneration}=$gen" --timeout=30s
    Write-Host 'Pod fields, service links, resource divisors and generation passed'
    $podSecurity.Remove('seccompProfile')
    $member.seccompProfile=$profile
    $spec.enableServiceLinks=$false
    $spec.initContainers=@(@{name='setup';image=$image;securityContext=$member;env=$envs;command=@('sh','-ec','test -n "$ADDRESS"; echo "$ADDRESS"')})
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name='per-member'};spec=$spec}
    Invoke-Kube wait pod/per-member --for=condition=Ready --timeout=60s
    Test-Isolation per-member
    $values=Get-Fields per-member
    if ($values.ContainsKey('FIXTURE_SERVICE_HOST') -or !$values['KUBERNETES_SERVICE_HOST'] -or (Invoke-Kube logs per-member -c setup) -ne $values.ADDRESS) {throw 'Service opt-out or shared address failed'}
    Test-Rejection unconfined @{seccompProfile=@{type='Unconfined'}}
    Test-Rejection localhost-profile @{seccompProfile=@{type='Localhost';localhostProfile='custom.json'}}
    Test-Rejection root-conflict @{runAsUser=0}
    Test-Rejection added-capability @{capabilities=@{add=@('NET_ADMIN')}}
    Test-Rejection allow-escalation @{allowPrivilegeEscalation=$true}
    Write-Host 'Unsafe overrides rejected before init'
    # Alpine has no non-root user declared. An unspecified UID cannot
    # satisfy runAsNonRoot solely because the API accepted the manifest.
    $unknown=@{name='app';image=$image;command=@('true');securityContext=@{runAsNonRoot=$true;allowPrivilegeEscalation=$false;capabilities=@{drop=@('ALL')}}}
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name='image-user'};spec=@{restartPolicy='Never';containers=@($unknown)}}
    Invoke-Kube wait pod/image-user '--for=jsonpath={.status.containerStatuses[0].state.waiting.reason}=CreateContainerError' --timeout=30s
    $uid=Invoke-Kube get pod image-user -o 'jsonpath={.metadata.uid}'
    $created=docker ps -aq --filter "label=io.winkube.cluster=$owner" --filter "label=io.winkube.pod=$uid"
    if ($LASTEXITCODE -or $created) {throw 'Unverified image user accepted'}
    Invoke-Kube delete pod image-user --timeout=35s
    & "$PSScriptRoot/worker-jobs.ps1" -Kubectl $k -Config $env:KUBECONFIG
} catch {
    if (Test-Path "$state/ready") {
        & $k get pods -A -o wide
        & $k get events -A |Select-Object -Last 8
    }
    throw
} finally {
    $env:LOCALAPPDATA,$env:KUBECONFIG,$env:KUBECACHEDIR=$original
    if ($owner) {
        & $w --state $state down
        if ($LASTEXITCODE) {throw "Shutdown failed. Retained $root"}
        foreach ($resource in 'container','volume','image','network') {
            $options=if ($resource -eq 'container') {'-aq'} else {'-q'}
            $left=docker $resource ls $options --filter "label=io.winkube.cluster=$owner"
            if ($LASTEXITCODE -or $left) {throw "Check cleanup for $resource"}
        }
    }
    if ((Test-Path -LiteralPath $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and
        (Split-Path -Parent $root) -eq $base -and (Split-Path -Leaf $root) -match '^fields-test-[a-f0-9]{32}$' -and
        !((Get-Item -LiteralPath $root).Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        Remove-Item -LiteralPath $root -Recurse -Force
    }
}
