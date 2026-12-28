using namespace System.Security.Cryptography
using namespace System.Security.Cryptography.X509Certificates

# This CA only authenticates the test relay and DNS listener. Keep its key in memory.
function New-DnsIdentity([string]$Directory) {
    $start = [DateTimeOffset]::UtcNow.AddMinutes(-1)
    $root = $null
    $key = [RSA]::Create(2048)
    try {
        $request = [CertificateRequest]::new('CN=Test DNS CA', $key, 'SHA256', [RSASignaturePadding]::Pkcs1)
        $request.CertificateExtensions.Add([X509BasicConstraintsExtension]::new($true,$false,0,$true))
        $root = $request.CreateSelfSigned($start, $start.AddHours(1))
        $root.ExportCertificatePem() | Set-Content "$Directory/root.crt" -Encoding ascii
        foreach ($name in 'server','client') {
            $leaf = [RSA]::Create(2048)
            try {
                $request = [CertificateRequest]::new("CN=$name", $leaf, 'SHA256', [RSASignaturePadding]::Pkcs1)
                $usage = [OidCollection]::new()
                if ($name -eq 'server') {
                    $san = [SubjectAlternativeNameBuilder]::new()
                    $san.AddDnsName('dns.test')
                    $request.CertificateExtensions.Add($san.Build())
                    [void]$usage.Add([Oid]::new('1.3.6.1.5.5.7.3.1'))
                } else {
                    [void]$usage.Add([Oid]::new('1.3.6.1.5.5.7.3.2'))
                }
                $request.CertificateExtensions.Add([X509EnhancedKeyUsageExtension]::new($usage,$true))
                $cert = $request.Create($root, $start, $start.AddMinutes(30), [RandomNumberGenerator]::GetBytes(16))
                $cert.ExportCertificatePem() | Set-Content "$Directory/$name.crt" -Encoding ascii
                $leaf.ExportPkcs8PrivateKeyPem() | Set-Content "$Directory/$name.key" -Encoding ascii
                $cert.Dispose()
            } finally { $leaf.Dispose() }
        }
    } finally {
        if ($root -is [X509Certificate2]) { $root.Dispose() }
        $key.Dispose()
    }
}

# CoreDNS needs cluster discovery only. Keep the short-lived token in private lab state.
function New-DnsConfig([string]$Directory, [int]$Port, [int]$ApiPort, [bool]$CacheEnabled) {
    Invoke-Kube create serviceaccount resolver
    Invoke-Kube create clusterrole resolver '--verb=list,watch' '--resource=services,pods,namespaces,endpointslices.discovery.k8s.io'
    Invoke-Kube create clusterrolebinding resolver --clusterrole=resolver --serviceaccount=default:resolver
    $token = Invoke-Kube create token resolver --duration=15m
    $config = @{
        apiVersion='v1';kind='Config';'current-context'='lab'
        clusters=@(@{name='lab';cluster=@{server="https://127.0.0.1:$ApiPort";'certificate-authority'='ca.crt'}})
        users=@(@{name='resolver';user=@{token=$token}})
        contexts=@(@{name='lab';context=@{cluster='lab';user='resolver'}})
    }
    $config | ConvertTo-Json -Depth 8 | Set-Content "$Directory/resolver.conf" -Encoding utf8NoBOM
    & $k --kubeconfig "$Directory/resolver.conf" auth can-i get secrets --quiet
    if ($LASTEXITCODE -ne 1) { throw 'Unexpected DNS Secret access' }
    & $k --kubeconfig "$Directory/resolver.conf" auth can-i watch endpointslices.discovery.k8s.io --all-namespaces --quiet
    if ($LASTEXITCODE) { throw 'Missing DNS discovery permission' }
    $cache = if ($CacheEnabled) { 'cache 5' } else { '' }
    @"
tls://cluster.local:$Port {
    bind 127.0.0.1
    tls server.crt server.key root.crt {
        client_auth require_and_verify
    }
    kubernetes cluster.local {
        kubeconfig resolver.conf
        pods verified
    }
    $cache
    errors
}
"@ | Set-Content "$Directory/Corefile" -Encoding ascii
}
