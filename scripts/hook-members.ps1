# Run inside the disposable profile from test-hooks.ps1.
$mount = @(@{name='work';mountPath='/work'})
$volume = @(@{name='work';emptyDir=@{}})
# PID 1 must handle TERM so the application leaves time for sidecar hooks.
$waitForStop = 'trap "exit 0" TERM; while test ! -f /tmp/exit; do sleep 1; done'
$first = @{
    name='first';image='alpine:3.22';restartPolicy='Always';volumeMounts=$mount
    command=@('sh','-ec',"touch /work/start; $waitForStop")
    startupProbe=@{exec=@{command=@('test','-f','/work/start')};periodSeconds=1}
    readinessProbe=@{exec=@{command=@('test','-f','/work/ready')};periodSeconds=1}
    lifecycle=@{preStop=@{exec=@{command=@('sh','-ec','cat /work/order >/dev/termination-log')}}}
}
$last = @{
    name='last';image='alpine:3.22';restartPolicy='Always';volumeMounts=$mount
    command=@('sh','-ec',$waitForStop)
    lifecycle=@{preStop=@{exec=@{command=@('sh','-ec','printf last >>/work/order')}}}
}
$step = @{name='step';image='alpine:3.22';volumeMounts=$mount;command=@('sh','-ec','test -f /work/start; touch /work/step')}
New-TestPod companions @{
    command=@('sh','-ec',"test -f /work/step; $waitForStop");volumeMounts=$mount
    lifecycle=@{preStop=@{exec=@{command=@('sh','-ec','printf app >/work/order')}}}
} @{volumes=$volume;initContainers=@($first,$step,$last);terminationGracePeriodSeconds=30}
Invoke-Kube wait pod/companions '--for=jsonpath={.status.phase}=Running' --timeout=65s
$pod=Invoke-Kube get pod companions -o json | ConvertFrom-Json
if (($pod.status.conditions | Where-Object type -eq Ready).status -ne 'False') {throw 'Sidecar readiness ignored'}
$app=$pod.status.containerStatuses[0].containerID
Invoke-Kube exec companions -c app '--' touch /work/ready
Invoke-Kube wait pod/companions --for=condition=Ready --timeout=45s
Invoke-Kube exec companions -c last '--' touch /tmp/exit
Invoke-Kube wait pod/companions '--for=jsonpath={.status.initContainerStatuses[2].restartCount}=1' --timeout=65s
Invoke-Kube wait pod/companions --for=condition=Ready --timeout=45s
$pod=Invoke-Kube get pod companions -o json | ConvertFrom-Json
if ($app -ne $pod.status.containerStatuses[0].containerID) {throw 'Sidecar restart replaced the application'}
Invoke-Kube patch pod companions --type=merge -p '{"spec":{"activeDeadlineSeconds":5}}'
Invoke-Kube wait pod/companions '--for=jsonpath={.status.reason}=DeadlineExceeded' --timeout=65s
$pod=Invoke-Kube get pod companions -o json | ConvertFrom-Json
if ($pod.status.phase -ne 'Failed' -or $pod.status.initContainerStatuses[0].state.terminated.message -cne 'applast') {
    throw 'Deadline or reverse shutdown order failed'
}
Test-HookEvent companions DeadlineExceeded
Write-Host 'Sidecar startup, readiness, restart, deadline and shutdown order passed'

New-TestPod batch @{command=@('true')} @{volumes=$volume;initContainers=@($last)}
Wait-Exit batch Succeeded ''
$batch=Invoke-Kube get pod batch -o json | ConvertFrom-Json
if (!$batch.status.initContainerStatuses[0].state.terminated) {throw 'Sidecar outlived the batch Pod'}

New-TestPod session @{image='busybox:1.37';command=@('sh','-ec','echo shared >/tmp/index.html; exec httpd -f -p 8080 -h /tmp')}
Invoke-Kube wait pod/session --for=condition=Ready --timeout=45s
$before=Invoke-Kube get pod session -o json | ConvertFrom-Json
Invoke-Kube debug session --profile=baseline --image=alpine:3.22 --container=inspect --attach=false '--' wget -qO- http://127.0.0.1:8080/
Invoke-Kube wait pod/session '--for=jsonpath={.status.ephemeralContainerStatuses[?(@.name=="inspect")].state.terminated.exitCode}=0' --timeout=65s
$unsupported=@{name='targeted';image='alpine:3.22';targetContainerName='app'}
$patch=ConvertTo-Json -InputObject @(@{op='add';path='/spec/ephemeralContainers/-';value=$unsupported}) -Depth 24 -Compress
Invoke-Kube patch pod session --subresource=ephemeralcontainers --type=json -p $patch
Invoke-Kube wait pod/session '--for=jsonpath={.status.ephemeralContainerStatuses[?(@.name=="targeted")].state.waiting.reason}=UnsupportedSpec' --timeout=65s
if ((Invoke-Kube logs session -c inspect) -cne 'shared') {throw 'Debugger lost Pod loopback'}
$after=Invoke-Kube get pod session -o json | ConvertFrom-Json
if (($after.status.ephemeralContainerStatuses | Where-Object name -eq targeted).state.waiting.reason -ne 'UnsupportedSpec' -or
    $before.status.containerStatuses[0].containerID -ne $after.status.containerStatuses[0].containerID -or
    $before.status.podIP -ne $after.status.podIP -or ($after.status.conditions | Where-Object type -eq Ready).status -ne 'True') {
    throw 'Debugger changed application identity or readiness'
}
Write-Host 'Batch completion, ephemeral container logs, shared IP and unsupported debugger isolation passed'
