#Requires -Version 7.0
param([Parameter(Mandatory)][string]$Zip,[Parameter(Mandatory)][string]$Output)
$ErrorActionPreference = 'Stop'
# Keep the verified payload open until the installer contains the same bytes.
$payload = [IO.File]::OpenRead($Zip)
$oldSize, $oldHash = $env:WINKUBE_ZIP_SIZE, $env:WINKUBE_ZIP_HASH
try {
    $compiler = rustc --version --verbose
    if ($LASTEXITCODE) { throw 'Cannot identify the installer compiler.' }
    $archive = [IO.Compression.ZipArchive]::new($payload,'Read',$true)
    try {
        $reader = [IO.StreamReader]::new($archive.GetEntry('THIRD-PARTY-NOTICES.txt').Open())
        try {
            if ($reader.ReadLine() -cne 'Build tools and dependency notices') { throw 'Missing build provenance.' }
            foreach ($line in $compiler) {
                if ($line -cne $reader.ReadLine()) { throw 'Use the same Rust compiler for the CLI and installer.' }
            }
        } finally { $reader.Dispose() }
    } finally { $archive.Dispose() }
    $payload.Position = 0
    $env:WINKUBE_ZIP_SIZE = $payload.Length
    $env:WINKUBE_ZIP_HASH = (Get-FileHash -InputStream $payload).Hash
    $payload.Position = 0
    rustc --edition 2024 -D warnings -C opt-level=2 -C strip=symbols "$PSScriptRoot/../packaging/setup.rs" -o $Output
    if ($LASTEXITCODE) { throw 'Installer build failed.' }
    $stream = [IO.File]::Open($Output,'Append','Write','None')
    try { $payload.CopyTo($stream) } finally { $stream.Dispose() }
} finally {
    $payload.Dispose()
    $env:WINKUBE_ZIP_SIZE, $env:WINKUBE_ZIP_HASH = $oldSize, $oldHash
}
