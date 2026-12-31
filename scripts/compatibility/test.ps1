#Requires -Version 7.4
# Run one recorded selection against a new three-node profile. Each invocation
# owns its state. Never run upstream end-to-end cases against an existing lab.
param(
    [Parameter(Mandatory)][string]$Group,
    [Parameter(Mandatory)][string]$TestBin,
    [Parameter(Mandatory)][string]$Bin,
    [ValidateRange('Positive')][int]$ConcurrentServices
)
$ErrorActionPreference = 'Stop'
if ($ConcurrentServices -and $Group -ne 'admission') { throw 'Use -ConcurrentServices with -Group admission' }
$load = $null
$groups = Import-PowerShellDataFile "$PSScriptRoot/groups.psd1"
if (!$groups.ContainsKey($Group) -and $Group -notin 'controls','jobs') { throw 'Unknown compatibility group' }
$test = (Resolve-Path -LiteralPath $TestBin).Path
$e = Join-Path $test e2e.test.exe
$g = Join-Path $test ginkgo.exe
if ((Get-FileHash $e).Hash -ne '5183258a3d6a4c9c32edf4f1b49990933e19c1d15486fba81efc7a79db0e96fc' -or
    (Get-FileHash $g).Hash -ne '3f8f4c17cf0df6b2c9a4e9bd60a8d661a0086cf6b595dfa3355564fdd4858401') {
    throw 'Expected official Kubernetes v1.37.4 Windows amd64 test binaries'
}
$programs = (Resolve-Path -LiteralPath $Bin).Path
$w = Join-Path $programs winkube.exe
$k = Join-Path $programs kubectl.exe
if ((docker context show) -ne 'desktop-linux' -or $env:DOCKER_HOST -or (docker info --format '{{.OSType}}') -ne 'linux') {
    throw 'Select a local Docker Desktop Linux engine'
}
$base = (Resolve-Path "$PSScriptRoot/../../target").Path
$repo = (Resolve-Path "$PSScriptRoot/../../upstream").Path
$source = go -C $repo list -mod=readonly -m -f '{{.Dir}}' k8s.io/kubernetes
if ($LASTEXITCODE -or !$source -or !(Test-Path "$source/test/fixtures/doc-yaml/user-guide/update-demo/nautilus-rc.yaml.in")) {
    throw 'Download the pinned Kubernetes Go module for its test fixtures'
}
$lab = if ($Group -in 'serial','taints','final','preemption','hostPortConflict') { 'serial' } else { 'conform' }
$port = if ($Group -in 'smoke','jobs','resize') { 19460 } elseif ($lab -eq 'serial') { 19440 } else { 19420 }
$root = Join-Path $base ('compat-test-' + [guid]::NewGuid().ToString('N'))
$state = "$root/winKubeProfiles/lab-$lab"
$config = "$state/pki/test.conf"
$results = "$state/results"
$save = $env:LOCALAPPDATA,$env:KUBECONFIG,$env:KUBECACHEDIR,$env:PATH,$env:NO_PROXY,$env:GOMAXPROCS
$owner = $null
$failed = $false
try {
    $env:LOCALAPPDATA = $root
    $env:KUBECONFIG = $config
    $env:KUBECACHEDIR = "$root/cache"
    $env:PATH = "$programs;" + $env:PATH
    $env:NO_PROXY = '127.0.0.0/8,localhost'
    $env:GOMAXPROCS = '2'
    & $w create $lab --api-port $port --nodes 3
    if ($LASTEXITCODE) { throw 'Profile creation failed' }
    $env:LOCALAPPDATA = $save[0]
    $owner = (Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    & $w --state $state up --engine docker
    if ($LASTEXITCODE) { throw 'Lab startup failed' }

    # The upstream runner resolves relative keys from its working directory.
    # Publish a self-contained copy only inside this profile's private PKI.
    & $k --kubeconfig "$state/pki/admin.conf" config view --raw --minify --flatten -o json |
        Set-Content -LiteralPath $config -Encoding utf8NoBOM
    if ($LASTEXITCODE -or (& $k config view --minify -o 'jsonpath={.clusters[0].cluster.server}') -ne "https://127.0.0.1:$port") {
        throw 'Wrong API endpoint'
    }
    if ($Group -eq 'controls') {
        & "$PSScriptRoot/probes.ps1" -Kubectl $k -Config $config
        return
    }
    if ($Group -eq 'jobs') {
        & "$PSScriptRoot/jobs.ps1" -Kubectl $k -Config $config
        return
    }
    $plan = $groups[$Group]
    # Use the existing smoke-test concurrency for focused Service checks.
    if ($Group -in 'volumes','volumeModes') { $plan.Workers = $groups.state.Workers }
    if ($Group -in 'admission','apiExtensions','apiProxy','nodeNetwork') { $plan.Workers = $groups.traffic.Workers }
    if ($Group -in 'preemption','hostPortConflict') { $plan.Workers = $groups.serial.Workers }
    $plan.Workers ??= $groups.smoke.Workers
    $cases = @(& $e --list-tests | ForEach-Object {
        if ($_ -match '^\s+\S+\.go:\d+: (.*\[Conformance\].*)$') { $Matches[1].Trim() }
    })
    if ($LASTEXITCODE -or $cases.Count -ne 462) { throw 'Unexpected Kubernetes catalog' }
    $names = foreach ($id in $plan.Ids) {
        if ($id -lt 1 -or $id -gt $cases.Count) { throw 'Invalid case number' }
        $cases[$id-1]
    }
    if (193 -in $plan.Ids -and !(Get-Command diff.exe -ErrorAction SilentlyContinue)) {
        throw 'Put GNU diff.exe on PATH for the kubectl diff test'
    }
    $focus = '(' + (($names | ForEach-Object { '\Q' + $_ + '\E' }) -join '|') + ')$'
    $common = @("--kubeconfig=$config","--kubectl-path=$k","--repo-root=$source",'--provider=skeleton',
        '--clean-start=false','--gather-metrics-at-teardown=false','--gather-suite-metrics-at-teardown=false',
        '--gather-resource-usage=false',"--report-dir=$results",'--dump-logs-on-failure=true')
    # Raw test output can include cluster details. Keep it private and export
    # only the matched case names, status and timings.
    if ($ConcurrentServices) {
        $load = Start-ThreadJob -FilePath "$PSScriptRoot/webhook-load.ps1" -ArgumentList $k,$config,$ConcurrentServices
    }
    if ($Group -eq 'resize') {
        # The cgroup checks use constants compiled for the runner OS.
        & "$PSScriptRoot/resize.ps1" -Tools "$test/linux" -Config $config -Results $results -Focus $focus -Port $port *> "$state/suite.log"
    } elseif ($plan.Workers -eq 1) {
        & $e --ginkgo.timeout=45m --ginkgo.no-color --ginkgo.silence-skips --ginkgo.seed=941 --ginkgo.focus=$focus @common *> "$state/suite.log"
    } else {
        & $g --procs=$($plan.Workers) --timeout=45m --no-color --silence-skips --seed=941 --focus=$focus $e -- @common *> "$state/suite.log"
    }
    $failed = $LASTEXITCODE -ne 0
    if ($load) {
        if ($load.State -eq 'Failed') { Receive-Job $load -ErrorAction Stop }
        if ($load.State -ne 'Completed') { throw 'Service creation did not complete during the webhook test' }
        Receive-Job $load -ErrorAction Stop
        if (!$failed) {
            # Use the network suite's readiness budget. A passing admission
            # request must not hide dropped or permanently deferred Services.
            $services = & $k --kubeconfig $config get services -n default -l winkube-test=background -o json | ConvertFrom-Json
            if ($LASTEXITCODE -or $services.items.Count -ne $ConcurrentServices) { throw 'Incomplete Service inventory' }
            $deadline = [DateTime]::UtcNow.AddSeconds(120)
            do {
                $active = docker ps --filter "label=io.winkube.cluster=$owner" --filter label=io.winkube.relay --format '{{.Label "io.winkube.relay"}}'
                if ($LASTEXITCODE) { throw 'Cannot read relay inventory' }
                $pending = @($services.items | Where-Object { $_.spec.clusterIP -notin $active })
                if (!$pending.Count) { break }
                Start-Sleep -Seconds 1
            } while ([DateTime]::UtcNow -lt $deadline)
            if ($pending.Count) { throw "Missing relays for $($pending.Count) Services" }
            Write-Host "Verified all $ConcurrentServices Service relays"
        }
    }
    [xml]$report = Get-Content -LiteralPath "$results/junit_01.xml" -Raw
    $rows = @($report.testsuites.testsuite.testcase | ForEach-Object {
        $name = $_.name -replace '^\[It\] ', ''
        if ($name -cin $names) {
            [pscustomobject]@{Id=1+[array]::IndexOf($cases,$name); Name=$name; Status=$_.status; Seconds=$_.time}
        }
    })
    if ($rows.Count -ne $plan.Ids.Count) { throw 'Incomplete test report' }
    $csv = "$root-$Group.csv"
    $rows | Sort-Object Id | Export-Csv -LiteralPath $csv -NoTypeInformation
    $rows | Group-Object Status | Format-Table Count,Name
    Write-Host "Results in $csv"
} finally {
    if ($load) { Remove-Job $load -Force -ErrorAction Continue }
    $env:LOCALAPPDATA,$env:KUBECONFIG,$env:KUBECACHEDIR,$env:PATH,$env:NO_PROXY,$env:GOMAXPROCS = $save
    if ($owner) {
        & $w --state $state down
        if ($LASTEXITCODE) { throw "Cleanup failed. Retained $root" }
        # A missing ownership label must not hide a leaked attempt volume.
        # Report the leftover without authorizing removal from its name.
        $volumes = docker volume ls --format '{{.Name}}' | Where-Object { $_ -like "winkube-$owner-*" }
        if ($LASTEXITCODE -or $volumes) { throw "Check private volume cleanup in $root" }
        foreach ($resource in 'container','volume','network','image') {
            $options = if ($resource -eq 'container') { '-aq' } else { '-q' }
            $remaining = docker $resource ls $options --filter "label=io.winkube.cluster=$owner"
            if ($LASTEXITCODE -or $remaining) { throw "Check $resource cleanup in $root" }
        }
    }
    if ((Test-Path -LiteralPath $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and
        (Split-Path -Parent $root) -eq $base -and (Split-Path -Leaf $root) -match '^compat-test-[a-f0-9]{32}$' -and
        !((Get-Item -LiteralPath $root).Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        Remove-Item -LiteralPath $root -Recurse -Force
    }
}
if ($failed) { throw 'Upstream tests reported failures. See the exported results.' }
