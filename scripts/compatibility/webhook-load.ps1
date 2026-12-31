# Run only in the disposable profile created by test.ps1. Register unrelated
# Services while the upstream fixture holds its admission request open.
param(
    [Parameter(Mandatory)][string]$Kubectl,
    [Parameter(Mandatory)][string]$Config,
    [Parameter(Mandatory)][ValidateRange('Positive')][int]$Count
)
$ErrorActionPreference = 'Stop'
$items = foreach ($i in 1..$Count) {
    @{
        apiVersion = 'v1'
        kind = 'Service'
        metadata = @{name="background-$i";namespace='default';labels=@{'winkube-test'='background'}}
        spec = @{ports=@(@{port=80;targetPort=8080});selector=@{nonexistent='background'}}
    }
}
$batch = @{apiVersion='v1';kind='List';items=@($items)} | ConvertTo-Json -Depth 10 -Compress

# Start on registration instead of assuming a fixed image pull or startup time.
$registered = & $Kubectl --kubeconfig $Config get validatingwebhookconfigurations --watch --no-headers `
    -o 'custom-columns=HOOKS:.webhooks[*].name' |
    Where-Object { $_ -match 'deny-unwanted-configmap-data' } | Select-Object -First 1
if (!$registered) { throw 'The upstream admission webhook was not registered' }

$created = $batch | & $Kubectl --kubeconfig $Config create -f - -o name
if ($LASTEXITCODE -or @($created).Count -ne $Count) { throw 'Incomplete Service workload' }
Write-Output "Created $Count concurrent Services"
