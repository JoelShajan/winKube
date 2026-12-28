#Requires -Version 7.3
using namespace System.Net.Http
using namespace System.Security.Cryptography.X509Certificates

<#
.SYNOPSIS
Measure one disposable control plane with synthetic Node records and ConfigMap churn.
.DESCRIPTION
Uses no workers, Pods or container engine. The single test client starts at most
25 API requests per second. Startup, seeding and restart are outside the timed load.
Latency includes the loopback TLS request and response body, excluding JSON parsing.
#>
param(
    [string]$Bin = (Join-Path $PSScriptRoot '../target/native'),
    [ValidateRange(1024,65533)][int]$ApiPort = 19280,
    [ValidateRange(1,250)][int]$Nodes = 250,
    [ValidateRange(5,120)][int]$Seconds = 120
)
$ErrorActionPreference = 'Stop'
$w = Join-Path (Resolve-Path -LiteralPath $Bin).Path 'winkube.exe'
$base = (Resolve-Path -LiteralPath "$PSScriptRoot/../target").Path
$root = Join-Path $base ('load-test-' + [guid]::NewGuid().ToString('N'))
$state = Join-Path $root 'winKubeProfiles/lab-load'
$nodePath = '/api/v1/nodes'
$configPath = '/api/v1/namespaces/default/configmaps'
$clock = [Diagnostics.Stopwatch]::StartNew()
$pacing = [Diagnostics.Stopwatch]::StartNew()
$latency = @{}
$client = $null
$ca = $null
$admin = $null

function Invoke-Lab {
    & $w --state $state @args | Out-Host
    if ($LASTEXITCODE) { throw "Lab command failed: $args" }
}

function New-LabClient {
    # Trust only this lab's CA. Keep certificate name checks enabled.
    $policy = [X509ChainPolicy]::new()
    $policy.TrustMode = 'CustomRootTrust'
    $policy.RevocationMode = 'NoCheck'
    $policy.DisableCertificateDownloads = $true
    [void]$policy.CustomTrustStore.Add($ca)
    $handler = [SocketsHttpHandler]::new()
    $handler.UseProxy = $false
    $handler.AllowAutoRedirect = $false
    $handler.SslOptions.CertificateChainPolicy = $policy
    $handler.SslOptions.ClientCertificates = [X509CertificateCollection]::new()
    [void]$handler.SslOptions.ClientCertificates.Add($admin)
    $http = [HttpClient]::new($handler)
    $http.BaseAddress = "https://127.0.0.1:$ApiPort"
    $http.Timeout = [TimeSpan]::FromSeconds(5)
    return $http
}

function Invoke-LabRequest([string]$Method, [string]$Path, $Body = $null, [string]$Sample = '') {
    if ($clock.Elapsed.TotalSeconds -gt 300) { throw 'Test time limit reached.' }
    $request = [HttpRequestMessage]::new([HttpMethod]::new($Method), $Path)
    $response = $null
    try {
        if ($null -ne $Body) {
            $type = if ($Method -eq 'PATCH') { 'application/merge-patch+json' } else { 'application/json' }
            $request.Content = [StringContent]::new(($Body | ConvertTo-Json -Depth 10 -Compress), [Text.Encoding]::UTF8, $type)
        }
        $wait = 40 - $pacing.Elapsed.TotalMilliseconds
        if ($wait -gt 0) { [Threading.Thread]::Sleep([int][Math]::Ceiling($wait)) }
        $pacing.Restart()
        $response = $client.SendAsync($request).GetAwaiter().GetResult()
        $text = $response.Content.ReadAsStringAsync().GetAwaiter().GetResult()
        $ms = $pacing.Elapsed.TotalMilliseconds
        if (!$response.IsSuccessStatusCode) { throw "$Method $Path failed with HTTP $([int]$response.StatusCode)." }
        if ($Sample) {
            if (!$latency.ContainsKey($Sample)) { $latency[$Sample] = [Collections.Generic.List[double]]::new() }
            $latency[$Sample].Add($ms)
        }
        return $text
    } finally {
        if ($response) { $response.Dispose() }
        $request.Dispose()
    }
}

function Get-LabFootprint {
    if ((Invoke-LabRequest GET /readyz) -ne 'ok') { throw 'The test API lost readiness.' }
    $processes = foreach ($line in Get-Content -LiteralPath "$state/ready") {
        if ($line -match '^(etcd|kube-apiserver|kube-controller-manager|kube-scheduler) (\d+)$') {
            $proc = Get-Process -Id $Matches[2]
            if ($proc.ProcessName -ne $Matches[1]) { throw 'Control plane PID changed.' }
            $proc
        }
    }
    if ($processes.Count -ne 4) { throw 'Expected four native control plane processes.' }
    $working = ($processes.WorkingSet64 | Measure-Object -Sum).Sum
    $private = ($processes.PrivateMemorySize64 | Measure-Object -Sum).Sum
    if ($private -gt 2200MB) { throw 'Control plane private memory exceeded the test budget.' }
    [pscustomobject]@{
        WorkingSetMiB = [Math]::Round($working/1MB,1)
        PrivateMiB = [Math]::Round($private/1MB,1)
        CPU = ($processes.CPU | Measure-Object -Sum).Sum
    }
}

