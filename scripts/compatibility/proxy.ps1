#Requires -Version 7.4
using namespace System.Net.Http
using namespace System.Security.Cryptography.X509Certificates

# Exercise the actual responses. A successful client process alone cannot
# establish that a proxy returned the expected method, path and body.
param([string]$State,[string]$Endpoint,[string]$Pod)
$ErrorActionPreference='Stop'
$ca=[X509Certificate2]::CreateFromPem((Get-Content "$State/pki/ca.crt" -Raw))
$pem=[X509Certificate2]::CreateFromPemFile("$State/pki/admin.crt","$State/pki/admin.key")
try { $admin=[X509Certificate2]::new($pem.Export([X509ContentType]::Pfx)) }
finally { $pem.Dispose() }
$handler=[SocketsHttpHandler]::new()
$client=[HttpClient]::new($handler)
try {
    $policy=[X509ChainPolicy]::new()
    $policy.TrustMode='CustomRootTrust'
    $policy.RevocationMode='NoCheck'
    $policy.DisableCertificateDownloads=$true
    [void]$policy.CustomTrustStore.Add($ca)
    $handler.SslOptions.CertificateChainPolicy=$policy
    $handler.SslOptions.ClientCertificates=[X509CertificateCollection]::new()
    [void]$handler.SslOptions.ClientCertificates.Add($admin)
    $handler.AllowAutoRedirect=$false
    $handler.UseProxy=$false
    $client.BaseAddress=$Endpoint
    foreach($target in "pods/${Pod}:8000",'services/web:http'){
        foreach($method in 'DELETE','GET','HEAD','OPTIONS','PATCH','POST','PUT'){
            $path='/check/path?q=red'
            $request=[HttpRequestMessage]::new([HttpMethod]::new($method),"/api/v1/namespaces/default/$target/proxy$path")
            $response=$null
            try {
                $payload=''
                if($method -in 'PATCH','POST','PUT'){
                    $payload='fixture'
                    $request.Content=[StringContent]::new($payload)
                }
                $response=$client.SendAsync($request).GetAwaiter().GetResult()
                if([int]$response.StatusCode -ne 200){throw "$method $target returned $([int]$response.StatusCode)"}
                $actual=$response.Content.ReadAsStringAsync().GetAwaiter().GetResult()
                $expected=if($method -eq 'HEAD'){''}else{"$method $path $payload"}
                if($actual -cne $expected -or !$response.Headers.Contains('X-Winkube-Fixture')){throw "$method $target response mismatch"}
            } finally {
                if($response){$response.Dispose()}
                $request.Dispose()
            }
        }
    }
    Write-Host 'Authenticated Pod and Service proxy methods, paths, query strings and bodies passed'
} finally {
    $client.Dispose()
    $admin.Dispose()
    $ca.Dispose()
}
