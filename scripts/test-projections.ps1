#Requires -Version 7.4
# Run separately from test-pods.ps1. Both use the same disposable API port.
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference='Stop'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('projection-test-'+[guid]::NewGuid().ToString('N'))
$state="$root/winKubeProfiles/lab-files"
$programs=(Resolve-Path -LiteralPath $Bin).Path
$w="$programs/winkube.exe"
$k="$programs/kubectl.exe"
$original=$env:LOCALAPPDATA
$owner=$null

function Invoke-FileKube {
    $out=& $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" @args
    if($LASTEXITCODE){throw "kubectl $($args[0]) failed"}
    $out
}
function Submit-FileObject($Object) {
    $Object | ConvertTo-Json -Depth 20 | & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" apply -f -
    if($LASTEXITCODE){throw 'Cannot apply volume fixture'}
}
function Wait-FileContent($Check) {
    $until=[DateTime]::UtcNow.AddSeconds(150)
    do {
        & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" exec files -c reader '--' sh -ec $Check 2>$null
        if(!$LASTEXITCODE){return}
        Start-Sleep -Seconds 2
    }while([DateTime]::UtcNow -lt $until)
    throw 'Mounted data did not reach the expected state'
}
try{
    New-Item -ItemType Directory -Path $root | Out-Null
    $env:LOCALAPPDATA=$root
    & $w create files --api-port 18851
    if($LASTEXITCODE){throw 'Cannot create test profile'}
    $env:LOCALAPPDATA=$original
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    & $w --state $state up --engine docker
    if($LASTEXITCODE){throw 'Cannot start test worker'}
    Invoke-FileKube wait serviceaccount/default --for=create --timeout=45s
    Invoke-FileKube create configmap input --from-literal=key=first
    Invoke-FileKube create secret generic optional --from-literal=key=present
    $sources=@(
        @{configMap=@{name='input';items=@(@{key='key';path='nested/value'})}},
        @{secret=@{name='optional';optional=$true;items=@(@{key='key';path='extra'})}},
        @{downwardAPI=@{items=@(@{path='location';fieldRef=@{fieldPath='metadata.name'}})}}
    )
    $volumes=@(@{name='data';projected=@{sources=$sources}},@{name='scratch';emptyDir=@{medium='Memory';sizeLimit='16Mi'}})
    $tmp=@{name='scratch';mountPath='/scratch'}
    $mounts=@($tmp,@{name='data';mountPath='/data'},@{name='data';mountPath='/pinned';subPath='nested/value'})
    $seed=@{name='seed';image='alpine:3.22';command=@('sh','-ec','echo seed >/scratch/init');volumeMounts=@($tmp)}
    $reader=@{name='reader';image='alpine:3.22';command=@('sleep','1800');volumeMounts=$mounts}
    $spec=@{automountServiceAccountToken=$false;restartPolicy='Never';terminationGracePeriodSeconds=1
        volumes=$volumes;initContainers=@($seed);containers=@($reader)}
    Submit-FileObject @{apiVersion='v1';kind='Pod';metadata=@{name='files'};spec=$spec}
    Invoke-FileKube wait pod/files --for=condition=Ready --timeout=150s
    $before=(Invoke-FileKube get pod files -o json|ConvertFrom-Json).status.containerStatuses[0].containerID
    Wait-FileContent 'test "$(cat /data/nested/value)" = first && test "$(cat /pinned)" = first && test "$(cat /data/extra)" = present && test "$(cat /data/location)" = files && test "$(cat /scratch/init)" = seed && test "$(stat -f -c %T /scratch)" = tmpfs'
    Wait-FileContent '! touch /data/write && ! echo bad >/pinned'
    Write-Host 'Read-only projection, nested path, Downward API and shared memory scratch passed'

    # Trigger a refresh without waiting for a timer. A required source read
    # must fail before any part of this generation is made visible.
    Invoke-FileKube delete configmap input
    Invoke-FileKube delete secret optional
    Invoke-FileKube annotate pod files revision=missing
    $until=[DateTime]::UtcNow.AddSeconds(150)
    do{
        $events=Invoke-FileKube get events --field-selector 'involvedObject.name=files,reason=FailedMount' -o name
        if($events){break}
        Start-Sleep -Seconds 2
    }while([DateTime]::UtcNow -lt $until)
    if(!$events){throw 'Missing refresh warning'}
    Wait-FileContent 'test "$(cat /data/nested/value)" = first && test "$(cat /data/extra)" = present'
    Invoke-FileKube create configmap input --from-literal=key=second
    Invoke-FileKube annotate pod files revision=restored --overwrite
    Wait-FileContent 'test "$(cat /data/nested/value)" = second && ! test -e /data/extra && test "$(cat /pinned)" = first'
    $after=(Invoke-FileKube get pod files -o json|ConvertFrom-Json).status.containerStatuses[0].containerID
    if(!$before -or $before -ne $after){throw 'Live update restarted the reader'}
    Write-Host 'Refresh recovery, optional deletion and stable subPath passed'
    # Exercise recovery with the original application container still present.
    $workerID=[int]((Get-Content "$state/worker.ready" -Raw).Trim().Split(' ')[0])
    $process=Get-Process -Id $workerID
    if ($process.Path -ne (Resolve-Path "$programs/winkube-worker.exe").Path) { throw 'Wrong worker identity' }
    Stop-Process -Id $workerID -Force
    $until=[DateTime]::UtcNow.AddSeconds(90)
    do {
        Start-Sleep -Seconds 2
        $ready=Get-Content "$state/worker.ready" -Raw -ErrorAction SilentlyContinue
        if ($ready -and !$ready.StartsWith("$workerID ")) { break }
        if ([DateTime]::UtcNow -gt $until) { throw 'Worker recovery timed out' }
    } while ($true)
    Invoke-FileKube create secret generic optional --from-literal=key=recovered
    Invoke-FileKube annotate pod files revision=recovered --overwrite
    Wait-FileContent 'test "$(cat /data/extra)" = recovered && test "$(cat /pinned)" = first && test "$(cat /scratch/init)" = seed'
    $current=(Invoke-FileKube get pod files -o json|ConvertFrom-Json).status.containerStatuses[0].containerID
    if ($current -ne $before) { throw 'Worker recovery restarted the reader' }
    Write-Host 'Volume ownership and updates survived a worker restart'
    Invoke-FileKube delete pod files --timeout=90s
} finally {
    $env:LOCALAPPDATA=$original
    if($owner){
        & $w --state $state down
        if($LASTEXITCODE){throw 'Shutdown failed'}
        # An unlabelled volume is also a leak. Never remove one by prefix.
        $remaining=docker volume ls --format '{{.Name}}' | Where-Object { $_ -like "winkube-$owner-*" }
        if($LASTEXITCODE -or $remaining){throw 'Test volume cleanup failed'}
    }
    if((Test-Path -LiteralPath $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and
       (Split-Path -Parent $root) -eq $base -and (Split-Path -Leaf $root) -match '^projection-test-[a-f0-9]{32}$' -and
       !((Get-Item -LiteralPath $root).Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        Remove-Item -LiteralPath $root -Recurse -Force
    }
}
