#Requires -Version 7.0
param([string]$Bin=(Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference='Stop'
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('policy-test-'+[guid]::NewGuid().ToString('N'))
$binPath=(Resolve-Path $Bin).Path
$w=Join-Path $binPath winkube.exe
$k=Join-Path $binPath kubectl.exe
$state="$root/winKubeProfiles/lab-policy"
$owner=$null
function Invoke-Kube {
    $out=& $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" @args
    if($LASTEXITCODE){throw "kubectl $($args[0]) failed"}
    $out
}
function Invoke-Lab {
    & $w --state $state @args
    if($LASTEXITCODE){throw "Lab command failed: $args"}
}


function Submit-Object($Object){
    $Object | ConvertTo-Json -Depth 30 | & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" apply -f -
    if($LASTEXITCODE){throw 'Could not submit test object'}
}
function Set-Policy($Name,$Selector,$Rules){
    Submit-Object @{apiVersion='networking.k8s.io/v1';kind='NetworkPolicy';metadata=@{name=$Name};spec=@{podSelector=@{matchLabels=$Selector}}+$Rules}
}
function Start-Client($Name,$Namespace='default') {
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name=$Name;namespace=$Namespace;labels=@{access='approved';client=$Name}}
        spec=@{terminationGracePeriodSeconds=1;nodeSelector=@{'kubernetes.io/hostname'='winkube-local-2'};containers=@(@{name='test';image='python:3.11-slim-bookworm';command=@('sleep','900')})}}
    Invoke-Kube wait -n $Namespace "pod/$Name" --for=condition=Ready --timeout=70s
}
function Test-Flow([string]$Source,[string]$Destination,[int]$Port,[bool]$Allowed,[string]$Protocol='tcp',[string]$Namespace='default'){
    $code=@'
import socket,sys
ip,port,proto=sys.argv[1],int(sys.argv[2]),sys.argv[3]
try:
    if proto=="udp":
        with socket.socket(socket.AF_INET,socket.SOCK_DGRAM) as s:
            s.settimeout(1)
            s.sendto(b'check',(ip,port))
            assert s.recv(100)==b'ok'
    else:
        with socket.create_connection((ip,port),timeout=1) as s:
            s.settimeout(1)
            s.sendall(b'GET / HTTP/1.0\r\n\r\n')
            assert b'200' in s.recv(1024)
    print("open")
except (OSError,AssertionError):
    print("blocked")
'@
    $want=if($Allowed){'open'}else{'blocked'}
    $until=[DateTime]::UtcNow.AddSeconds(25)
    do {
        $answer=Invoke-Kube exec -n $Namespace $Source '--' python -c $code $Destination $Port $Protocol
        if($answer -eq $want){Write-Host "$Source -> $Destination $Port/$Protocol $answer";return}
        Start-Sleep -Milliseconds 500
    }while([DateTime]::UtcNow -lt $until)
    throw "Expected $want from $Source to $Destination on $Port/$Protocol"
}
try{
    $local=$env:LOCALAPPDATA
    try {
        $env:LOCALAPPDATA=$root
        & $w create policy --api-port 19020 --nodes 2
    } finally { $env:LOCALAPPDATA=$local }
    if($LASTEXITCODE){throw 'Profile creation failed'}
    $owner=(Get-FileHash "$state/pki/ca.crt").Hash.Substring(0,24).ToLowerInvariant()
    $label="label=io.winkube.cluster=$owner"
    Invoke-Lab up --engine docker



    $example=Join-Path $PSScriptRoot '../docs/examples/network-policy.yaml'
    $server=@'
from http.server import HTTPServer,BaseHTTPRequestHandler
import socket,threading
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'ok')
def udp():
    s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM)
    s.bind(('',9001))
    while True:
        data,addr=s.recvfrom(64)
        s.sendto(b'ok',addr)
