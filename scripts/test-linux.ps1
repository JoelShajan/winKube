#Requires -Version 7.0
# Use a disposable, already enrolled cluster with CoreDNS installed.
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$Cluster,
    [Parameter(Mandatory)][string]$Node,
    [string]$Bin = (Join-Path $PSScriptRoot '../target/native'),
    [switch]$Restart
)
$ErrorActionPreference = 'Stop'
$exe = Join-Path (Resolve-Path -LiteralPath $Bin) 'winkube.exe'
function Invoke-LinuxLab {
    $result = & $exe --cluster $Cluster @args
    if ($LASTEXITCODE) { throw "winKube command failed: $args" }
    $result
}
function Get-NodeIdentity {
    $record = Invoke-LinuxLab kubectl get node $Node -o json | ConvertFrom-Json
    if ($record.status.nodeInfo.operatingSystem -ne 'linux' -or
        $record.metadata.labels.'winkube.local/worker' -or
        $record.status.addresses.type -notcontains 'InternalIP') {
        throw 'Select a stock Linux kubelet.'
    }
    $record.metadata.uid
}
Invoke-LinuxLab node list
$identity = Get-NodeIdentity
if ($Restart) {
    Invoke-LinuxLab restart
    if ((Get-NodeIdentity) -ne $identity) { throw 'Node identity changed on restart.' }
}
Invoke-LinuxLab kubectl wait --for=condition=Ready "node/$Node" --timeout=120s
if ((Invoke-LinuxLab kubectl get --raw "/api/v1/nodes/$Node/proxy/healthz") -ne 'ok') {
    throw 'Kubelet health check failed.'
}
Invoke-LinuxLab kubectl -n kube-system get configmap extension-apiserver-authentication -o name
$namespace = 'linux-test-' + [guid]::NewGuid().ToString('N')
Invoke-LinuxLab kubectl create namespace $namespace
try {
    $overrides = @{spec=@{nodeName=$Node}} | ConvertTo-Json -Compress
    Invoke-LinuxLab kubectl -n $namespace run check --restart=Never --image=registry.k8s.io/e2e-test-images/busybox:1.37.0-2 "--overrides=$overrides" --command '--' sh -c 'echo started; trap "exit 0" TERM; sleep 120 & wait'
    Invoke-LinuxLab kubectl -n $namespace wait pod/check --for=condition=Ready --timeout=120s
    if ((Invoke-LinuxLab kubectl -n $namespace logs check) -ne 'started') { throw 'Unexpected Pod log.' }
    $address = Invoke-LinuxLab kubectl -n default get svc kubernetes -o 'jsonpath={.spec.clusterIP}'
    $answer = Invoke-LinuxLab kubectl -n $namespace exec check '--' nslookup kubernetes.default.svc.cluster.local
    if (!$address -or ($answer -join " ") -notmatch [regex]::Escape($address)) {
        throw 'The DNS answer did not contain the Kubernetes Service address.'
    }
    "Verified external kubelet $Node and cluster DNS."
} finally {
    Invoke-LinuxLab kubectl delete namespace $namespace --wait=false
}
