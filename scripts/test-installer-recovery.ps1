#Requires -Version 7.0
# Use tiny inert ZIPs to test setup recovery without starting binaries or
# editing the registry. Each interruption leaves the on-disk rename state.
$ErrorActionPreference = 'Stop'
$base = (Resolve-Path -LiteralPath "$PSScriptRoot/../target").Path
$lab = Join-Path $base ("setup-recovery-" + [guid]::NewGuid().ToString('N'))
$setup = (Resolve-Path -LiteralPath "$PSScriptRoot/../packaging/install.ps1").Path
$destination = Join-Path $lab 'test [install]'
$active = Join-Path $destination 'bin'
$backup = Join-Path $destination 'previous'
$artifacts = @('winkube-netd','winkube-worker.exe','winkube.exe','etcd.exe','kubectl.exe',
    'kube-apiserver.exe','kube-controller-manager.exe','kube-scheduler.exe',
    'LICENSE','README.md','THIRD-PARTY-NOTICES.txt')
$original = $env:WINKUBE_ACTION,$env:WINKUBE_TARGET,$env:WINKUBE_ZIP,$env:WINKUBE_EXPECTED

function New-Fixture($release) {
    $source = [IO.Directory]::CreateDirectory((Join-Path $lab $release)).FullName
    foreach ($name in $artifacts) {
        if ($release -eq 'incomplete' -and $name -eq 'winkube.exe') { continue }
        [IO.File]::WriteAllText("$source/$name",$release)
    }
    [IO.Compression.ZipFile]::CreateFromDirectory($source,"$lab/$release.zip")
}

function Invoke-Fixture($release, $mode = 'install', $reject = '') {
    $env:WINKUBE_ACTION = $mode
    $env:WINKUBE_ZIP = "$lab/$release.zip"
    $env:WINKUBE_EXPECTED = (Get-FileHash -LiteralPath $env:WINKUBE_ZIP).Hash
    if ($release -eq 'invalid') { $env:WINKUBE_EXPECTED = '0' * 64 }
    try {
        . $setup 6>$null
        if ($env:WINKUBE_ACTION -eq 'install') {
            # Exercise the pure PATH function without opening a registry key.
            $old = "C:\one;$active;%TEMP%;"
            if ((Get-PathEdit $old $active $false $false) -cne $old -or
                (Get-PathEdit $old $active $true $false) -cne $old -or
                (Get-PathEdit "$active;$old" $active $true $true) -cne $old -or
                (Get-PathEdit 'C:\one' $active $false $false) -cne "$active;C:\one") {
                throw 'PATH ownership mismatch'
            }
        }
    } catch {
        if ($reject -and $_.Exception.Message -match $reject) { return }
        throw
    }
    if ($reject) { throw "Expected setup to refuse $release $mode" }
}

function Assert-Pair($first, $second) {
    if ([IO.File]::ReadAllText("$active/winkube.exe") -ne $first -or
        [IO.File]::ReadAllText("$backup/winkube.exe") -ne $second -or
        (Get-ChildItem -LiteralPath $destination -Force | Where-Object Name -like '.winkube-*')) {
        throw "Unexpected installation state. Expected $first and $second."
    }
}

function Test-InterruptedSwap($mode, $step) {
    Invoke-Fixture a
    Invoke-Fixture b
    Assert-Pair b a
    $tx = [IO.Directory]::CreateDirectory((Join-Path $destination (".winkube-$mode-" + [guid]::NewGuid().ToString('N')))).FullName
    if ($mode -eq 'rollback') {
        [IO.Directory]::Move($backup,"$tx/new")
    } else {
        [IO.Directory]::CreateDirectory("$tx/new") | Out-Null
        $source = if ($mode -eq 'upgrade') { "$lab/new-version" } else { $active }
        foreach ($entry in Get-ChildItem -LiteralPath $source -Force) {
            [IO.File]::Copy($entry.FullName,"$tx/new/$($entry.Name)")
        }
    }
    if ($step -ge 1) { [IO.Directory]::Move($active,"$tx/old") }
    if ($step -ge 2) { [IO.Directory]::Move("$tx/new",$active) }
    if ($step -ge 3 -and $mode -eq 'upgrade') { [IO.Directory]::Move($backup,"$tx/retired") }
    if ($step -ge 4) { [IO.Directory]::Move("$tx/old",$backup) }
    # Stop after recovery, before another setup can repair an incorrect swap.
    Invoke-Fixture invalid -reject 'Invalid payload checksum'
    if ($step -lt 2 -or $mode -eq 'repair') { Assert-Pair b a }
    elseif ($mode -eq 'rollback') { Assert-Pair a b }
    else { Assert-Pair c b }
}

try {
    [void][IO.Directory]::CreateDirectory($lab)
    $env:WINKUBE_TARGET = $destination
    foreach ($release in 'a','b','c','invalid','incomplete') { New-Fixture $release }
    Invoke-Fixture c
    [IO.Directory]::Move($active,"$lab/new-version")
    Invoke-Fixture a
    Invoke-Fixture b
    Invoke-Fixture incomplete -reject 'Incomplete installer payload'
    Assert-Pair b a
    [IO.File]::Delete("$active/winkube.exe")
    [IO.File]::WriteAllText("$active/README.md",'damaged')
    Invoke-Fixture b
    Assert-Pair b a
    if ([IO.File]::ReadAllText("$active/README.md") -ne 'b') { throw 'Changed file was not repaired' }
    [IO.File]::WriteAllText("$backup/README.md",'damaged')
    Invoke-Fixture b rollback -reject 'Rollback requires'
    [IO.File]::Delete("$backup/README.md")
    Invoke-Fixture b rollback -reject 'Rollback requires'
    [IO.File]::WriteAllText("$backup/README.md",'a')
    Invoke-Fixture b rollback
    Assert-Pair a b
    foreach ($step in 0,1,2) {
        Test-InterruptedSwap rollback $step
        Test-InterruptedSwap repair $step
    }
    foreach ($step in 0,1,2,3,4) { Test-InterruptedSwap upgrade $step }
    [IO.File]::WriteAllText("$active/unrelated.txt",'keep')
    Invoke-Fixture b uninstall -reject 'Unexpected file'
    if ([IO.File]::ReadAllText("$active/unrelated.txt") -ne 'keep') { throw 'Unrelated file changed' }
    Write-Host 'Setup repair, rollback integrity, interruption recovery and PATH ownership passed.'
} finally {
    $env:WINKUBE_ACTION,$env:WINKUBE_TARGET,$env:WINKUBE_ZIP,$env:WINKUBE_EXPECTED = $original
    $item = Get-Item -LiteralPath $lab -Force
    if ($item.FullName -ne $lab -or $item.Parent.FullName -ne $base -or
        $item.Name -notmatch '^setup-recovery-[a-f0-9]{32}$' -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw 'Unexpected fixture directory.'
    }
    Remove-Item -LiteralPath $lab -Recurse -Force
}