threading.Thread(target=udp,daemon=True).start()
HTTPServer(('',8080),Handler).serve_forever()
'@
    $app=@{name='web';image='python:3.11-slim-bookworm';command=@('python','-u','-c');args=@($server)
        ports=@(@{name='http';containerPort=8080},@{name='echo';containerPort=9001;protocol='UDP'})
        readinessProbe=@{httpGet=@{path='/';port='http'};periodSeconds=2}}
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name='web';labels=@{app='wk-private'}}
        spec=@{terminationGracePeriodSeconds=1;nodeSelector=@{'kubernetes.io/hostname'='winkube-local'};containers=@($app)}}
    Submit-Object @{apiVersion='v1';kind='Service';metadata=@{name='web'};spec=@{type='NodePort';selector=@{app='wk-private'}
        ports=@(@{name='http';port=80;targetPort='http'},@{name='echo';port=9002;targetPort='echo';protocol='UDP'})}}
    Invoke-Kube wait pod/web --for=condition=Ready --timeout=75s
    Start-Client client
    $ip=Invoke-Kube get pod web -o 'jsonpath={.status.podIP}'
    $vip=Invoke-Kube get service web -o 'jsonpath={.spec.clusterIP}'
    $original=Invoke-Kube get pod web -o 'jsonpath={.status.containerStatuses[0].containerID}'
    $nodePort=Invoke-Kube get service web -o 'jsonpath={.spec.ports[0].nodePort}'
    Test-Flow client $ip 8080 $true
    Test-Flow client $vip 80 $true
    Test-Flow client $ip 9001 $true udp
    $url="http://127.0.0.1:$nodePort/"
    if((Invoke-WebRequest -NoProxy $url -TimeoutSec 5).StatusCode -ne 200){throw 'NodePort unavailable'}
    $web=@{app='wk-private'}
    Set-Policy deny-web $web @{policyTypes=@('Ingress')}
    Test-Flow client $ip 8080 $false
    Test-Flow client $vip 80 $false
    Test-Flow client $ip 9001 $false udp
    Test-Flow client $vip 9002 $false udp
    $responded=$false
    try{$responded=(Invoke-WebRequest -NoProxy $url -TimeoutSec 3).StatusCode -eq 200}catch [System.Net.Http.HttpRequestException]{}catch [System.Threading.Tasks.TaskCanceledException]{}
    if($responded){throw 'NodePort bypassed ingress isolation'}
    Invoke-Kube apply -f $example
    Test-Flow client $ip 8080 $true
    Test-Flow client web 80 $true
    Test-Flow client $ip 9001 $false udp
    Invoke-Kube label pod client access=revoked --overwrite
    Test-Flow client $ip 8080 $false
    Test-Flow client $vip 80 $false
    Invoke-Kube label pod client access=approved --overwrite
    Test-Flow client $vip 80 $true
    Set-Policy allow-udp $web @{policyTypes=@('Ingress');ingress=@(@{ports=@(@{protocol='UDP';port=9000;endPort=9001})})}
    Test-Flow client $ip 9001 $true udp
    Test-Flow client $vip 9002 $true udp
    Invoke-Kube create namespace test-client
    Invoke-Kube wait -n test-client serviceaccount/default --for=create --timeout=30s
    Start-Client remote test-client
    Test-Flow remote $ip 8080 $false tcp test-client
    $peer=@{namespaceSelector=@{matchLabels=@{team='blue'}};podSelector=@{matchLabels=@{access='approved'}}}
    Set-Policy allow-ns $web @{policyTypes=@('Ingress');ingress=@(@{from=@($peer);ports=@(@{port=8080})})}
    Invoke-Kube label namespace test-client team=blue
    Test-Flow remote $ip 8080 $true tcp test-client
    Test-Flow remote $vip 80 $true tcp test-client
    Invoke-Kube label namespace test-client team=red --overwrite
    Test-Flow remote $ip 8080 $false tcp test-client
    $selector=@{client='isolated'}
    Set-Policy outbound $selector @{policyTypes=@('Egress')}
    Start-Client isolated
    Test-Flow isolated $ip 8080 $false
    Test-Flow isolated $vip 80 $false
    Test-Flow isolated $ip 9001 $false udp
    $lookup=@'
