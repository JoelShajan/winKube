#Requires -Version 7.4
# Use a disposable three-node cluster. Run separately from test-pods.ps1.
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'),[switch]$Rotation,[switch]$Recovery)
$ErrorActionPreference='Stop'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('identity-test-'+[guid]::NewGuid().ToString('N'))
$state="$root/winKubeProfiles/lab-identity"
$programs=(Resolve-Path -LiteralPath $Bin).Path
$w="$programs/winkube.exe"
$k="$programs/kubectl.exe"
$original=$env:LOCALAPPDATA
$owner=$null

function Invoke-IdentityKube {
    $out=& $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" @args
    if($LASTEXITCODE){throw "kubectl $($args[0]) failed"}
    $out
}
function Submit-IdentityObject($Object) {
    $Object | ConvertTo-Json -Depth 20 | & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" create -f -
    if($LASTEXITCODE){throw 'Cannot create identity fixture'}
}
function Get-IdentityReview([string]$Token) {
    # Send only this temporary cluster's test credential on stdin. Suppress
    # client errors and request bodies. Never print a TokenReview object.
    $out=@{apiVersion='authentication.k8s.io/v1';kind='TokenReview';spec=@{token=$Token}} |
        ConvertTo-Json -Depth 5 | & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" create -f - -o json 2>$null
    if($LASTEXITCODE){throw 'TokenReview failed'}
    ($out|ConvertFrom-Json).status
}

