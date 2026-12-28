#Requires -Version 7.4
# Only the APIService objects in a newly created test lab change.
param(
    [Parameter(Mandatory)][string]$MetricsServer,
    [Parameter(Mandatory)][string]$Bridge,
    [string]$Bin = (Join-Path $PSScriptRoot '../../target/native')
)
$ErrorActionPreference = 'Stop'
$exe = (Resolve-Path -LiteralPath $MetricsServer).Path
$adapter = (Resolve-Path -LiteralPath $Bridge).Path
if ((Get-FileHash $exe).Hash -ne 'd22e7e41ba53e10a60141f0a5c59d8de8fb8b717163d6c51961f4970e9342ddc') {
    throw 'Expected Metrics Server v0.9.2 windows/amd64'
}
if ((docker context show) -ne 'desktop-linux' -or $env:DOCKER_HOST -or (docker info --format '{{.OSType}}') -ne 'linux') {
    throw 'Use a local Docker Desktop Linux engine'
}
$base = (Resolve-Path "$PSScriptRoot/../../target").Path
$root = Join-Path $base ('resource-test-' + [guid]::NewGuid().ToString('N'))
$state = "$root/winKubeProfiles/lab-compare"
$pki = "$state/pki"
$w = Join-Path (Resolve-Path $Bin) winkube.exe
$k = Join-Path (Resolve-Path $Bin) kubectl.exe
$manifest = Join-Path $PSScriptRoot '../../docs/examples/autoscaling.yaml'
$api = '/apis/metrics.k8s.io/v1beta1'
$original = $env:KUBECONFIG,$env:KUBECACHEDIR,$env:NO_PROXY
$env:KUBECONFIG = "$pki/admin.conf"
$env:KUBECACHEDIR = "$root/cache"
$env:NO_PROXY = '127.0.0.0/8,localhost'
$server = $source = $owner = $null
$generation = 0

function Invoke-Kube {
    $out = & $k --kubeconfig "$pki/admin.conf" --cache-dir $env:KUBECACHEDIR --request-timeout=120s @args
    if ($LASTEXITCODE) { throw "kubectl $($args[0]) failed" }
    $out
}

function Stop-Fixture($Process) {
    if ($Process -and !$Process.HasExited) {
        $Process.Kill()
        if (!$Process.WaitForExit(5000)) { throw 'Test process did not exit' }
    }
}

function New-Identity {
    Invoke-Kube create serviceaccount candidate
    Invoke-Kube create clusterrole candidate '--verb=get,list,watch' '--resource=nodes,pods'
    Invoke-Kube create clusterrolebinding candidate --clusterrole=candidate --serviceaccount=default:candidate
    Invoke-Kube create clusterrolebinding candidate-auth --clusterrole=system:auth-delegator --serviceaccount=default:candidate
    $token = Invoke-Kube create token candidate --duration=15m
    $config = @{
        apiVersion='v1';kind='Config';'current-context'='lab'
        clusters=@(@{name='lab';cluster=@{server='https://127.0.0.1:19360';'certificate-authority'='ca.crt'}})
        users=@(@{name='candidate';user=@{token=$token}})
        contexts=@(@{name='lab';context=@{cluster='lab';user='candidate'}})
    }
    $config | ConvertTo-Json -Depth 8 | Set-Content "$pki/experiment.conf" -Encoding utf8NoBOM
    & $k --kubeconfig "$pki/experiment.conf" auth can-i get secrets --quiet
    if ($LASTEXITCODE -ne 1) { throw 'Unexpected Secret access' }
    & $k --kubeconfig "$pki/experiment.conf" auth can-i list pods --all-namespaces --quiet
    if ($LASTEXITCODE) { throw 'Missing Pod permission' }
}

function Start-Candidate {
    $script:generation++
    $arguments = @(
        '--kubeconfig=experiment.conf','--authentication-kubeconfig=experiment.conf',
        '--authorization-kubeconfig=experiment.conf','--authentication-skip-lookup',
        '--requestheader-client-ca-file=metrics/ca.crt','--requestheader-allowed-names=winkube-metrics-proxy',
        '--tls-cert-file=metrics/server.crt','--tls-private-key-file=metrics/server.key',
        '--bind-address=127.0.0.1','--secure-port=19366','--kubelet-port=19365',
        '--kubelet-preferred-address-types=InternalIP','--kubelet-certificate-authority=scrape-ca.crt',
        '--metric-resolution=10s','--kubelet-request-timeout=4s','--node-selector=winkube.local/worker=http'
    )
    $script:timer = [Diagnostics.Stopwatch]::StartNew()
    $script:server = Start-Process -FilePath $exe -ArgumentList $arguments -WorkingDirectory $pki -PassThru -WindowStyle Hidden -RedirectStandardError "$pki/server-$generation.log" -RedirectStandardOutput "$pki/out-$generation.log"
}

