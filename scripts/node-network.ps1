# Use the red lab, application and readiness checks from test-network.ps1.
$nodes = (Invoke-Kube get nodes -o json | ConvertFrom-Json).items
$addresses = @{}
foreach ($node in $nodes) {
    $ip = ($node.status.addresses | Where-Object type -eq InternalIP).address
    if (!$ip -or $ip -like '127.*' -or $ip -in $addresses.Values) { throw 'Invalid node address' }
    $addresses[$node.metadata.name] = $ip
    Wait-Check client ($queries + "`nassert get('$ip', $nodePort) in {'$a','$b'}")
}
$endpoint = (Invoke-Kube get endpointslice -l kubernetes.io/service-name=kubernetes -o json | ConvertFrom-Json).items[0]
$server = $endpoint.endpoints[0].addresses[0]
$securePort = $endpoint.ports[0].port
Wait-Check client @"
import socket, ssl
ctx=ssl.create_default_context(cafile='/var/run/secrets/kubernetes.io/serviceaccount/ca.crt')
with socket.create_connection(('$server',$securePort),timeout=5) as raw:
    with ctx.wrap_socket(raw,server_hostname='kubernetes.default.svc') as tls:
        assert tls.getpeercert()
"@
Write-Host 'Verified NodePort on each node and TLS at the advertised API endpoint'

# Ask Windows for a free loopback port. Both logical nodes must be able to
# use it. The scheduler also permits UDP and TCP on the same numeric port.
$socket = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback,0)
$socket.Start()
try { $port = $socket.LocalEndpoint.Port } finally { $socket.Stop() }
function New-PortPod($Name,$Node) {
    $member = @{name='app';image=$container.image;command=$container.command;args=$container.args
        ports=@(@{containerPort=8000;hostPort=$port},@{containerPort=9999;hostPort=$port;protocol='UDP'})}
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name=$Name};spec=@{nodeName=$Node
        automountServiceAccountToken=$false;terminationGracePeriodSeconds=1;containers=@($member)}}
}
New-PortPod port-a winkube-local
New-PortPod port-b winkube-local-2
Invoke-Kube wait pod/port-a pod/port-b --for=condition=Ready --timeout=120s
foreach ($case in @(@('port-a','winkube-local','127.0.0.1'),@('port-b','winkube-local-2','127.0.0.2'))) {
    $name,$node,$loop = $case
    $ip = $addresses[$node]
    Wait-Check client ($queries + "`n" + @"
assert get('$ip',$port)=='$name'
s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM)
s.settimeout(2)
s.sendto(b'hello',('$ip',$port))
assert s.recv(200)==b'hello:$name'
"@)
    $response = Invoke-WebRequest -NoProxy -TimeoutSec 5 "http://${loop}:$port/"
    if ($response.Content -ne $name) { throw "Windows listener crossed node boundaries for $name" }
}
& "$PSScriptRoot/service-locality.ps1"
New-PortPod conflict winkube-local
Invoke-Kube wait pod/conflict '--for=jsonpath={.status.phase}=Failed' --timeout=30s
$failed = Invoke-Kube get pod conflict -o json | ConvertFrom-Json
if ($failed.status.reason -ne 'OutOfhostPort') { throw 'Direct binding ignored the port reservation' }
Invoke-Kube delete pod conflict port-a port-b --timeout=60s
New-PortPod reused winkube-local
Invoke-Kube wait pod/reused --for=condition=Ready --timeout=90s
Wait-Check client ($queries + "`nassert get('$($addresses['winkube-local'])',$port)=='reused'")
Invoke-Kube delete pod reused --timeout=60s
Write-Host 'Per-node TCP and UDP host ports, conflicts and port reuse passed'

$hostPod = @{apiVersion='v1';kind='Pod';metadata=@{name='node-client';labels=@{access='node-client'}}
    spec=@{hostNetwork=$true;nodeName='winkube-local';dnsPolicy='ClusterFirstWithHostNet'
        terminationGracePeriodSeconds=1;automountServiceAccountToken=$false
        containers=@(@{name='client';image=$container.image;command=@('sleep','600')})}}
Submit-Object $hostPod
Invoke-Kube wait pod/node-client --for=condition=Ready --timeout=90s
$hostStatus = (Invoke-Kube get pod node-client -o json | ConvertFrom-Json).status
if ($hostStatus.podIP -ne $addresses['winkube-local'] -or $hostStatus.hostIP -ne $hostStatus.podIP) {
    throw 'Incorrect node namespace address'
}
$id = $hostStatus.containerStatuses[0].containerID -replace '^docker://',''
$hostConfig = (docker inspect $id | ConvertFrom-Json)[0].HostConfig
if ($hostConfig.Privileged -or $hostConfig.PidMode -eq 'host' -or $hostConfig.IpcMode -eq 'host' -or
    $hostConfig.NetworkMode -notmatch '^container:([a-f0-9]{64})$') { throw 'Unexpected host access' }
$holder = (docker inspect --type container $Matches[1] | ConvertFrom-Json)[0]
if ($holder.Config.Labels.'io.winkube.cluster' -ne $owners.red -or
    $holder.Config.Labels.'io.winkube.network-node' -ne 'winkube-local' -or
    $holder.HostConfig.NetworkMode -ne "winkube-$($owners.red)") { throw 'Wrong node namespace owner' }
Wait-Check node-client ($queries + "`nassert ips('web')=={'$vip'} and get('$ip1',8000)=='$a'")
Submit-Object @{apiVersion='networking.k8s.io/v1';kind='NetworkPolicy';metadata=@{name='node-selection'}
    spec=@{podSelector=@{matchLabels=@{access='node-client'}};policyTypes=@('Ingress')}}
Invoke-Kube wait pod/node-client '--for=jsonpath={.status.containerStatuses[0].state.waiting.reason}=UnsupportedSpec' --timeout=90s
Invoke-Kube delete pod node-client --timeout=60s
Invoke-Kube delete networkpolicy node-selection
Write-Host 'Node namespace ownership, cluster DNS and policy rejection passed'
