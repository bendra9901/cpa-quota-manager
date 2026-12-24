<#
.SYNOPSIS
  Starts the monitoring engine in the background.
.EXAMPLE
  .\scripts\start.ps1 -MonitorOnly -Dashboard
#>
param([switch]$MonitorOnly, [switch]$Dashboard, [string]$Config)
. (Join-Path $PSScriptRoot 'common.ps1')
$arguments = @('start', '--background')
if ($MonitorOnly) { $arguments += '--monitor-only' }
if ($Dashboard) { $arguments += '--dashboard' }
if ($Config) { $arguments += '--config', $Config }
Invoke-QuotaManager (Find-QuotaManager) $arguments
