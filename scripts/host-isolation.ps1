# Run only inside the disposable two-node profile in test-worker-fields.ps1.
if (!$owner -or (Invoke-Kube config view --minify -o 'jsonpath={.clusters[0].cluster.server}') -ne 'https://127.0.0.1:19510') {
    throw 'Expected the worker fields test profile'
}
$features = (& $w --state $state capabilities --engine docker | ConvertFrom-Json).features
if ($LASTEXITCODE -or $features.Privileged -or $features.SELinux -or $features.SELinuxRelabel -or !$features.HostPath -or 'kernel.shm_rmid_forced' -notin $features.Sysctls) {
    throw 'Unexpected isolation capabilities'
}

# Use an unavailable image even when checking a rejected manifest.
$unavailable = @{name='check';image='example.invalid/unavailable:test';imagePullPolicy='Never'}
$privileged = $unavailable + @{securityContext=@{privileged=$true}}
$job = @{apiVersion='batch/v1';kind='Job';metadata=@{name='privilege-check'};spec=@{
    template=@{spec=@{restartPolicy='Never';containers=@($privileged)}}}}
$rejection = $job | ConvertTo-Json -Depth 20 | & $k --kubeconfig $env:KUBECONFIG create -f - 2>&1
if (!$LASTEXITCODE -or "$rejection" -notmatch 'privileged.*Forbidden' -or
    (Invoke-Kube get job privilege-check --ignore-not-found -o name) -or
    (Invoke-Kube get pods -l job-name=privilege-check -o name)) { throw 'Expected API rejection before Job creation' }

function Test-BlockedPod($Name,$Extra,$Reason) {
    $spec = @{restartPolicy='Never';containers=@($unavailable)} + $Extra
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name=$Name};spec=$spec}
    $field = if ($Reason -eq 'SysctlForbidden') {'.status.reason'} else {'.status.containerStatuses[0].state.waiting.reason'}
    Invoke-Kube wait "pod/$Name" "--for=jsonpath={$field}=$Reason" --timeout=30s
    $uid = Invoke-Kube get pod $Name -o jsonpath='{.metadata.uid}'
    $objects = docker ps -aq --filter "label=io.winkube.cluster=$owner" --filter "label=io.winkube.sandbox=$uid"
    if ($LASTEXITCODE -or $objects) { throw "Created a sandbox for $Name" }
    Invoke-Kube delete pod $Name --timeout=45s
}
Test-BlockedPod selinux-label @{securityContext=@{seLinuxOptions=@{level='s0'}}} UnsupportedSpec
Test-BlockedPod selinux-storage @{
    securityContext=@{seLinuxOptions=@{level='s0:c0,c1'};seLinuxChangePolicy='Recursive'}
    volumes=@(@{name='scratch';emptyDir=@{}})
} UnsupportedSpec
Test-Rejection selinux-member @{seLinuxOptions=@{type='container_t';level='s0'}}
Test-BlockedPod host-pid @{hostPID=$true} UnsupportedSpec
Test-BlockedPod host-ipc @{hostIPC=$true} UnsupportedSpec
Test-BlockedPod block-sysctl @{securityContext=@{sysctls=@(@{name='kernel.msgmax';value='1'})}} SysctlForbidden
# The upstream API rejects network sysctls for a shared network before scheduling.
$shared = @{apiVersion='v1';kind='Pod';metadata=@{name='shared-sysctl'};spec=@{
    hostNetwork=$true;containers=@($unavailable)
    securityContext=@{sysctls=@(@{name='net.ipv4.tcp_syncookies';value='1'})}}}
$rejection = $shared | ConvertTo-Json -Depth 20 | & $k --kubeconfig $env:KUBECONFIG create -f - 2>&1
if (!$LASTEXITCODE -or "$rejection" -notmatch 'sysctls.*hostNetwork' -or
    (Invoke-Kube get pod shared-sysctl --ignore-not-found -o name)) { throw 'Shared network sysctl passed API validation' }
Write-Host 'Privilege, host namespace and sysctl restrictions passed'

$primary = 'winkube-local'
$secondary = 'winkube-local-2'
$private = @{runAsUser=0;allowPrivilegeEscalation=$false;capabilities=@{drop=@('ALL')}}
function New-StoragePod($Name,$Node,$Value,[bool]$ReadOnly) {
    $pod = @{nodeName=$Node;automountServiceAccountToken=$false;terminationGracePeriodSeconds=1
        securityContext=@{sysctls=@(@{name='kernel.shm_rmid_forced';value=$Value})}
        volumes=@(@{name='data';hostPath=@{path='/var/lib/volume-check';type='DirectoryOrCreate'}})
        containers=@(@{name='main';image=$image;command=@('sleep','600');securityContext=$private
            volumeMounts=@(@{name='data';mountPath='/work';readOnly=$ReadOnly})})}
    Submit-Object @{apiVersion='v1';kind='Pod';metadata=@{name=$Name};spec=$pod}
    Invoke-Kube wait "pod/$Name" --for=condition=Ready --timeout=90s
    $status = (Invoke-Kube get pod $Name -o json | ConvertFrom-Json).status
    $id = $status.containerStatuses[0].containerID -replace '^docker://',''
    $inspection = (docker inspect --type container $id | ConvertFrom-Json)[0]
    $mount = @($inspection.Mounts | Where-Object Destination -eq /work)
    if ($inspection.Config.Labels.'io.winkube.cluster' -ne $owner -or $inspection.HostConfig.Privileged -or
        $inspection.HostConfig.PidMode -eq 'host' -or $inspection.HostConfig.IpcMode -eq 'host' -or
        $inspection.HostConfig.NetworkMode -eq 'host' -or $mount.Count -ne 1 -or $mount[0].Type -ne 'volume' -or
        $mount[0].RW -eq $ReadOnly -or $mount[0].Name -ne "winkube-node-$owner-$Node") {
        throw "Unexpected node storage or privileges for $Name"
    }
    if ((Invoke-Kube exec $Name '--' id -u) -ne '0') { throw 'Unexpected process UID' }
    if ((Invoke-Kube exec $Name '--' cat /proc/sys/kernel/shm_rmid_forced) -ne $Value) { throw 'Wrong IPC setting' }
}
New-StoragePod writer $primary '1' $false
Invoke-Kube exec writer '--' sh -ec 'echo shared >/work/marker'
New-StoragePod reader $primary '0' $true
New-StoragePod other $secondary '0' $true
Invoke-Kube exec other '--' test '!' -e /work/marker
if ((Invoke-Kube exec writer '--' cat /proc/sys/kernel/shm_rmid_forced) -ne '1') { throw 'IPC settings crossed Pod boundaries' }
Invoke-Kube delete pod writer --timeout=45s
if ((Invoke-Kube exec reader '--' cat /work/marker) -ne 'shared') { throw 'Node data lost after Pod deletion' }
Invoke-Kube exec reader '--' sh -ec 'if touch /work/new 2>/dev/null; then exit 1; fi'
Invoke-Kube delete pod reader other --timeout=45s
Write-Host 'UID 0 without privilege, node storage, read-only mounts and IPC isolation passed'

& "$PSScriptRoot/node-jobs.ps1"
