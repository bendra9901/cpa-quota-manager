<#
.SYNOPSIS
  Checks, tests and builds CPA Quota Manager into dist\.
.EXAMPLE
  .\scripts\build-windows.ps1 -Version 1.0.0 -Arm64
#>
param(
    [ValidatePattern('^[0-9A-Za-z.\-]+$')][string]$Version = '1.0.0',
    [switch]$Arm64,
    [switch]$SkipTests
)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot

$go = (Get-Command go -ErrorAction SilentlyContinue).Source
if (-not $go) { $go = Join-Path $env:LOCALAPPDATA 'Programs\Go\bin\go.exe' }
if (-not (Test-Path $go)) { throw 'Go was not found. Install it from https://go.dev/dl/ and open a new terminal.' }
$gofmt = Join-Path (Split-Path -Parent $go) 'gofmt.exe'

function Invoke-Checked([string]$What, [scriptblock]$Command) {
    Write-Host "== $What"
    & $Command
    if ($LASTEXITCODE -ne 0) { throw "$What failed (exit code $LASTEXITCODE)" }
}

$saved = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED
Push-Location $root
try {
    $env:CGO_ENABLED = '0'
    if (-not $SkipTests) {
        $bad = & $gofmt -l cmd internal migrations tests web
        if ($LASTEXITCODE -ne 0 -or $bad) { throw "gofmt found problems: $bad" }
        Invoke-Checked 'go vet' { & $go vet ./... }
        Invoke-Checked 'go test' { & $go test ./... }
    }
    $dist = Join-Path $root 'dist'
    New-Item -ItemType Directory -Force $dist | Out-Null
    $env:GOOS = 'windows'
    $targets = @(@{ Arch = 'amd64'; File = 'cpa-quota-manager.exe' })
    if ($Arm64) { $targets += @{ Arch = 'arm64'; File = 'cpa-quota-manager-arm64.exe' } }
    foreach ($t in $targets) {
        $env:GOARCH = $t.Arch
        $out = Join-Path $dist $t.File
        Invoke-Checked "build windows/$($t.Arch)" {
            & $go build -trimpath -ldflags "-s -w -X cpa-quota-manager/internal/app.Version=$Version" -o $out ./cmd/cpa-quota-manager
        }
    }
    Copy-Item configs\config.example.json, README.md $dist -Force
    Get-ChildItem $dist -File | Select-Object Name, @{ n = 'MB'; e = { [math]::Round($_.Length / 1MB, 2) } } | Format-Table -AutoSize
}
finally {
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = $saved
    Pop-Location
}
