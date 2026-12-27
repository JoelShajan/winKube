#Requires -Version 7.0
param(
    [string]$Bin=(Join-Path $PSScriptRoot '../target/native'),
    [ValidateRange(2,100)][int]$Runs=4,
    [switch]$Docker
)
$ErrorActionPreference='Stop'
$w=(Resolve-Path -LiteralPath (Join-Path $Bin 'winkube.exe')).Path
$base=(Resolve-Path "$PSScriptRoot/../target").Path
$root=Join-Path $base ('timing-'+[guid]::NewGuid().ToString('N'))
$saved=$env:LOCALAPPDATA,$env:USERPROFILE,$env:HOME,$env:DOCKER_CONFIG

function Measure-Launch {
    $options=[Diagnostics.ProcessStartInfo]::new()
    $options.FileName=$w
    $options.UseShellExecute=$false
    $options.CreateNoWindow=$true
    $options.RedirectStandardOutput=$true
    $options.RedirectStandardError=$true
    foreach($arg in $args){$options.ArgumentList.Add($arg)}
    $watch=[Diagnostics.Stopwatch]::StartNew()
    $process=[Diagnostics.Process]::Start($options)
    $out=$process.StandardOutput.ReadToEndAsync()
    $err=$process.StandardError.ReadToEndAsync()
    $process.WaitForExit()
    $watch.Stop()
    if ($process.ExitCode -or $out.Result -notmatch 'API ready') {throw $err.Result}
    $process.Dispose()
    return $watch.ElapsedMilliseconds
}

try {
    if(!$env:DOCKER_CONFIG){$env:DOCKER_CONFIG=Join-Path $env:USERPROFILE '.docker'}
    $env:LOCALAPPDATA=$env:USERPROFILE=$env:HOME=$root
    $modes=@('plain')
    if ($Docker){$modes+='docker'}
    foreach ($mode in $modes){
        $port=if($mode -eq 'plain'){18450}else{18460}
        $params=@('--cluster',$mode,'up')
        if ($mode -eq 'docker'){$params+=@('--engine','docker')}
        & $w create $mode --api-port $port | Out-Host
        if ($LASTEXITCODE){throw 'Profile creation failed'}
        try {
            foreach($n in 1..$Runs){
                $duration=Measure-Launch @params
                $repeat=if ($n -eq 2){Measure-Launch @params}
                [pscustomobject]@{Mode=$mode;Run=$n;StartMs=$duration;AlreadyRunningMs=$repeat}
                & $w --cluster $mode down | Out-Null
                if($LASTEXITCODE){throw 'Stop failed'}
            }
        } finally {
            & $w --cluster $mode down | Out-Null
            if($LASTEXITCODE){throw 'Teardown failed'}
        }
    }
    if ((Resolve-Path $root).Path -eq $root -and (Split-Path $root -Leaf) -match '^timing-[a-f0-9]{32}$'){
        Remove-Item -LiteralPath $root -Recurse -Force
    }
} finally {
    $env:LOCALAPPDATA,$env:USERPROFILE,$env:HOME,$env:DOCKER_CONFIG=$saved
}