import socket
try: socket.gethostbyname('web.default.svc.cluster.local.')
except socket.gaierror: print("blocked")
else: print("resolved")
'@
    if((Invoke-Kube exec isolated '--' env 'RES_OPTIONS=attempts:1 timeout:1' python -c $lookup) -ne 'blocked'){throw 'Default deny allowed DNS'}
    $toWeb=@{to=@(@{podSelector=@{matchLabels=$web}});ports=@(@{protocol='TCP';port='http'})}
    $dns=@{ports=@(@{protocol='UDP';port=53},@{protocol='TCP';port=53})}
    Set-Policy outbound $selector @{policyTypes=@('Egress');egress=@($toWeb,$dns)}
    Test-Flow isolated $ip 8080 $true
    Test-Flow isolated $vip 80 $true
    Test-Flow isolated web 80 $true
    Test-Flow isolated $ip 9001 $false udp
    $exclude=@{to=@(@{ipBlock=@{cidr='0.0.0.0/0';except=@("$ip/32")}})}
    Set-Policy outbound $selector @{policyTypes=@('Egress');egress=@($exclude)}
    Test-Flow isolated $ip 8080 $false
    Test-Flow isolated $vip 80 $false
    Invoke-Kube delete networkpolicy outbound restrict-web deny-web allow-ns allow-udp
    Test-Flow isolated $ip 8080 $true
    Test-Flow isolated $vip 80 $true
    Test-Flow isolated $ip 9001 $true udp
    if((Invoke-Kube get pod web -o 'jsonpath={.status.containerStatuses[0].containerID}') -ne $original){throw 'Policy update restarted the application'}
    Invoke-Kube wait pod/web --for=condition=Ready --timeout=20s
    $id=(Invoke-Kube get pod isolated -o 'jsonpath={.status.containerStatuses[0].containerID}') -replace '^docker://',''
    $cfg=(docker inspect $id|ConvertFrom-Json)[0].HostConfig
    if($cfg.Privileged -or $cfg.CapAdd -match 'NET_ADMIN' -or !($cfg.CapDrop -match 'NET_RAW') -or $cfg.NetworkMode -notlike 'container:*'){throw 'Policy changed application privileges'}
    if((Invoke-WebRequest -NoProxy $url -TimeoutSec 5).StatusCode -ne 200){throw 'NodePort did not recover'}
    if(docker ps -aq --filter $label --filter 'label=io.winkube.policy'){throw 'Unexpected policy helper after configuration'}
    Invoke-Kube apply -f $example
    Invoke-Kube label pod client access=revoked --overwrite
    Invoke-Lab restart
    Invoke-Kube wait pod/web pod/client --for=condition=Ready --timeout=60s
    $ip=Invoke-Kube get pod web -o 'jsonpath={.status.podIP}'
    Test-Flow client $ip 8080 $false
    Test-Flow client $vip 80 $false
    Invoke-Kube label pod client access=approved --overwrite
    Test-Flow client $vip 80 $true
    Write-Host 'Live policy add, label changes, ports, peer selection, isolation and removal passed'
 } catch {
    if(Test-Path "$state/ready"){
        & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" get networkpolicy -A
        & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" get pods -A -o wide
        & $k --kubeconfig "$state/pki/admin.conf" --cache-dir "$root/cache" get events --sort-by=.metadata.creationTimestamp | Select-Object -Last 8
    }
    foreach($name in 'winkube-worker','kube-apiserver','kube-controller-manager','supervisor'){
        if(Test-Path "$state/$name.log"){Get-Content "$state/$name.log" -Tail 6|ForEach-Object {$_.Substring(0,[math]::Min($_.Length,400))}}
    }
    throw
} finally {
        if(Test-Path "$state/cluster.toml"){Invoke-Lab down}
        if($owner -and ((docker ps -aq --filter $label) -or (docker volume ls -q --filter $label) -or (docker network ls -q --filter $label) -or (docker image ls -q --filter $label))){throw "Resources left for $owner"}
        if((Test-Path -LiteralPath $root) -and (Resolve-Path -LiteralPath $root).Path -eq $root -and (Split-Path -Parent $root) -eq $base -and !((Get-Item -LiteralPath $root).Attributes -band [IO.FileAttributes]::ReparsePoint) -and (Split-Path -Leaf $root) -match '^policy-test-[0-9a-f]{32}$'){Remove-Item -LiteralPath $root -Recurse -Force}
}
