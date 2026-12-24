<#
.SYNOPSIS
  Removes CPA Quota Manager. Configuration and history stay unless -RemoveData is given.
#>
param(
    [string]$InstallDir,
    [switch]$RemoveData,
    [switch]$Force
)
. (Join-Path $PSScriptRoot 'common.ps1')
if (-not $InstallDir) { $InstallDir = $DefaultInstallDir }
$exe = Join-Path $InstallDir 'cpa-quota-manager.exe'

if (Test-Path $exe) {
    # Accounts in cooldown stay disabled in CLIProxyAPI once nobody reactivates them.
    $state = & $exe status --json | ConvertFrom-Json
    if ($state.running -and $state.plugin) {
        throw "The plugin is active inside CLIProxyAPI. Remove cpa-quota-manager from the plugins section of its config.yaml first, then delete plugins\cpa-quota-manager.dll."
    }
    if ($state.accounts.cooldown -gt 0 -and -not $Force) {
        throw "$($state.accounts.cooldown) account(s) are in cooldown and would stay disabled in CLIProxyAPI. Enable them first (cpa-quota-manager accounts), or repeat with -Force."
    }
    # The original priorities are only known to Quota Manager.
    if ($state.balance.applied -and -not $Force) {
        throw 'Balancing changed the account priorities in CLIProxyAPI. Run "cpa-quota-manager config set balance.enabled false" (monitor_only must be off), keep Quota Manager running until "cpa-quota-manager status" shows "Balancing  off", then remove it. Or repeat with -Force.'
    }
    Invoke-QuotaManager $exe 'autostart', 'disable'
    Invoke-QuotaManager $exe 'stop'
    # Only files the installer created are removed.
    foreach ($f in 'cpa-quota-manager.exe', 'README.md', 'config.example.json') {
        $p = Join-Path $InstallDir $f
        if (Test-Path $p) { Remove-Item $p -Force }
    }
    if (-not (Get-ChildItem $InstallDir -Force)) { Remove-Item $InstallDir }
} else {
    Write-Host "Nothing is installed in $InstallDir."
}

$key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
$path = [string]$key.GetValue('Path', '', 'DoNotExpandEnvironmentNames')
if (($path -split ';') -contains $InstallDir) {
    $key.SetValue('Path', (($path -split ';' | Where-Object { $_ -ne $InstallDir }) -join ';'), 'ExpandString')
    [Environment]::SetEnvironmentVariable('CPAQM_REFRESH', $null, 'User')
}
$key.Close()

if ($RemoveData -and (Test-Path $DataDir)) {
    Remove-Item $DataDir -Recurse -Force
    Write-Host "Removed configuration and history: $DataDir"
} elseif (Test-Path $DataDir) {
    Write-Host "Configuration and history were kept: $DataDir"
}
Write-Host 'CPA Quota Manager was removed. CLIProxyAPI was not changed.'
