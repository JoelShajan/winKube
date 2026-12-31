# Reuse the two pinned clients and TCP/UDP echo application in node-network.ps1.
# The backend shares the first node's network but has no private Pod address.
$serverIP = $addresses['winkube-local']
$backend = @{name='app';image=$container.image;command=$container.command;args=$container.args;ports=$container.ports}
Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name='node-backend';labels=@{app='node-backend'}}
    spec=@{nodeName='winkube-local';hostNetwork=$true;dnsPolicy='ClusterFirstWithHostNet'
        automountServiceAccountToken=$false;terminationGracePeriodSeconds=1;containers=@($backend)}}
Invoke-Kube wait pod/node-backend --for=condition=Ready --timeout=120s
Submit-Object @{apiVersion='v1';kind='Service';metadata=@{name='node-service'}
    spec=@{type='NodePort';selector=@{app='node-backend'};ports=$ports}}
$service = (Invoke-Kube get service node-service -o json | ConvertFrom-Json).spec
$clusterIP = $service.clusterIP
$publicPort = $service.ports[0].nodePort
$probe = $queries + "`n" + @"
def echo():
    with socket.socket(socket.AF_INET,socket.SOCK_DGRAM) as s:
        s.settimeout(2)
        s.sendto(b'hello',('$clusterIP',5353))
        return s.recv(200).decode()
name = get('$serverIP',8000)
assert name
"@
$allow = $probe + "`nassert get('$clusterIP')==name and echo()=='hello:'+name"
Wait-Check port-a $allow
Wait-Check port-b $allow

# Change policy on the same VIP. Only ClusterIP traffic becomes local.
Invoke-Kube patch service node-service --type=merge -p '{"spec":{"internalTrafficPolicy":"Local"}}'
Wait-Check port-b ($probe + "`n" + @"
assert get('$serverIP',$publicPort)==name
for attempt in (lambda: get('$clusterIP'),echo):
    try: attempt()
    except OSError: continue
    raise AssertionError('Cross-node ClusterIP response')
"@)
Wait-Check port-a $allow
Invoke-Kube patch service node-service --type=merge -p '{"spec":{"internalTrafficPolicy":"Cluster"}}'
Wait-Check port-b $allow
Invoke-Kube delete service node-service
Invoke-Kube delete pod node-backend --timeout=60s
Write-Host 'Host-network backend, local TCP and UDP routing, NodePort and policy restoration passed'
