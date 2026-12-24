@echo off
rem Double-click to install CPA Quota Manager as a CLIProxyAPI plugin.
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0scripts\install-plugin.ps1" %*
pause
