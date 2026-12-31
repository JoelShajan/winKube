# Run the official Linux cgroup assertions against the Windows API server.
# The caller supplies a disposable profile and the verified test selection.
param(
    [Parameter(Mandatory)][string]$Tools,
    [Parameter(Mandatory)][string]$Config,
    [Parameter(Mandatory)][string]$Results,
    [Parameter(Mandatory)][string]$Focus,
    [Parameter(Mandatory)][int]$Port
)
$ErrorActionPreference = 'Stop'
$toolsDir = (Resolve-Path -LiteralPath $Tools).Path
if ((Get-FileHash "$toolsDir/e2e.test").Hash -ne '9cecabf8eb35bc8ba2fee9423fe04e4e1f7fcf12432e876f5d6cba0f40fdd265' -or
    (Get-FileHash "$toolsDir/kubectl").Hash -ne 'dbb78632a3ce9f64c5dbe98bf4200d3063ef67f806745cdf95caf0e1497f4ca8') {
    throw 'Expected Kubernetes v1.37.4 Linux amd64 test binary and kubectl'
}

# The test binary needs glibc. Keep the generated client configuration in
# memory inside the runner. Only the disposable report directory is writable.
$image = 'python@sha256:239247b4474bd06f64928957080b8b3f0e6b889288c1d1c9cbe77ad489628254'
$options = @('run','--rm','--cap-drop','ALL','--security-opt','no-new-privileges',
    '--read-only','--tmpfs','/tmp','--user','65534:65534','-e','HOME=/tmp')
$addresses = @(docker @options $image getent ahostsv4 host.docker.internal)
if ($LASTEXITCODE -or !$addresses.Count) { throw 'Cannot resolve the Docker Desktop host' }
$address = ($addresses[0] -split '\s+')[0]
$configData = Get-Content -LiteralPath $Config -Raw | ConvertFrom-Json
if ($configData.clusters.Count -ne 1 -or $configData.clusters[0].cluster.server -ne "https://127.0.0.1:$Port") {
    throw 'Unexpected test endpoint'
}
# Use a DNS name covered by the API certificate. Keep verification enabled.
$configData.clusters[0].cluster.server = "https://kubernetes.default.svc:$Port"
New-Item -ItemType Directory -Path $Results | Out-Null
$options += @('-i','--add-host',"kubernetes.default.svc:$address",'-e',"GOMAXPROCS=$env:GOMAXPROCS",
    '--mount',"type=bind,source=$toolsDir,target=/tools,readonly",
    '--mount',"type=bind,source=$Results,target=/reports",
    $image,'sh','-ec','umask 077; cat > /tmp/test.conf; /tools/kubectl --kubeconfig=/tmp/test.conf get --raw=/readyz; exec /tools/e2e.test "$@"','runner')
$configData | ConvertTo-Json -Depth 24 -Compress | docker @options "--ginkgo.focus=$Focus" `
    --ginkgo.timeout=45m --ginkgo.no-color --ginkgo.silence-skips --ginkgo.seed=941 `
    --kubeconfig=/tmp/test.conf --kubectl-path=/tools/kubectl --provider=skeleton --clean-start=false `
    --gather-metrics-at-teardown=false --gather-suite-metrics-at-teardown=false --gather-resource-usage=false `
    --report-dir=/reports --dump-logs-on-failure=false