try {
    New-Item -ItemType Directory -Path $root|Out-Null
    $env:LOCALAPPDATA=$root
    & $w create identity --api-port 18851 --nodes 3 --audit
    if($LASTEXITCODE){throw 'Cannot create identity profile'}
    $env:LOCALAPPDATA=$original
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    & $w --state $state up --engine docker
    if($LASTEXITCODE){throw 'Identity worker startup failed'}
    Invoke-IdentityKube wait --for=create serviceaccount/default --timeout=30s
    Invoke-IdentityKube create serviceaccount reader
    # This client never writes a token or private key to logs or the container layer.
    $client=@'
import json, pathlib, ssl, sys, time, urllib.request, urllib.error
root=pathlib.Path("/var/run/secrets/kubernetes.io/serviceaccount")
extra=pathlib.Path("/identity/token")
ctx=ssl.create_default_context(cafile=str(root/"ca.crt"))
def verify(token, audience_ok):
    req=urllib.request.Request("https://kubernetes.default.svc/apis/authentication.k8s.io/v1/selfsubjectreviews",
        json.dumps(dict(apiVersion="authentication.k8s.io/v1",kind="SelfSubjectReview")).encode(),
        {"Authorization":"Bearer "+token,"Content-Type":"application/json"})
    try:
        with urllib.request.urlopen(req,context=ctx,timeout=10) as r:
            name=json.load(r)["status"]["userInfo"]["username"]
            assert audience_ok and name=="system:serviceaccount:default:reader"
    except urllib.error.HTTPError as error:
        if audience_ok or error.code!=401: raise
try:
    assert (root/"namespace").read_text()=="default"
    first=extra.read_text()
    verify((root/"token").read_text(),True)
    verify(first,False)
    print("identity verified",flush=True)
    while True:
        time.sleep(2)
        current=extra.read_text()
        if current!=first:
            verify(current,False)
            verify((root/"token").read_text(),True)
            print("rotation verified",flush=True)
            first=current
except Exception as e:
    print("verification failed",type(e).__name__,flush=True)
    sys.exit(1)
'@
    # 600 seconds is the Kubernetes minimum for a projected ServiceAccount token.
    $tokenSource=@{serviceAccountToken=@{audience='identity.example.invalid';expirationSeconds=600;path='token'}}
    $container=@{name='reader';image='python:3.11-slim-bookworm';command=@('python','-c',$client)
        securityContext=@{runAsUser=1001;runAsNonRoot=$true;allowPrivilegeEscalation=$false;readOnlyRootFilesystem=$true;capabilities=@{drop=@('ALL')}}
        volumeMounts=@(@{name='audience';mountPath='/identity';readOnly=$true})}
    $spec=@{nodeName='winkube-local-2';serviceAccountName='reader';terminationGracePeriodSeconds=1;restartPolicy='Never'
        containers=@($container);volumes=@(@{name='audience';projected=@{sources=@($tokenSource)}})}
    Submit-IdentityObject @{apiVersion='v1';kind='Pod';metadata=@{name='identity'};spec=$spec}
    Invoke-IdentityKube wait pod/identity --for=condition=Ready --timeout=150s
    $pod=Invoke-IdentityKube get pod identity -o json|ConvertFrom-Json
    $uid=$pod.metadata.uid
    $id=$pod.status.containerStatuses[0].containerID -replace '^docker://',''
    if($id -notmatch '^[a-f0-9]{64}$' -or $id -notin @(docker ps -q --no-trunc --filter "label=io.winkube.cluster=$owner" --filter "label=io.winkube.pod=$uid")){throw 'Unverified reader'}
    $mounts=docker inspect --format '{{json .Mounts}}' $id|ConvertFrom-Json
    foreach($dest in '/identity','/var/run/secrets/kubernetes.io/serviceaccount'){
        $mount=$mounts|Where-Object Destination -eq $dest
        if(!$mount -or $mount.RW -or $mount.Type -ne 'volume'){throw 'Credential mount is not read-only'}
        if((docker volume inspect --format '{{.Options.type}}' $mount.Name) -ne 'tmpfs'){throw 'Credential is not on tmpfs'}
    }
    $until=[DateTime]::UtcNow.AddSeconds(60)
    do {
        $out=Invoke-IdentityKube logs identity
        if('identity verified' -in @($out)){break}
        if([DateTime]::UtcNow -ge $until){throw 'In-Pod authentication or audience check failed'}
        Start-Sleep -Seconds 2
    }while($true)
    Write-Host 'Non-root authentication, read-only memory mounts and audience separation passed'
    $holders=docker ps -aq --filter "label=io.winkube.cluster=$owner" --filter "label=io.winkube.pod=$uid" --filter 'label=io.winkube.volume-kind=memory-holder'
    if($LASTEXITCODE -or $holders){throw 'Credential staging helper still present'}
    if($Rotation){
        $until=[DateTime]::UtcNow.AddSeconds($tokenSource.serviceAccountToken.expirationSeconds)
        do {
            Start-Sleep -Seconds 10
            $out=Invoke-IdentityKube logs identity
            if('rotation verified' -in @($out)){break}
            if([DateTime]::UtcNow -ge $until){throw 'Projected token did not rotate'}
        }while($true)
        if((Invoke-IdentityKube get pod identity -o json|ConvertFrom-Json).status.containerStatuses[0].containerID -ne $pod.status.containerStatuses[0].containerID){throw 'Rotation replaced the reader'}
        Write-Host 'Custom token rotated without a restart'
    }
    if($Recovery){
        # Only interrupt the worker started from the selected package in this profile.
        $count=@(Invoke-IdentityKube logs identity | Where-Object {$_ -eq 'rotation verified'}).Count
        $workerID=[int]((Get-Content "$state/worker.ready" -Raw).Trim().Split(' ')[0])
        $process=Get-Process -Id $workerID
        if($process.Path -ne (Resolve-Path "$programs/winkube-worker.exe").Path){throw 'Unverified worker'}
        Stop-Process -InputObject $process -Force
        $until=[DateTime]::UtcNow.AddSeconds(90)
        do {
            Start-Sleep -Seconds 2
            $ready=Get-Content "$state/worker.ready" -Raw -ErrorAction SilentlyContinue
            if($ready -and !$ready.StartsWith("$workerID ")){
                $renewed=@(Invoke-IdentityKube logs identity | Where-Object {$_ -eq 'rotation verified'}).Count
                if($renewed -gt $count){break}
            }
            if([DateTime]::UtcNow -ge $until){throw 'Identity refresh after worker recovery failed'}
        }while($true)
        if((Invoke-IdentityKube get pod identity -o json|ConvertFrom-Json).status.containerStatuses[0].containerID -ne $pod.status.containerStatuses[0].containerID){throw 'Recovery replaced the reader'}
        Write-Host 'Worker recovery refreshed credentials on the original container'
    }
    $bound=Invoke-IdentityKube create token reader --bound-object-kind=Pod --bound-object-name=identity "--bound-object-uid=$uid"
    if((Get-IdentityReview $bound).user.username -ne 'system:serviceaccount:default:reader'){throw 'Bound identity mismatch'}
    $audit=Get-Content "$state/audit.log" -Raw
    if(!$audit -or $audit.Contains($bound) -or $audit.Contains('"requestObject":') -or $audit.Contains('"responseObject":')){throw 'Unexpected audit content'}
    Invoke-IdentityKube delete pod identity --timeout=90s
    $until=[DateTime]::UtcNow.AddSeconds(90)
    while((Get-IdentityReview $bound).authenticated){
        if([DateTime]::UtcNow -ge $until){throw 'Deleted Pod credential still valid'}
        Start-Sleep -Seconds 2
    }
    $bound=$null
    Write-Host 'Bound token invalidation passed'
} finally {
    $env:LOCALAPPDATA=$original
    $bound=$null
    if($owner){
        & $w --state $state down
        if($LASTEXITCODE){throw 'Identity shutdown failed'}
        $left=docker volume ls -q --filter "label=io.winkube.cluster=$owner"
        if($LASTEXITCODE -or $left){throw 'Credential volumes remain'}
    }
    if((Test-Path -LiteralPath $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and
       (Split-Path -Parent $root) -eq $base -and (Split-Path -Leaf $root) -match '^identity-test-[a-f0-9]{32}$' -and
       !((Get-Item -LiteralPath $root).Attributes -band [IO.FileAttributes]::ReparsePoint)){
        Remove-Item -LiteralPath $root -Recurse -Force
    }
}
