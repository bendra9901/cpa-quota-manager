# Shared by the other scripts.
$ErrorActionPreference = 'Stop'
$DefaultInstallDir = Join-Path $env:LOCALAPPDATA 'Programs\CPAQuotaManager'
$DataDir = Join-Path $env:LOCALAPPDATA 'CPAQuotaManager'

function Find-QuotaManager([string]$InstallDir = $DefaultInstallDir) {
    foreach ($p in (Join-Path $InstallDir 'cpa-quota-manager.exe'), (Join-Path $PSScriptRoot '..\dist\cpa-quota-manager.exe')) {
        if (Test-Path $p) { return (Resolve-Path $p).Path }
    }
    throw 'cpa-quota-manager.exe was not found. Run scripts\build-windows.ps1 and scripts\install.ps1 first.'
}

function Invoke-QuotaManager([string]$Exe, [string[]]$Arguments) {
    & $Exe @Arguments
    if ($LASTEXITCODE -ne 0) { throw "cpa-quota-manager $($Arguments -join ' ') failed (exit code $LASTEXITCODE)" }
}
