#Requires -Version 7.4
# Uses the isolated profile and functions in test-hooks.ps1.
if (!(Get-Command New-TestPod -ErrorAction SilentlyContinue) -or
    (Invoke-Kube config view --minify -o 'jsonpath={.clusters[0].cluster.server}') -ne 'https://127.0.0.1:19530') {
    throw 'Run test-hooks.ps1'
}
$health=@{grpc=@{port=5000;service='sample'};periodSeconds=1;timeoutSeconds=3;failureThreshold=1}
New-TestPod grpc @{image='registry.k8s.io/e2e-test-images/agnhost:2.66.1'
    command=@('/agnhost','grpc-health-checking','--service=sample','--port=5000','--http-port=8080')
    readinessProbe=$health;startupProbe=@{grpc=$health.grpc;periodSeconds=1;failureThreshold=15;timeoutSeconds=3}}
Invoke-Kube wait pod/grpc --for=condition=Ready --timeout=70s
Invoke-Kube exec cycle '--' wget -q -T 5 -O - "http://$(Invoke-Kube get pod grpc -o 'jsonpath={.status.podIP}'):8080/make-not-serving"
Invoke-Kube wait pod/grpc --for=condition=Ready=false --timeout=30s
Invoke-Kube exec cycle '--' wget -q -T 5 -O - "http://$(Invoke-Kube get pod grpc -o 'jsonpath={.status.podIP}'):8080/make-serving"
Invoke-Kube wait pod/grpc --for=condition=Ready --timeout=30s
Write-Host 'Named gRPC health transitions passed'

# Create a short-lived, self-signed test endpoint in the private lab.
$key=[Security.Cryptography.RSA]::Create(2048)
try {
    $request=[Security.Cryptography.X509Certificates.CertificateRequest]::new('CN=lab.test',$key,'SHA256',[Security.Cryptography.RSASignaturePadding]::Pkcs1)
    $now=[DateTimeOffset]::UtcNow
    $cert=$request.CreateSelfSigned($now.AddMinutes(-1),$now.AddMinutes(15))
    $cert.ExportCertificatePem() | Set-Content "$state/test.crt" -Encoding ascii
    $key.ExportPkcs8PrivateKeyPem() | Set-Content "$state/test.key" -Encoding ascii
    $cert.Dispose()
} finally { $key.Dispose() }
Invoke-Kube create secret tls tls-test "--cert=$state/test.crt" "--key=$state/test.key"
Submit-Object @{apiVersion='v1';kind='PersistentVolumeClaim';metadata=@{name='result'};spec=@{
    accessModes=@('ReadWriteOnce');storageClassName='winkube-local';resources=@{requests=@{storage='8Mi'}}}}
$python=@'
from http.server import BaseHTTPRequestHandler, HTTPServer
import ssl
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        ok = self.path in ("/ready", "/stop") and self.headers.get("X-Lab") == "hook"
        if ok and self.path == "/stop":
            with open("/out/status", "w") as f:
                f.write("prestop")
        self.send_response(200 if ok else 403)
        self.end_headers()
s = HTTPServer(("", 8443), Handler)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain("/tls/tls.crt", "/tls/tls.key")
s.socket = ctx.wrap_socket(s.socket, server_side=True)
s.serve_forever()
'@
$vol=@{name='output';persistentVolumeClaim=@{claimName='result'}}
$mount=@{name='output';mountPath='/out'}
$action=@{port='health';scheme='HTTPS';httpHeaders=@(@{name='X-Lab';value='hook'})}
New-TestPod https @{image='python:3.11-slim-bookworm';command=@('python','-c',$python)
    ports=@(@{name='health';containerPort=8443})
    volumeMounts=@($mount,@{name='tls';mountPath='/tls';readOnly=$true})
    readinessProbe=@{httpGet=($action+@{path='/ready'});timeoutSeconds=4;periodSeconds=2}
    lifecycle=@{preStop=@{httpGet=($action+@{path='/stop'})}}} @{
    terminationGracePeriodSeconds=12;volumes=@($vol,@{name='tls';secret=@{secretName='tls-test'}})}
Invoke-Kube wait pod/https --for=condition=Ready --timeout=80s
Invoke-Kube delete pod https --timeout=45s
New-TestPod verify @{command=@('sh','-ec','test "$(cat /out/status)" = prestop');volumeMounts=@($mount)} @{volumes=@($vol)}
Wait-Exit verify Succeeded ''
Invoke-Kube delete pod verify --timeout=30s
$pv=Invoke-Kube get pvc result -o 'jsonpath={.spec.volumeName}'
if ($pv -notmatch '^pvc-[a-f0-9-]+$') {throw 'Missing test volume binding'}
Invoke-Kube delete pvc result --timeout=40s
Invoke-Kube wait --for=delete "pv/$pv" --timeout=60s
Write-Host 'Self-signed HTTPS readiness and preStop file verified'
