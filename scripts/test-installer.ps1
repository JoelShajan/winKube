#Requires -Version 7.0
param([string]$PreviousInstaller,[string]$Bin = (Join-Path $PSScriptRoot '../target/native'))
$ErrorActionPreference = 'Stop'
$project = Split-Path -Parent $PSScriptRoot
& "$PSScriptRoot/test-installer-recovery.ps1"
$version = (& "$Bin/winkube.exe" version).Split(' ')[1]
$setup = "$project/target/packages/$version/winKube-$version-windows-x64-setup.exe"
if ($PreviousInstaller) { $PreviousInstaller = (Resolve-Path -LiteralPath $PreviousInstaller).Path }
$profileRoot = Join-Path $project ("target/installer-test-" + [guid]::NewGuid().ToString('N'))
$programs = Join-Path $profileRoot 'test programs'
$exe = "$programs/bin/winkube.exe"
$config = "$profileRoot/.kube/config"
$original = $env:USERPROFILE,$env:LOCALAPPDATA,$env:KUBECONFIG
function Get-UserPathValue {
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment')
    if (!$key) { return '' }
    try { return [string]$key.GetValue('Path','',[Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames) }
    finally { $key.Dispose() }
}
$oldPath = Get-UserPathValue
New-Item -ItemType Directory -Path $profileRoot | Out-Null
function Invoke-SetupTest {
    & $setup --target $programs @args
    if ($LASTEXITCODE) { throw "Setup failed: $args" }
}
# Windows PowerShell can write its module cache relative to the working
# directory when the disposable profile has no registered shell folders.
Push-Location -LiteralPath $profileRoot
try {
    $env:USERPROFILE = $profileRoot
    $env:LOCALAPPDATA = $profileRoot
    Remove-Item Env:KUBECONFIG -ErrorAction SilentlyContinue
    if ($PreviousInstaller) {
        & $PreviousInstaller --target $programs
        if ($LASTEXITCODE) { throw 'Cannot stage previous version' }
    } else {
        # Simulate an earlier installation without depending on another release.
        Invoke-SetupTest
        $marker = [IO.File]::ReadAllText("$programs/bin/.winkube-install")
        $earlier = $marker -replace '^winKube [A-F0-9]{64} ', ('winKube ' + '0' * 64 + ' ')
        if ($earlier -eq $marker) { throw 'Missing content digest' }
        [IO.File]::WriteAllText("$programs/bin/.winkube-install",$earlier)
    }
    $before = Get-Content "$programs/bin/.winkube-install" -Raw
    Invoke-SetupTest
    $expected = (Get-FileHash -LiteralPath $exe).Hash
    $expectedReadme = (Get-FileHash -LiteralPath "$programs/bin/README.md").Hash
    [IO.File]::Delete($exe)
    [IO.File]::WriteAllText("$programs/bin/README.md",'changed')
    Invoke-SetupTest
    if ((Get-FileHash -LiteralPath $exe).Hash -ne $expected -or
        (Get-FileHash -LiteralPath "$programs/bin/README.md").Hash -ne $expectedReadme) {
        throw 'Same-version install did not repair missing and changed files.'
    }
    if ((& $exe version) -ne "winkube $version") { throw 'Wrong version installed' }
    Invoke-SetupTest --rollback
    if ((Get-Content "$programs/bin/.winkube-install" -Raw) -ne $before) { throw 'Rollback failed' }
    Invoke-SetupTest --rollback
    & $exe create installer --api-port 18340
    if ($LASTEXITCODE) { throw 'Cannot create installer test profile' }
    Move-Item -LiteralPath "$profileRoot/winKubeProfiles/lab-installer" -Destination "$profileRoot/winKube"
    & $exe up
    if ($LASTEXITCODE -or !(Test-Path $config)) { throw 'Missing default config' }
    $ok = & "$programs/bin/kubectl.exe" get --raw=/readyz
    if ($LASTEXITCODE -or $ok -ne 'ok') { throw 'Installed kubectl could not connect' }
    Set-Content -LiteralPath $config -Value 'existing user config'
    & $exe up
    if ($LASTEXITCODE -or (Get-Content $config) -ne 'existing user config') { throw 'Overwrote kubeconfig' }
    & $exe down
    if ($LASTEXITCODE) { throw 'Shutdown failed' }
    Invoke-SetupTest --uninstall
    if ((Test-Path $programs) -or !(Test-Path "$profileRoot/winKube/data/member")) { throw 'Unexpected uninstall result' }
    if ($oldPath -cne (Get-UserPathValue)) { throw 'Isolated install changed user PATH' }
    Write-Host 'Installer test passed.'
} finally {
    if (Test-Path $exe) { & $exe down }
    $env:USERPROFILE,$env:LOCALAPPDATA,$env:KUBECONFIG = $original
    Pop-Location
    $resolved = (Resolve-Path -LiteralPath $profileRoot).Path
    if ($resolved -eq $profileRoot -and (Split-Path -Leaf $resolved) -match '^installer-test-[a-f0-9]{32}$') {
        Remove-Item -LiteralPath $resolved -Recurse -Force
    }
}
