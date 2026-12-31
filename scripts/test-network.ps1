#Requires -Version 7.4
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'),[switch]$Isolation)
$ErrorActionPreference='Stop'
$binPath=(Resolve-Path -LiteralPath $Bin).Path
$w=Join-Path $binPath 'winkube.exe'
$k=Join-Path $binPath 'kubectl.exe'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('network-test-'+[guid]::NewGuid().ToString('N'))
$state=Join-Path $root 'winKubeProfiles/lab-red'
$original=$env:KUBECONFIG,$env:KUBECACHEDIR
$env:KUBECACHEDIR=Join-Path $root 'cache'
$env:KUBECONFIG=Join-Path $state 'pki/admin.conf'
$owners=@{}
function Start-TestCluster($name,$basePort) {
    $local=$env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA=$root
        $options = if ($name -eq 'red') { @('--network','docker') } else { @() }
        & $w create $name --api-port $basePort --nodes 2 @options
    } finally { $env:LOCALAPPDATA=$local }
    if ($LASTEXITCODE) {throw "Profile $name failed"}
    $owners[$name]=(Get-FileHash "$root/winKubeProfiles/lab-$name/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    & $w --state "$root/winKubeProfiles/lab-$name" up --engine docker
    if ($LASTEXITCODE) {throw "Start $name failed"}
}
function Invoke-Kube {
    $result=& $k --request-timeout=90s @args
    if ($LASTEXITCODE) {throw "kubectl $args failed"}
    $result
}
function Submit-Object($object) {
    $object | ConvertTo-Json -Depth 18 | & $k apply -f -
    if ($LASTEXITCODE) {throw 'Apply failed'}
}
function Wait-Check($pod,$code) {
    $deadline=[DateTime]::UtcNow.AddSeconds(50)
    do {
        $result=& $k --request-timeout=12s exec $pod -- python -c $code 2>&1
        if (!$LASTEXITCODE) {$result|Write-Host;return}
        Start-Sleep -Seconds 1
    } while([DateTime]::UtcNow -lt $deadline)
    throw "Network check failed for $pod - $result"
}
function Start-Client {
    Invoke-Kube run client --image=python:3.11-slim-bookworm --restart=Never --command '--' sleep 900
    Invoke-Kube wait pod/client --for=condition=Ready --timeout=120s
}
try {
    Start-TestCluster red 18720
    $caps = & $w --state $state capabilities --engine docker | ConvertFrom-Json
    if ($LASTEXITCODE -or $caps.network -ne 'docker' -or !$caps.features.Services -or !$caps.features.DNS -or !$caps.features.NetworkPolicy -or !$caps.features.TCP -or !$caps.features.ClusterEgress) {throw 'Wrong effective Docker network capabilities'}
    $app=@'
import os, socket, threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
name = socket.gethostname().encode()
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path.startswith('/check/'):
            body = self.rfile.read(int(self.headers.get('Content-Length', '0')))
            result = (self.command+' '+self.path+' ').encode()+body
            self.send_response(200)
            self.send_header("X-Winkube-Fixture","app")
            self.send_header("Content-Length",str(len(result)))
            self.end_headers()
            if self.command != 'HEAD':
                self.wfile.write(result)
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.end_headers()
        self.wfile.write(name)
    do_POST = do_PUT = do_DELETE = do_HEAD = do_PATCH = do_OPTIONS = do_GET
def udp():
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.bind(("", 9999))
    while True:
        msg, addr = sock.recvfrom(4096)
        sock.sendto(msg+b":"+name, addr)
threading.Thread(target=udp, daemon=True).start()
ThreadingHTTPServer(("", 8000), Handler).serve_forever()
'@
    $container=@{name='app';image='python:3.11-slim-bookworm';command=@('python','-u','-c');args=@($app)
        ports=@(@{name='http';containerPort=8000},@{name='echo';containerPort=9999;protocol='UDP'})
        readinessProbe=@{exec=@{command=@('test','!','-f','/tmp/drain')};periodSeconds=1;failureThreshold=1}}
    Submit-Object @{apiVersion='apps/v1';kind='Deployment';metadata=@{name='app'};spec=@{replicas=2;selector=@{matchLabels=@{app='service-test'}};template=@{metadata=@{labels=@{app='service-test'}};spec=@{containers=@($container);terminationGracePeriodSeconds=1}}}}
    $ports=@(@{name='http';port=8081;targetPort='http'},@{name='echo';port=5353;targetPort='echo';protocol='UDP'})
    Submit-Object @{apiVersion='v1';kind='Service';metadata=@{name='web'};spec=@{type='NodePort';selector=@{app='service-test'};ports=$ports}}
    Submit-Object @{apiVersion='v1';kind='Service';metadata=@{name='direct'};spec=@{clusterIP='None';selector=@{app='service-test'};ports=$ports}}
    Submit-Object @{apiVersion='v1';kind='Service';metadata=@{name='alias'};spec=@{type='ExternalName';externalName='web.default.svc.cluster.local'}}
    Start-Client
    Invoke-Kube rollout status deployment/app --timeout=120s
    $svc=Invoke-Kube get service web -o json | ConvertFrom-Json
    $vip=$svc.spec.clusterIP
    $nodePort=$svc.spec.ports[0].nodePort
    $pods=(Invoke-Kube get pods -l app=service-test -o json|ConvertFrom-Json).items
    if ($pods.Count -ne 2 -or !($pods[0].status.podIP) -or $pods[0].status.podIP -eq $pods[1].status.podIP){throw 'Missing or duplicate Pod IP'}
    $a,$b=$pods.metadata.name
    $ip1,$ip2=$pods.status.podIP
    $queries=@"
import socket,urllib.request
def get(addr,port=8081):
    return urllib.request.urlopen('http://%s:%s/'%(addr,port),timeout=2).read().decode()
def ips(host):
    return set(socket.gethostbyname_ex(host)[2])
"@
    Wait-Check client ($queries+"`n"+@"
assert ips('web')==ips('web.default')==ips('web.default.svc.cluster.local.')=={'$vip'}
assert get('alias') in {'$a','$b'}
assert ips('direct')=={'$ip1','$ip2'}, ips('direct')
assert get('$ip1',8000)=='$a' and get('$ip2',8000)=='$b'
assert {get('web'), get('$vip'), get('web.default')}=={'$a','$b'}
s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM)
s.settimeout(2)
s.sendto(b'hello', ('web',5353))
assert s.recv(200) in [b'hello:$a',b'hello:$b']
print('Pod IPs, DNS search, headless Service, ClusterIP, TCP balancing and UDP echo passed')
"@)
    $reply=Invoke-WebRequest -NoProxy -TimeoutSec 5 "http://127.0.0.1:$nodePort/"
    if ($reply.Content -notin @($a,$b)){throw "Unexpected NodePort response: $($reply.Content)"}
    Write-Host 'Loopback NodePort passed'
    & "$PSScriptRoot/node-network.ps1"
    # Manually supplied addresses have no Pod targetRef. Reconcile both
    # ports against the same runtime inventory used for selector-based Services.
    Submit-Object @{apiVersion='v1';kind='Service';metadata=@{name='manual'};spec=@{ports=@(@{name='first';port=8081},@{name='second';port=8000})}}
    foreach($entry in @{first=$ip1;second=$ip2}.GetEnumerator()){
        Submit-Object @{apiVersion='discovery.k8s.io/v1';kind='EndpointSlice';addressType='IPv4'
            metadata=@{name="manual-$($entry.Key)";labels=@{'kubernetes.io/service-name'='manual';'endpointslice.kubernetes.io/managed-by'='test'}}
            ports=@(@{name=$entry.Key;protocol='TCP';port=8000})
            endpoints=@(@{addresses=@($entry.Value)})}
    }
    Wait-Check client ($queries+"`nassert get('manual',8081)=='$a' and get('manual',8000)=='$b'")
    Invoke-Kube delete service manual
    Invoke-Kube delete endpointslice manual-first manual-second
    Write-Host 'Manual EndpointSlice routing passed'
    $ca=[Convert]::ToBase64String([IO.File]::ReadAllBytes("$state/pki/ca.crt"))
    Wait-Check client @"
import ssl,http.client,base64
trust=ssl.create_default_context(cadata=base64.b64decode('$ca').decode())
c=http.client.HTTPSConnection('kubernetes.default.svc',443,timeout=4,context=trust)
c.request('GET','/api/v1/namespaces')
assert c.getresponse().status==401
print('Kubernetes Service TLS identity and authentication passed')
"@
    & "$PSScriptRoot/compatibility/proxy.ps1" -State $state -Endpoint (Invoke-Kube config view --minify -o 'jsonpath={.clusters[0].cluster.server}') -Pod $a
    Invoke-Kube exec $a '--' touch /tmp/drain
    Invoke-Kube wait pod/$a --for=condition=Ready=false --timeout=30s
    Wait-Check client ($queries+"`nassert ips('direct')=={'$ip2'} and all(get('web')=='$b' for _ in range(5))")
    Write-Host 'Unready endpoint removed'
    Invoke-Kube exec $a '--' rm /tmp/drain
    Wait-Check client ($queries+"`nassert ips('direct')=={'$ip1','$ip2'} and {get('web') for _ in range(4)}=={'$a','$b'}")
    Write-Host 'Ready endpoint restored'
    Invoke-Kube create namespace clients
    Invoke-Kube wait -n clients --for=create serviceaccount/default --timeout=60s
    Invoke-Kube -n clients run external-client --image=python:3.11-slim-bookworm --restart=Never --command '--' sleep 500
    Invoke-Kube -n clients wait pod/external-client --for=condition=Ready --timeout=90s
    Invoke-Kube -n clients exec external-client '--' python -c "import socket; assert socket.gethostbyname('web.default')=='$vip'"
    Write-Host 'Namespace-qualified lookup passed'
    $relay=docker ps -q --no-trunc --filter "label=io.winkube.cluster=$($owners.red)" --filter "label=io.winkube.relay=$vip"
    if ($relay -notmatch '^[a-f0-9]{64}$') {throw 'Missing isolated service helper'}
    docker kill $relay
    if ($LASTEXITCODE){throw 'Relay restart test failed'}
    Wait-Check client ($queries+"`nassert get('web') in {'$a','$b'}")
    Write-Host 'Service helper recovery passed'
    if ($Isolation){
        Start-TestCluster blue 18730
        $env:KUBECONFIG="$root/winKubeProfiles/lab-blue/pki/admin.conf"
        Start-Client
        Wait-Check client @"
import socket
try: socket.gethostbyname('web.default.svc.cluster.local.')
except socket.gaierror: pass
else: raise AssertionError('cross-cluster DNS')
try: socket.create_connection(('$ip1',8000),timeout=1)
except OSError: pass
else: raise AssertionError('cross-cluster connection')
try: socket.create_connection(('$vip',8081),timeout=1)
except OSError: pass
else: raise AssertionError('cross-cluster VIP')
"@
        Write-Host 'Lab isolation passed'
        $env:KUBECONFIG=Join-Path $state 'pki/admin.conf'
    }
    Invoke-Kube delete service web
    Wait-Check client @"
import socket
try: socket.gethostbyname('web.default.svc.cluster.local.')
except socket.gaierror: pass
else: raise AssertionError('stale DNS')
try: socket.create_connection(('$vip',8081),timeout=1)
except OSError: pass
else: raise AssertionError('stale route')
"@
    Write-Host 'Service deletion passed'
} catch {
    if(Test-Path "$state/ready"){
        & $k get pods,svc,endpointslices -o wide
        & $k exec client -- cat /etc/resolv.conf
    }
    if(Test-Path "$state/winkube-worker.log"){Get-Content "$state/winkube-worker.log" -Tail 10}
    if($owners.red){docker ps -a --filter "label=io.winkube.cluster=$($owners.red)" --format '{{.Names}} {{.State}}'}
    throw
} finally {
    try{
        foreach ($name in $owners.Keys) {
            & $w --state "$root/winKubeProfiles/lab-$name" down
            if($LASTEXITCODE){throw "Shutdown $name failed"}
            $label="label=io.winkube.cluster=$($owners[$name])"
            if ((docker ps -aq --filter $label) -or (docker network ls -q --filter $label) -or (docker image ls -q --filter $label) -or (docker volume ls -q --filter $label)){throw "Resources left for $name"}
        }
        if ((Test-Path $root) -and (Resolve-Path $root).Path -eq $root -and (Split-Path -Leaf $root) -match '^network-test-[0-9a-f]{32}$'){Remove-Item -LiteralPath $root -Recurse -Force}
    } finally {$env:KUBECONFIG,$env:KUBECACHEDIR=$original}
}
