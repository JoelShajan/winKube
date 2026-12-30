#Requires -Version 7.4
# Check the upstream host-local allocator without installing a CNI network
# on the workstation. Only the temporary Linux containers share a PID view.
param([Parameter(Mandatory)][string]$Archive)
$ErrorActionPreference = 'Stop'

# Kubernetes v1.37.4 cluster/gce/gci/configure.sh pins the Linux amd64
# CNI v1.9.1 archive and its SHA-512 digest.
$expected = '3ea8a76852b7ddc62c087a34cccca2cb29822ca24214928cd172b28bf9d1486000ba3eb71a156445af31ff6a92c1dc3e01e702546c6ee016ef13fae06ccfb8fc'
if ((Get-FileHash -LiteralPath $Archive -Algorithm SHA512).Hash -ne $expected) {
    throw 'Expected the upstream cni-plugins-linux-amd64-v1.9.1.tgz archive.'
}
if ($env:DOCKER_HOST -or (docker context show) -ne 'desktop-linux') {
    throw 'Select the local Docker Desktop Linux engine.'
}
$base = (Resolve-Path "$PSScriptRoot/../target").Path
$dir = Join-Path $base ('cni-test-' + [guid]::NewGuid().ToString('N'))
$image = 'alpine@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f'
$isolated = @('--rm','--network','none','--cap-drop','ALL','--read-only','--security-opt','no-new-privileges','--user','65534:65534')
$sandbox = $null
try {
    New-Item -Path $dir -ItemType Directory | Out-Null
    tar -xzf $Archive -C $dir ./host-local
    if ($LASTEXITCODE) { throw 'Cannot extract the verified CNI allocator.' }

    # CNI CHECK requires a namespace separate from the plugin caller.
    $sandbox = docker run @isolated --detach $image tail -f /dev/null
    if ($LASTEXITCODE -or $sandbox -notmatch '^[a-f0-9]{64}$') { throw 'Cannot start the sandbox.' }
    $check = @'
set -eu
export CNI_PATH=/opt/cni CNI_IFNAME=eth0 CNI_NETNS=/proc/1/ns/net
conf='{"cniVersion":"1.0.0","name":"isolated","ipam":{"type":"host-local","dataDir":"/tmp/ipam","ranges":[[{"subnet":"10.132.208.0/22","rangeStart":"10.132.209.4","rangeEnd":"10.132.209.5"}]]}}'
run() {
    echo "$conf" | CNI_COMMAND="$1" CNI_CONTAINERID="$2" /opt/cni/host-local
}
run ADD a >/tmp/a & apid=$!
run ADD b >/tmp/b & bpid=$!
wait "$apid"
wait "$bpid"
run CHECK a
run CHECK b
grep -Fq '10.132.209.4/22' /tmp/a /tmp/b
grep -Fq '10.132.209.5/22' /tmp/a /tmp/b
if run ADD c >/tmp/full; then exit 1; fi
grep -Fq 'no IP addresses available' /tmp/full
run DEL c
run DEL a
run DEL a
run CHECK b
run ADD c >/tmp/c
cmp /tmp/a /tmp/c
run DEL b
CNI_NETNS='' run DEL c
if run CHECK c >/tmp/missing; then exit 1; fi
echo 'Concurrent CNI allocation, exhaustion, release and reuse passed.'
'@
    $check.Replace("`r","") | docker run @isolated -i --pid "container:$sandbox" --tmpfs /tmp --mount "type=bind,source=$dir,target=/opt/cni,readonly" $image sh -s
    if ($LASTEXITCODE) { throw 'CNI host-local check failed.' }
} finally {
    if ($sandbox -match '^[a-f0-9]{64}$') {
        docker rm -f $sandbox | Out-Null
        if ($LASTEXITCODE) { throw 'Cannot remove the CNI test sandbox.' }
    }
    if ((Test-Path -LiteralPath $dir) -and (Resolve-Path -LiteralPath $dir).Path -eq $dir -and
        (Split-Path -Parent $dir) -eq $base -and (Split-Path -Leaf $dir) -match '^cni-test-[a-f0-9]{32}$' -and
        !((Get-Item -LiteralPath $dir).Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        Remove-Item -LiteralPath $dir -Recurse -Force
    }
}
