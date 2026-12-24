<#
.SYNOPSIS
  Installs CPA Quota Manager as a CLIProxyAPI plugin for the current user.
.DESCRIPTION
  1. Installs cpa-quota-manager.exe (settings, status and dashboard).
  2. Stores the CLIProxyAPI management key, encrypted, if none is stored yet.
  3. Copies the plugin into CLIProxyAPI's plugins folder.
  4. Adds a "plugins" section to CLIProxyAPI's config.yaml, after asking and
     after making a backup. An existing section is never edited.
  A running CLIProxyAPI loads the plugin by itself; no restart is needed.
.EXAMPLE
  .\scripts\install-plugin.ps1
.EXAMPLE
  .\scripts\install-plugin.ps1 -CLIProxyExe D:\cpa\cli-proxy-api.exe -CLIProxyConfig D:\cpa\config.yaml
#>
param(
    [string]$CLIProxyExe,
    [string]$CLIProxyConfig,
    [string]$InstallDir,
    [switch]$Yes
)
. (Join-Path $PSScriptRoot 'common.ps1')
if (-not $InstallDir) { $InstallDir = $DefaultInstallDir }
$dll = Join-Path $PSScriptRoot '..\dist\cpa-quota-manager.dll'
if (-not (Test-Path $dll)) { throw 'dist\cpa-quota-manager.dll is missing. Download a release, or run scripts\build-windows.ps1 with a C compiler installed.' }

# Find CLIProxyAPI: the parameters, else the running process.
if (-not $CLIProxyExe) {
    $running = @(Get-CimInstance Win32_Process -Filter "Name='cli-proxy-api.exe'" | Where-Object ExecutablePath)
    if ($running.Count -ne 1) { throw "Found $($running.Count) running CLIProxyAPI processes. Start CLIProxyAPI, or name it with -CLIProxyExe and -CLIProxyConfig." }
    $CLIProxyExe = $running[0].ExecutablePath
    if (-not $CLIProxyConfig -and $running[0].CommandLine -match '--?config[= ]+(?:"([^"]+)"|(\S+))') {
        $CLIProxyConfig = @($Matches[1], $Matches[2] | Where-Object { $_ })[0]
    }
}
$CLIProxyExe = (Resolve-Path $CLIProxyExe).Path
$cpaDir = Split-Path -Parent $CLIProxyExe
if (-not $CLIProxyConfig) { $CLIProxyConfig = 'config.yaml' }
if (-not [IO.Path]::IsPathRooted($CLIProxyConfig)) { $CLIProxyConfig = Join-Path $cpaDir $CLIProxyConfig }
if (-not (Test-Path $CLIProxyConfig)) { throw "CLIProxyAPI's configuration was not found: $CLIProxyConfig. Name it with -CLIProxyConfig." }
Write-Host "CLIProxyAPI:   $CLIProxyExe"
Write-Host "Configuration: $CLIProxyConfig`n"

& (Join-Path $PSScriptRoot 'install.ps1') -InstallDir $InstallDir -Quiet
$exe = Join-Path $InstallDir 'cpa-quota-manager.exe'

$yaml = [IO.File]::ReadAllText($CLIProxyConfig)
$settings = & $exe config show | Out-String | ConvertFrom-Json
if ($yaml -match '(?m)^[ ]{0,4}port:[ ]*(\d+)' -and $settings.cliproxy.base_url -eq 'http://127.0.0.1:8317' -and $Matches[1] -ne '8317') {
    Invoke-QuotaManager $exe 'config', 'set', 'cliproxy.base_url', "http://127.0.0.1:$($Matches[1])"
}
if (-not $settings.cliproxy.management_key) {
    Write-Host 'Enter the management key: the password you use for the CLIProxyAPI panel. It is not shown while you type.'
    Invoke-QuotaManager $exe 'config', 'set-key'
}

# The standalone program and the plugin must not run at the same time.
$state = & $exe status --json | Out-String | ConvertFrom-Json
if ($state.running -and -not $state.plugin) { Invoke-QuotaManager $exe 'stop' }
Invoke-QuotaManager $exe 'autostart', 'disable'

$plugins = Join-Path $cpaDir 'plugins'
$target = Join-Path $plugins 'cpa-quota-manager.dll'
$update = Test-Path $target
New-Item -ItemType Directory -Force $plugins | Out-Null
Copy-Item $dll $target -Force
Write-Host "Plugin copied:  $target"

$data = (& $exe config path --json | Out-String | ConvertFrom-Json).path
$quote = { param($s) "'" + $s.Replace("'", "''") + "'" }
$section = @"
plugins:
  enabled: true
  dir: $(& $quote $plugins)
  configs:
    cpa-quota-manager:
      enabled: true
      priority: 1
      config_file: $(& $quote $data)
"@ -replace "`r`n", "`n"

if ($yaml -match '(?m)^plugins[ ]*:') {
    if ($yaml -match '(?m)^[ ]+cpa-quota-manager[ ]*:') {
        Write-Host "`nThe plugin is already listed in config.yaml; nothing was changed there."
        if ($update) { Write-Host 'Restart CLIProxyAPI to use the new plugin version.' }
    } else {
        Write-Host "`nconfig.yaml already has a `"plugins`" section, which this script does not edit."
        Write-Host "Copy the DLL to the folder named there and merge these lines yourself:`n`n$section"
    }
    return
}
Write-Host "`nThese lines will be added to ${CLIProxyConfig}:`n`n$section`n"
if (-not $Yes -and (Read-Host 'Add them now? [y/N]') -notmatch '^(y|yes|ya)$') {
    Write-Host 'Nothing was changed. Add the lines yourself to switch the plugin on.'
    return
}
$utf8 = New-Object Text.UTF8Encoding($false)
$new = $yaml.TrimEnd() + "`n`n" + $section + "`n"
$check = "$CLIProxyConfig.cpaqm-check"
try {
    [IO.File]::WriteAllText($check, $new, $utf8)
    $report = & $CLIProxyExe -check-config -config $check 2>&1 | Out-String
    if ($LASTEXITCODE -ne 0) { throw "CLIProxyAPI does not accept the new configuration; nothing was changed.`n$report" }
} finally {
    Remove-Item $check -Force -ErrorAction SilentlyContinue
}
$backup = "$CLIProxyConfig.$(Get-Date -Format yyyyMMdd-HHmmss).bak"
Copy-Item $CLIProxyConfig $backup
[IO.File]::WriteAllText($CLIProxyConfig, $new, $utf8)
Write-Host "Backup: $backup"

for ($i = 0; $i -lt 40; $i++) {
    $state = & $exe status --json | Out-String | ConvertFrom-Json
    if ($state.running -and $state.plugin -and $state.monitoring.connected) { break }
    Start-Sleep -Milliseconds 500
}
if ($state.running -and $state.plugin) {
    Write-Host "`nThe plugin is active.`n"
    & $exe status
} else {
    Write-Host "`nThe plugin is installed. Start (or restart) CLIProxyAPI, then check with:`n  & '$exe' status"
}
Write-Host "`nSettings: & '$exe' dashboard"
