#Requires -Version 7.4
# Compare an official Windows build with the default resolver without changing either.
param(
    [Parameter(Mandatory)][string]$CoreDNS,
    [string]$Bin = (Join-Path $PSScriptRoot '../../target/native'),
    [switch]$Cache,
    [switch]$Loopback
)
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/identity.ps1"
$exe = (Resolve-Path -LiteralPath $CoreDNS).Path
$expected = '8b544eb7df51fc8342fb15c2671647a76235191c51de783dc1464f3911e1fe75'
if ((Get-FileHash -LiteralPath $exe).Hash -ne $expected) { throw 'Expected CoreDNS 1.15.0 windows/amd64' }
if ((docker context show) -ne 'desktop-linux' -or $env:DOCKER_HOST -or (docker info --format '{{.OSType}}') -ne 'linux') {
    throw 'Use a local Docker Desktop Linux engine'
}
$binPath = (Resolve-Path -LiteralPath $Bin).Path
$w = Join-Path $binPath winkube.exe
$k = Join-Path $binPath kubectl.exe
$base = (Resolve-Path "$PSScriptRoot/../../target").Path
$root = Join-Path $base ('dns-test-' + [guid]::NewGuid().ToString('N'))
$states = @{}
$pki = $null
$apiPort = 19320
$original = $env:KUBECONFIG,$env:KUBECACHEDIR
$env:KUBECACHEDIR = "$root/cache"
$port = 19329
$core = $null
$image = 'docker.io/library/python@sha256:239247b4474bd06f64928957080b8b3f0e6b889288c1d1c9cbe77ad489628254'
$probe = Get-Content "$PSScriptRoot/probe.py" -Raw

function Invoke-Kube {
    $result = & $k --kubeconfig $env:KUBECONFIG --request-timeout=90s @args
    if ($LASTEXITCODE) { throw "kubectl $($args[0]) failed" }
    $result
}

function Submit-Object($Object) {
    $Object | ConvertTo-Json -Depth 20 | & $k --kubeconfig $env:KUBECONFIG create -f -
    if ($LASTEXITCODE) { throw 'Failed to create fixture' }
}

function Start-Lab($Name, $Api) {
    $state = "$root/winKubeProfiles/lab-$Name"
    $env:KUBECONFIG = "$state/pki/admin.conf"
    $local = $env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA = $root
        & $w create $Name --api-port $Api
        if ($LASTEXITCODE) { throw 'Profile creation failed' }
    } finally { $env:LOCALAPPDATA = $local }
    $states[$Name] = $state
    & $w --state $state up --engine docker
    if ($LASTEXITCODE) { throw 'Lab startup failed' }
    Invoke-Kube wait --for=create serviceaccount/default --timeout=45s
    Invoke-Kube run client --image=$image --restart=Never --command '--' sleep 600
    Invoke-Kube wait pod/client --for=condition=Ready --timeout=120s
}

function Start-Resolver {
    if ([Net.NetworkInformation.IPGlobalProperties]::GetIPGlobalProperties().GetActiveTcpListeners().Port -contains $port) {
        throw "Port $port is already in use"
    }
    $timer = [Diagnostics.Stopwatch]::StartNew()
    $script:core = Start-Process -FilePath $exe -ArgumentList '-conf','Corefile' -WorkingDirectory $pki -PassThru -WindowStyle Hidden -RedirectStandardError "$pki/error.log" -RedirectStandardOutput "$pki/output.log"
    do {
        if ($core.HasExited) { throw 'CoreDNS exited at startup' }
        $socket = [Net.Sockets.TcpClient]::new()
        try { $socket.Connect('127.0.0.1', $port); break }
        catch { Start-Sleep -Milliseconds 100 }
        finally { $socket.Dispose() }
    } while ($timer.Elapsed.TotalSeconds -lt 15)
    $listeners = @([Net.NetworkInformation.IPGlobalProperties]::GetIPGlobalProperties().GetActiveTcpListeners() | Where-Object Port -eq $port)
    if ($listeners.Count -ne 1 -or $listeners[0].Address.ToString() -ne '127.0.0.1') { throw 'Expected loopback DNS listener' }
    Write-Host "CoreDNS TCP listener observed after $($timer.ElapsedMilliseconds) ms"
}

function Stop-Resolver {
    if ($core -and !$core.HasExited) {
        $core.Kill()
        if (!$core.WaitForExit(5000)) { throw 'CoreDNS did not exit' }
    }
}

function Get-PodIP($Name) {
    Invoke-Kube get pod $Name -o 'jsonpath={.status.podIP}'
}

function Test-Answers($Mode) {
    # New labs reserve .2 on the Pod subnet for the built-in DNS helper.
    $dns = (Get-PodIP client) -replace '\.\d+$','.2'
    $deadline = [DateTime]::UtcNow.AddSeconds(30)
    do {
        $result = & $k --kubeconfig $env:KUBECONFIG --request-timeout=60s exec client '--' python -c $probe $Mode $dns $relay $vip $backend $port $trust 2>&1
        if (!$LASTEXITCODE) {
            $result | Write-Host
            Write-Host "PASS $Mode"
            return
        }
        Start-Sleep -Milliseconds 500
    } while ([DateTime]::UtcNow -lt $deadline -and $Mode -in 'ready','manual','removed')
    throw "Failed $Mode - $result"
}

