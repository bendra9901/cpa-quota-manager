<#
.SYNOPSIS
  Installs CPA Quota Manager for the current user. No administrator rights needed.
.DESCRIPTION
  Copies the program only. CLIProxyAPI is not touched, and an existing
  configuration and history are kept.
.EXAMPLE
  .\scripts\install.ps1 -AddToPath -Autostart
#>
param(
    [string]$InstallDir,
    [switch]$AddToPath,
    [switch]$Autostart,
    [switch]$Quiet
)
. (Join-Path $PSScriptRoot 'common.ps1')
if (-not $InstallDir) { $InstallDir = $DefaultInstallDir }

$arch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
$dist = Join-Path $PSScriptRoot '..\dist'
$source = Join-Path $dist 'cpa-quota-manager.exe'
$native = Join-Path $dist 'cpa-quota-manager-arm64.exe'
if ($arch -eq 'ARM64' -and (Test-Path $native)) { $source = $native }
if (-not (Test-Path $source)) { throw 'dist\cpa-quota-manager.exe is missing. Run scripts\build-windows.ps1 first.' }

$exe = Join-Path $InstallDir 'cpa-quota-manager.exe'
$wasRunning = $false
if (Test-Path $exe) {
    $state = & $exe status --json | ConvertFrom-Json
    $wasRunning = [bool]($state.running -and -not $state.plugin)
    if ($wasRunning) { Invoke-QuotaManager $exe 'stop' }
}
New-Item -ItemType Directory -Force $InstallDir | Out-Null
Copy-Item $source $exe -Force
foreach ($f in 'README.md', 'config.example.json') {
    $p = Join-Path $dist $f
    if (Test-Path $p) { Copy-Item $p $InstallDir -Force }
}

if ($AddToPath) {
    # Read the raw value so entries such as %USERPROFILE%\bin are not expanded.
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
    $path = [string]$key.GetValue('Path', '', 'DoNotExpandEnvironmentNames')
    if (($path -split ';') -notcontains $InstallDir) {
        # Keep a trailing separator so that uninstalling restores the exact value.
        $new = if (-not $path) { $InstallDir } elseif ($path.EndsWith(';')) { "$path$InstallDir;" } else { "$path;$InstallDir" }
        $key.SetValue('Path', $new, 'ExpandString')
        # Setting any variable through .NET broadcasts the change to Explorer.
        [Environment]::SetEnvironmentVariable('CPAQM_REFRESH', $null, 'User')
        Write-Host 'Added to your PATH. Open a new terminal to use it.'
    }
    $key.Close()
}
if ($Autostart) { Invoke-QuotaManager $exe 'autostart', 'enable' }
if ($wasRunning) { Invoke-QuotaManager $exe 'start', '--background' }

Write-Host "`nInstalled: $exe"
if ($Quiet) { return }
Write-Host 'Next steps:'
Write-Host "  & '$exe' config set-key"
Write-Host "  & '$exe' start --background --monitor-only"
Write-Host "  & '$exe' status"
