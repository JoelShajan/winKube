$ErrorActionPreference = 'Stop'
$action = $env:WINKUBE_ACTION
$root = $env:WINKUBE_TARGET
$managedPath = !$root
if ($managedPath) { $root = Join-Path $env:LOCALAPPDATA 'Programs\winKube' }
$bin = Join-Path $root 'bin'
$previous = Join-Path $root 'previous'
$pathOwner = Join-Path $root '.winkube-path'
$marker = '.winkube-install'
$files = @('winkube-netd','winkube-worker.exe','winkube.exe','etcd.exe','kubectl.exe','kube-apiserver.exe','kube-controller-manager.exe','kube-scheduler.exe','LICENSE','README.md','THIRD-PARTY-NOTICES.txt')

function Assert-PlainDirectory($folder) {
    $item = Get-Item -LiteralPath $folder -Force
    if (!$item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw "Expected a regular installation directory in $folder"
    }
}

# Only known, flat payloads can be moved or removed. Partial staging folders
# may have no marker if extraction failed or cleanup was interrupted.
function Assert-Contents($folder) {
    Assert-PlainDirectory $folder
    foreach ($entry in (Get-ChildItem -LiteralPath $folder -Force)) {
        if ($entry.PSIsContainer -or ($entry.Attributes -band [IO.FileAttributes]::ReparsePoint) -or
            ($entry.Name -ne $marker -and $entry.Name -notin $files)) { throw "Unexpected file: $entry" }
    }
}