function Wait-Sample {
    $deadline = [DateTime]::UtcNow.AddSeconds(75)
    do {
        if ($server.HasExited -or $source.HasExited) { throw 'Experiment process stopped' }
        $out = & $k --kubeconfig "$pki/admin.conf" --request-timeout=5s get --raw "$api/namespaces/default/pods?labelSelector=app%3Dwk-scale" 2>$null
        if (!$LASTEXITCODE) {
            $items = ($out | ConvertFrom-Json).items
            if ($items.Count -eq 1 -and $items[0].metadata.name -eq $pod -and $items[0].containers[0].usage.memory) {
                Write-Host "First sample observed after $($timer.ElapsedMilliseconds) ms, window $($items[0].window)"
                return
            }
        }
        Start-Sleep -Seconds 1
    } while ([DateTime]::UtcNow -lt $deadline)
    throw 'No candidate measurement'
}

. "$PSScriptRoot/checks.ps1"
try {
    $local = $env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA = $root
        & $w create compare --api-port 19360 --nodes 9
        if ($LASTEXITCODE) { throw 'Profile creation failed' }
    } finally { $env:LOCALAPPDATA = $local }
    $owner = (Get-FileHash "$pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    & $w --state $state up --engine docker
    if ($LASTEXITCODE) { throw 'Lab startup failed' }
    Invoke-Kube wait apiservice/v1.metrics.k8s.io apiservice/v1beta1.metrics.k8s.io --for=condition=Available --timeout=45s
    Invoke-Kube apply -f $manifest
    Invoke-Kube rollout status deployment/wk-scale --timeout=90s
    $pod = Invoke-Kube get pods -l app=wk-scale -o 'jsonpath={.items[0].metadata.name}'
    New-Identity
    $source = Start-Process -FilePath $adapter -WorkingDirectory $pki -PassThru -WindowStyle Hidden -RedirectStandardError "$pki/source.log"
    for ($i=0; $i -lt 100 -and !(Test-Path "$pki/scrape-ca.crt"); $i++) {
        if ($source.HasExited) { throw 'Adapter startup failed' }
        Start-Sleep -Milliseconds 100
    }
    if (!(Test-Path "$pki/scrape-ca.crt")) { throw 'Missing scrape certificate' }
    $code = curl.exe -sS --noproxy '*' --cacert "$pki/scrape-ca.crt" --max-time 5 -o NUL -w '%{http_code}' https://127.0.0.1:19365/metrics/resource
    if ($LASTEXITCODE -or $code -ne '401') { throw "Expected anonymous scrape denial, got $code" }
    # A running container needs two valid readings before its Node total is available.
    $deadline = [DateTime]::UtcNow.AddSeconds(45)
    do {
        $before = Invoke-Kube get --raw '/apis/metrics.k8s.io/v1/nodes' | ConvertFrom-Json
        if ($before.items.Count -eq 9) { break }
        Start-Sleep -Seconds 1
    } while ([DateTime]::UtcNow -lt $deadline)
    if ($before.items.Count -ne 9) { throw 'Missing baseline nodes' }
    Write-Host 'Built-in API returned all nine nodes'
    # Reuse the disposable lab's aggregation certificate and service DNS name.
    # Both original routes must be gone before we measure the candidate.
    Invoke-Kube delete apiservice v1.metrics.k8s.io
    Invoke-Kube patch apiservice v1beta1.metrics.k8s.io --type=merge -p '{"spec":{"service":{"port":19366}}}'
    $env:KUBECACHEDIR = "$root/candidate-cache"
    Start-Candidate
    Wait-Sample
    Test-Discovery
    Test-IdleNode
    Test-Scaling
    Test-Recovery
    Invoke-Kube delete -f $manifest --cascade=foreground --timeout=60s
    Start-Sleep -Seconds 12
    if ((Invoke-Kube get --raw "$api/pods" | ConvertFrom-Json).items.Count) { throw 'Deleted Pod still reported' }
    Write-Host 'Metrics Server experiment passed'
} catch {
    foreach ($log in @("server-$generation.log","out-$generation.log",'source.log')) {
        if (Test-Path "$pki/$log") { Get-Content "$pki/$log" -Tail 9 }
    }
    if (Test-Path "$state/ready") {
        & $k --kubeconfig "$pki/admin.conf" get pods,hpa
        & $k --kubeconfig "$pki/admin.conf" get apiservice v1beta1.metrics.k8s.io
    }
    throw
} finally {
    $env:KUBECONFIG,$env:KUBECACHEDIR,$env:NO_PROXY = $original
    Stop-Fixture $server
    Stop-Fixture $source
    if ($owner) {
        & $w --state $state down
        if ($LASTEXITCODE) { throw "Cleanup failed, retained $root" }
        foreach ($resource in 'container','image','volume','network') {
            $options = if ($resource -eq 'container') { '-aq' } else { '-q' }
            $remaining = docker $resource ls $options --filter "label=io.winkube.cluster=$owner"
            if ($LASTEXITCODE -or $remaining) { throw "Check $resource cleanup in $root" }
        }
    }
    if ((Test-Path -LiteralPath $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and
        (Split-Path -Parent $root) -eq $base -and (Split-Path -Leaf $root) -match '^resource-test-[a-f0-9]{32}$' -and
        !((Get-Item -LiteralPath $root).Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        Remove-Item -LiteralPath $root -Recurse -Force
    }
}