try {
    Write-Host "CoreDNS cache enabled: $($Cache.IsPresent)"
    Start-Lab red $apiPort
    $pki = "$($states.red)/pki"
    New-DnsIdentity $pki
    New-DnsConfig $pki $port $apiPort $Cache.IsPresent
    $trust = [Convert]::ToBase64String([IO.File]::ReadAllBytes("$pki/root.crt"))
    Start-Resolver
    # No Kubernetes API credentials enter the relay. The application has no DNS key.
    Invoke-Kube create secret generic relay "--from-file=$pki/client.crt" "--from-file=$pki/client.key" "--from-file=$pki/root.crt"
    $scriptText = Get-Content "$PSScriptRoot/relay.py" -Raw
    $server = @{name='relay';image=$image;command=@('python','-u','-c',$scriptText,"$port")
        securityContext=@{runAsUser=65534;allowPrivilegeEscalation=$false;capabilities=@{drop=@('ALL')}}
        volumeMounts=@(@{name='dns';mountPath='/dns';readOnly=$true})}
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name='relay'};spec=@{
        containers=@($server);volumes=@(@{name='dns';secret=@{secretName='relay'}})}}
    $backendServer = @{name='web';image=$image;command=@('python','-m','http.server','8080')
        securityContext=@{runAsUser=65534;allowPrivilegeEscalation=$false;capabilities=@{drop=@('ALL')}}
        readinessProbe=@{exec=@{command=@('test','!','-f','/tmp/drain')};periodSeconds=1;failureThreshold=1}}
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name='backend';labels=@{app='dns-test'}}
        spec=@{containers=@($backendServer)}}
    $ports = @(@{name='http';port=8080})
    foreach ($name in 'web','direct') {
        $spec = @{selector=@{app='dns-test'};ports=$ports}
        if ($name -eq 'direct') { $spec.clusterIP = 'None' }
        Submit-Object @{apiVersion='v1';kind='Service';metadata=@{name=$name};spec=$spec}
    }
    Submit-Object @{apiVersion='v1';kind='Service';metadata=@{name='alias'};spec=@{
        type='ExternalName';externalName='web.default.svc.cluster.local'}}
    Invoke-Kube wait pod/relay pod/backend --for=condition=Ready --timeout=90s
    $vip = Invoke-Kube get svc web -o 'jsonpath={.spec.clusterIP}'
    $backend = Get-PodIP backend
    $relay = Get-PodIP relay
    Test-Answers ready
    if ($Loopback) {
        & python -I -B "$PSScriptRoot/probe.py" loopback $pki $port $vip
        if ($LASTEXITCODE) { throw 'Loopback measurement failed' }
    }
    Test-Answers sample
    $core.Refresh()
    Write-Host "CoreDNS working set $([math]::Round($core.WorkingSet64 / 1MB,1)) MiB"
    Invoke-Kube exec backend '--' touch /tmp/drain
    Invoke-Kube wait pod/backend --for=condition=Ready=false --timeout=30s
    Test-Answers drained
    Invoke-Kube exec backend '--' rm /tmp/drain
    Invoke-Kube wait pod/backend --for=condition=Ready --timeout=30s
    Test-Answers ready

    # A documentation-only address tests DNS publication. Never connect to it.
    Submit-Object @{apiVersion='v1';kind='Service';metadata=@{name='manual'};spec=@{clusterIP='None';ports=$ports}}
    Submit-Object @{apiVersion='discovery.k8s.io/v1';kind='EndpointSlice';addressType='IPv4'
        metadata=@{name='manual';labels=@{'kubernetes.io/service-name'='manual';'endpointslice.kubernetes.io/managed-by'='dns-test'}}
        ports=@(@{name='http';port=8080;protocol='TCP'})
        endpoints=@(@{addresses=@('192.0.2.10');conditions=@{ready=$true}})}
    Start-Sleep -Seconds 2
    Test-Answers manual
    Start-Lab blue 19330
    Test-Answers isolation
    $env:KUBECONFIG = "$pki/admin.conf"
    Stop-Resolver
    Test-Answers offline
    Start-Resolver
    Test-Answers ready
    Invoke-Kube delete svc web
    Test-Answers removed
} catch {
    if ($pki) {
        foreach ($file in 'output.log','error.log') {
            if (Test-Path "$pki/$file") { Get-Content "$pki/$file" -Tail 6 }
        }
        & $k --kubeconfig "$pki/admin.conf" --request-timeout=5s get pods
        & $k --kubeconfig "$pki/admin.conf" --request-timeout=5s logs relay --tail=4
    }
    throw
} finally {
    $env:KUBECONFIG,$env:KUBECACHEDIR = $original
    Stop-Resolver
    $failed = @()
    foreach ($state in $states.Values) {
        $owner = (Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
        & $w --state $state down
        if ($LASTEXITCODE) { $failed += $state }
        $label = "label=io.winkube.cluster=$owner"
        foreach ($resource in 'container','image','volume','network') {
            $options = if ($resource -eq 'container') { '-aq' } else { '-q' }
            $remaining = docker $resource ls $options --filter $label
            if ($LASTEXITCODE -or $remaining) { $failed += $state }
        }
    }
    if ($failed) { throw "Cleanup incomplete. Retained $root" }
    if ((Test-Path -LiteralPath $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and
        (Split-Path -Parent $root) -eq $base -and (Split-Path -Leaf $root) -match '^dns-test-[a-f0-9]{32}$' -and
        !((Get-Item -LiteralPath $root).Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        Remove-Item -LiteralPath $root -Recurse -Force
    }
}
