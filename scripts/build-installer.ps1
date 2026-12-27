#Requires -Version 7.0
param([Parameter(Mandatory)][string]$Zip,[Parameter(Mandatory)][string]$Output)
$ErrorActionPreference = 'Stop'
$env:WINKUBE_ZIP_SIZE = (Get-Item -LiteralPath $Zip).Length
$env:WINKUBE_ZIP_HASH = (Get-FileHash -LiteralPath $Zip).Hash
try {
    rustc --edition 2024 -D warnings -C opt-level=2 -C strip=symbols "$PSScriptRoot/../packaging/setup.rs" -o $Output
    if ($LASTEXITCODE) { throw 'Installer build failed.' }
    $stream = [IO.File]::Open($Output,'Append','Write','None')
    try {
        $archive = [IO.File]::OpenRead($Zip)
        try { $archive.CopyTo($stream) } finally { $archive.Dispose() }
    } finally { $stream.Dispose() }
} finally {
    Remove-Item Env:WINKUBE_ZIP_SIZE,Env:WINKUBE_ZIP_HASH -ErrorAction SilentlyContinue
}