function Update-NodeHeartbeat([int]$Index, [string]$Sample = '') {
    $capacity = @{ cpu='1'; memory='256Mi'; pods='5' }
    $ready = @{ type='Ready'; status='True'; reason='SyntheticFixture'; lastHeartbeatTime=[DateTime]::UtcNow.ToString('o') }
    $patch = @{ status=@{ capacity=$capacity; allocatable=$capacity; conditions=@($ready) } }
    $null = Invoke-LabRequest PATCH "$nodePath/fixture-$Index/status" $patch $Sample
}

function Assert-LabNodes($Expected) {
    $list = Invoke-LabRequest GET $nodePath | ConvertFrom-Json
    if ($list.items.Count -ne $Expected.Count) { throw 'Node count changed.' }
    foreach ($node in $list.items) {
        if ($Expected[$node.metadata.name] -ne $node.metadata.uid) { throw 'Node identity changed.' }
        if (!($node.status.conditions | Where-Object { $_.type -eq 'Ready' -and $_.status -eq 'True' })) {
            throw "Node $($node.metadata.name) lost readiness."
        }
    }
}

try {
    $original = $env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA = $root
        & $w create load --api-port $ApiPort | Out-Host
        if ($LASTEXITCODE) { throw 'Profile creation failed.' }
    } finally { $env:LOCALAPPDATA = $original }
    Invoke-Lab up
    $ca = [X509Certificate2]::new("$state/pki/ca.crt")
    # Schannel requires an imported private key for client authentication.
    $pem = [X509Certificate2]::CreateFromPemFile("$state/pki/admin.crt","$state/pki/admin.key")
    try { $admin = [X509Certificate2]::new($pem.Export([X509ContentType]::Pfx)) }
    finally { $pem.Dispose() }
    $client = New-LabClient
    $baseline = Get-LabFootprint
    $ids = @{}
    Assert-LabNodes $ids
    foreach ($i in 1..$Nodes) {
        $name = "fixture-$i"
        $node = @{ apiVersion='v1'; kind='Node'; metadata=@{ name=$name } }
        $result = Invoke-LabRequest POST $nodePath $node | ConvertFrom-Json
        $ids[$name] = $result.metadata.uid
        Update-NodeHeartbeat $i
        if ($i % 25 -eq 0) { $null = Get-LabFootprint }
    }
    Assert-LabNodes $ids
    $before = Get-LabFootprint
    $peak = $before.WorkingSetMiB
    $round = 0
    $load = [Diagnostics.Stopwatch]::StartNew()
    while ($load.Elapsed.TotalSeconds -lt $Seconds) {
        # Use unique names to exercise create/read/delete with one live fixture.
        $name = "churn-$round"
        $obj = @{apiVersion='v1'; kind='ConfigMap'; metadata=@{name=$name}; data=@{value="$round"}}
        $null = Invoke-LabRequest POST $configPath $obj 'createConfig'
        $check = Invoke-LabRequest GET "$configPath/$name" -Sample 'getConfig' | ConvertFrom-Json
        if ($check.data.value -ne "$round") { throw 'Unexpected ConfigMap contents.' }
        $null = Invoke-LabRequest DELETE "$configPath/$name" -Sample 'deleteConfig'
        $null = Invoke-LabRequest GET $nodePath -Sample 'listNodes'
        foreach ($i in 0..15) { Update-NodeHeartbeat (1 + ((16*$round + $i) % $Nodes)) 'patchStatus' }
        $round++
        $current = Get-LabFootprint
        $peak = [Math]::Max($peak, $current.WorkingSetMiB)
    }
    $load.Stop()
    Assert-LabNodes $ids
    $client.Dispose()
    $restart = [Diagnostics.Stopwatch]::StartNew()
    Invoke-Lab restart
    $client = New-LabClient
    $null = Get-LabFootprint
    Assert-LabNodes $ids
    $restart.Stop()
    $summary = foreach ($op in $latency.Keys | Sort-Object) {
        $values = $latency[$op].ToArray()
        [array]::Sort($values)
        [pscustomobject]@{
            Operation = $op
            Samples = $values.Count
            P50ms = [Math]::Round($values[[Math]::Ceiling($values.Count*0.50)-1],2)
            P95ms = [Math]::Round($values[[Math]::Ceiling($values.Count*0.95)-1],2)
        }
    }
    $summary | Format-Table | Out-Host
    [pscustomobject]@{
        SyntheticNodes = $Nodes
        DurationSec = [Math]::Round($load.Elapsed.TotalSeconds,2)
        ConfigMapsCreatedAndDeleted = $round
        BaselineWorkingSetMiB = $baseline.WorkingSetMiB
        PeakSampledWorkingSetMiB = $peak
        FinalWorkingSetMiB = $current.WorkingSetMiB
        FinalPrivateMiB = $current.PrivateMiB
        AverageCores = [Math]::Round(($current.CPU - $before.CPU) / $load.Elapsed.TotalSeconds,3)
        RestartAndVerifySec = [Math]::Round($restart.Elapsed.TotalSeconds,2)
    }
} finally {
    if ($client) { $client.Dispose() }
    if ($admin) { $admin.Dispose() }
    if ($ca) { $ca.Dispose() }
    if (Test-Path -LiteralPath "$state/cluster.toml") { Invoke-Lab down }
    if (Test-Path -LiteralPath $root) {
        $item = Get-Item -LiteralPath $root -Force
        if ($item.FullName -ne $root -or $item.Parent.FullName -ne $base -or
            $item.Name -notmatch '^load-test-[0-9a-f]{32}$' -or $item.Attributes -band [IO.FileAttributes]::ReparsePoint) {
            throw 'Unexpected temporary profile path.'
        }
        Remove-Item -LiteralPath $root -Recurse -Force
    }
}
