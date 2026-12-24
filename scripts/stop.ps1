<#
.SYNOPSIS
  Stops the monitoring engine gracefully. Account states are preserved.
#>
param([string]$Config)
. (Join-Path $PSScriptRoot 'common.ps1')
$arguments = @('stop')
if ($Config) { $arguments += '--config', $Config }
Invoke-QuotaManager (Find-QuotaManager) $arguments
