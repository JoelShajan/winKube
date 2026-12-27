$ErrorActionPreference = 'Stop'
$action = $env:WINKUBE_ACTION
$root = $env:WINKUBE_TARGET
$managedPath = !$root
if ($managedPath) { $root = Join-Path $env:LOCALAPPDATA 'Programs\winKube' }
$bin = Join-Path $root 'bin'
$previous = Join-Path $root 'previous'
$marker = '.winkube-install'
$files = @('winkube-netd','winkube-worker.exe','winkube.exe','etcd.exe','kubectl.exe','kube-apiserver.exe','kube-controller-manager.exe','kube-scheduler.exe','LICENSE','README.md','THIRD-PARTY-NOTICES.txt')

function Test-Installation($folder) {
    if (!(Test-Path -LiteralPath $folder)) { return }
    $id = Join-Path $folder $marker
    if (((Get-Item -LiteralPath $folder).Attributes -band [IO.FileAttributes]::ReparsePoint) -or
        !(Test-Path -LiteralPath $id -PathType Leaf) -or
        (Get-Content -LiteralPath $id -Raw) -notmatch '^winKube [A-F0-9]{64}$') {
        throw "Unrecognized installation in $folder"
    }
    foreach ($entry in (Get-ChildItem -LiteralPath $folder -Force)) {
        if ($entry.PSIsContainer -or ($entry.Attributes -band [IO.FileAttributes]::ReparsePoint) -or
            ($entry.Name -ne $marker -and $entry.Name -notin $files)) { throw "Unexpected file: $entry" }
    }
}

function Remove-Installation($folder) {
    if (!(Test-Path -LiteralPath $folder)) { return }
    Test-Installation $folder
    foreach ($name in ($files + $marker)) {
        $file = Join-Path $folder $name
        if (Test-Path -LiteralPath $file) { [IO.File]::Delete($file) }
    }
    [IO.Directory]::Delete($folder)
}

function Update-UserPath([bool]$remove) {
    if (!$managedPath) { return }
    $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
    try {
        $old = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        $entries = @($old -split ';')
        if ($remove) {
            if ($bin -notin $entries) { return }
            $new = ($entries | Where-Object { $_ -ne $bin }) -join ';'
        } else {
            if ($bin -in $entries) { return }
            $new = if ($old) { "$bin;$old" } else { $bin }
        }
        $kind = if ($old) { $key.GetValueKind('Path') } else { [Microsoft.Win32.RegistryValueKind]::ExpandString }
        $key.SetValue('Path',$new,$kind)
    } finally { $key.Dispose() }
}

if ($root.Contains(';')) { throw 'Use a path without semicolons.' }
if ($action -eq 'install') {
    [void][IO.Directory]::CreateDirectory($root)
}
if (!(Test-Path -LiteralPath $root)) { throw 'Installation not found.' }
$lock = [IO.File]::Open((Join-Path $root '.setup.lock'),'OpenOrCreate','ReadWrite','None')
try {
    Test-Installation $bin
    Test-Installation $previous
    $swap = Join-Path $root ([guid]::NewGuid().ToString('N'))
    if ($action -eq 'uninstall') {
        if (!(Test-Path -LiteralPath $bin)) { throw 'Installation not found.' }
        Remove-Installation $previous
        Remove-Installation $bin
        Update-UserPath $true
        Write-Host 'Removed winKube. Cluster data and credentials remain in your profile.'
    } elseif ($action -eq 'rollback') {
        if (!(Test-Path -LiteralPath $previous)) { throw 'No previous installation.' }
        [IO.Directory]::Move($bin,$swap)
        try { [IO.Directory]::Move($previous,$bin) }
        catch { [IO.Directory]::Move($swap,$bin); throw }
        [IO.Directory]::Move($swap,$previous)
        Write-Host 'Restored the previous version.'
    } else {
        Add-Type -AssemblyName System.IO.Compression.FileSystem
        try {
            # Keep the verified file open with read sharing only through extraction.
            $stream = [IO.File]::OpenRead($env:WINKUBE_ZIP)
            try {
                $sha = [Security.Cryptography.SHA256]::Create()
                try { $digest = [BitConverter]::ToString($sha.ComputeHash($stream)).Replace('-','') }
                finally { $sha.Dispose() }
                if ($digest -ne $env:WINKUBE_EXPECTED) { throw 'Invalid payload checksum.' }
                [IO.Compression.ZipFile]::ExtractToDirectory($env:WINKUBE_ZIP,$swap)
            } finally { $stream.Dispose() }
            foreach ($name in $files) {
                if (!(Test-Path -LiteralPath (Join-Path $swap $name) -PathType Leaf)) { throw "Missing $name" }
            }
            [IO.File]::WriteAllText((Join-Path $swap $marker),"winKube $env:WINKUBE_EXPECTED")
            Test-Installation $swap
            if (Test-Path -LiteralPath $bin) {
                $same = (Get-Content -LiteralPath (Join-Path $bin $marker) -Raw) -eq "winKube $env:WINKUBE_EXPECTED"
                if (!$same) {
                    Remove-Installation $previous
                    [IO.Directory]::Move($bin,$previous)
                }
            }
            if (!$same) {
                try { [IO.Directory]::Move($swap,$bin) }
                catch {
                    if (Test-Path -LiteralPath $previous) { [IO.Directory]::Move($previous,$bin) }
                    throw
                }
            }
            Update-UserPath $false
            Write-Host "Installed winKube in $bin"
        } finally {
            if (Test-Path -LiteralPath $swap) {
                foreach ($name in ($files + $marker)) { [IO.File]::Delete((Join-Path $swap $name)) }
                [IO.Directory]::Delete($swap)
            }
        }
    }
} finally {
    $lock.Dispose()
}
if ($action -eq 'uninstall') {
    [IO.File]::Delete((Join-Path $root '.setup.lock'))
    if (!(Get-ChildItem -LiteralPath $root -Force)) { [IO.Directory]::Delete($root) }
}