# Hash the ordered manifest. The ZIP digest alone cannot detect missing or
# changed files in a previous installation.
function Get-ContentDigest($folder) {
    $hashes = [Text.StringBuilder]::new()
    foreach ($name in $files) {
        $file = Join-Path $folder $name
        if (!(Test-Path -LiteralPath $file -PathType Leaf)) { return $null }
        [void]$hashes.Append((Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash)
    }
    $sha = [Security.Cryptography.SHA256]::Create()
    try {
        $bytes = [Text.Encoding]::ASCII.GetBytes($hashes.ToString())
        return [BitConverter]::ToString($sha.ComputeHash($bytes)).Replace('-','')
    } finally { $sha.Dispose() }
}

function Get-Installation($folder) {
    if (!(Test-Path -LiteralPath $folder)) { return $null }
    Assert-Contents $folder
    $id = Join-Path $folder $marker
    if (!(Test-Path -LiteralPath $id -PathType Leaf) -or
        (Get-Content -LiteralPath $id -Raw) -notmatch '^winKube ([A-F0-9]{64})(?: ([A-F0-9]{64}))?$') {
        throw "Unrecognized installation in $folder"
    }
    $zip = $Matches[1]
    $digest = $Matches[2]
    # Published 0.9.3 markers only hold the ZIP hash. Pin its actual file
    # digest until upgrades from 0.9.3 leave the supported upgrade window.
    if ($zip -eq '487845E5A16C749D110DD121FEB0DAE5DCEC101FB322017443299DA8B8F95247') {
        $digest = 'D7C5FC88DC41566DBC1BAA157FD1D758123B04041AC14CB287E55BD9A009BF32'
    }
    $actual = Get-ContentDigest $folder
    return [pscustomobject]@{ Zip=$zip; Digest=$actual; Verified=($digest -and $digest -eq $actual) }
}

function Remove-Payload($folder) {
    if (!(Test-Path -LiteralPath $folder)) { return }
    Assert-Contents $folder
    foreach ($name in ($files + $marker)) { [IO.File]::Delete((Join-Path $folder $name)) }
    [IO.Directory]::Delete($folder)
}

function Get-PathEdit([string]$old,[string]$entry,[bool]$remove,[bool]$owned) {
    $entries = [Collections.Generic.List[string]]::new([string[]]($old -split ';'))
    if (!$remove) {
        if ($entry -in $entries) { return $old }
        if ($old) { return "$entry;$old" }
        return $entry
    }
    if (!$owned) { return $old }
    for ($i = 0; $i -lt $entries.Count; $i++) {
        if ($entries[$i] -eq $entry) { $entries.RemoveAt($i); break }
    }
    return $entries -join ';'
}

# Only remove a PATH entry that this installer created. Earlier releases
# did not record ownership, so leave their existing entries alone.
function Update-UserPath([bool]$remove) {
    if (!$managedPath) { return }
    $owned = Test-Path -LiteralPath $pathOwner
    if ($owned -and (((Get-Item -LiteralPath $pathOwner -Force).Attributes -band [IO.FileAttributes]::ReparsePoint) -or
        [IO.File]::ReadAllText($pathOwner) -ne $bin)) { throw 'Invalid winKube PATH record.' }
    if ($remove -and !$owned) { return }
    $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
    try {
        $old = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        $new = Get-PathEdit $old $bin $remove $owned
        if ($old -cne $new) {
            $kind = if ($old) { $key.GetValueKind('Path') } else { [Microsoft.Win32.RegistryValueKind]::ExpandString }
            $key.SetValue('Path',$new,$kind)
        }
        if ($remove) { [IO.File]::Delete($pathOwner) }
        elseif (!$owned -and $old -cne $new) { [IO.File]::WriteAllText($pathOwner,$bin) }
    } finally { $key.Dispose() }
}

function Expand-Payload($folder) {
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    # Keep the verified file open with read sharing only through extraction.
    $stream = [IO.File]::OpenRead($env:WINKUBE_ZIP)
    try {
        $sha = [Security.Cryptography.SHA256]::Create()
        try { $digest = [BitConverter]::ToString($sha.ComputeHash($stream)).Replace('-','') }
        finally { $sha.Dispose() }
        if ($digest -ne $env:WINKUBE_EXPECTED) { throw 'Invalid payload checksum.' }
        [IO.Compression.ZipFile]::ExtractToDirectory($env:WINKUBE_ZIP,$folder)
    } finally { $stream.Dispose() }
    Assert-Contents $folder
    $content = Get-ContentDigest $folder
    if (!$content) { throw 'Incomplete installer payload.' }
    [IO.File]::WriteAllText((Join-Path $folder $marker),"winKube $digest $content")
    return $content
}

# The transaction directory persists the intent. A rename from new to bin
# commits the exchange. Before that point restore the original directories.
# After that point finish cleanup, leaving a verified rollback copy intact.
function Complete-Exchange($transaction, $mode) {
    Assert-PlainDirectory $transaction
    $old = Join-Path $transaction 'old'
    $new = Join-Path $transaction 'new'
    $retired = Join-Path $transaction 'retired'
    if ((Test-Path -LiteralPath $old) -and !(Test-Path -LiteralPath $bin)) {
        Assert-Contents $old
        [IO.Directory]::Move($old,$bin)
    }
    if (Test-Path -LiteralPath $new) {
        if ($mode -eq 'rollback') {
            Assert-Contents $new
            [IO.Directory]::Move($new,$previous)
        } else { Remove-Payload $new }
    }
    if (Test-Path -LiteralPath $old) {
        if (!(Get-Installation $bin).Verified) { throw 'Active installation failed verification.' }
        if ($mode -eq 'repair') { Remove-Payload $old }
        else {
            if (Test-Path -LiteralPath $previous) {
                $null = Get-Installation $previous
                [IO.Directory]::Move($previous,$retired)
            }
            [IO.Directory]::Move($old,$previous)
        }
    }
    Remove-Payload $retired
    [IO.Directory]::Delete($transaction)
}

function Invoke-Exchange($mode,$current) {
    $transaction = Join-Path $root ('.winkube-' + $mode + '-' + [guid]::NewGuid().ToString('N'))
    [void][IO.Directory]::CreateDirectory($transaction)
    $new = Join-Path $transaction 'new'
    try {
        if ($mode -eq 'rollback') {
            [IO.Directory]::Move($previous,$new)
        } else {
            $digest = Expand-Payload $new
            if ($current.Verified -and $current.Zip -eq $env:WINKUBE_EXPECTED -and $digest -eq $current.Digest) {
                return
            }
        }
        if ($current) { [IO.Directory]::Move($bin,(Join-Path $transaction 'old')) }
        [IO.Directory]::Move($new,$bin)
    } finally { Complete-Exchange $transaction $mode }
}

if ($root.Contains(';')) { throw 'Use a path without semicolons.' }
if ($action -notin 'install','rollback','uninstall') { throw 'Invalid setup action.' }
if ($action -eq 'install') { [void][IO.Directory]::CreateDirectory($root) }
Assert-PlainDirectory $root
$lock = [IO.File]::Open((Join-Path $root '.setup.lock'),'OpenOrCreate','ReadWrite','None')
try {
    foreach ($entry in (Get-ChildItem -LiteralPath $root -Force)) {
        if ($entry.Name -match '^\.winkube-(repair|upgrade|rollback)-[a-f0-9]{32}$') {
            $mode = $Matches[1]
            Complete-Exchange $entry.FullName $mode
            if ($mode -eq 'rollback' -and $action -eq 'rollback') {
                throw 'Recovered an interrupted rollback. Check the active version before retrying.'
            }
        }
    }
    $current = Get-Installation $bin
    $backup = Get-Installation $previous
    if ($action -eq 'uninstall') {
        if (!$current) { throw 'Installation not found.' }
        Remove-Payload $previous
        Remove-Payload $bin
        Update-UserPath $true
        Write-Host 'Removed winKube. Cluster data and credentials remain in your profile.'
    } elseif ($action -eq 'rollback') {
        if (!$current.Verified -or !$backup.Verified) { throw 'Rollback requires two complete, verified installations.' }
        Invoke-Exchange 'rollback' $current
        Write-Host 'Restored the previous version.'
    } else {
        $mode = if ($current.Verified -and $current.Zip -ne $env:WINKUBE_EXPECTED) { 'upgrade' } else { 'repair' }
        Invoke-Exchange $mode $current
        Update-UserPath $false
        Write-Host "Installed winKube in $bin"
    }
} finally {
    $lock.Dispose()
}
if ($action -eq 'uninstall') {
    [IO.File]::Delete((Join-Path $root '.setup.lock'))
    if (!(Get-ChildItem -LiteralPath $root -Force)) { [IO.Directory]::Delete($root) }
}
