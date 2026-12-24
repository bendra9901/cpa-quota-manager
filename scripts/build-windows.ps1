<#
.SYNOPSIS
  Checks, tests and builds CPA Quota Manager into dist\.
.DESCRIPTION
  The plugin (a DLL) also needs a C compiler: gcc or clang in PATH, or
  llvm-mingw in %LOCALAPPDATA%\Programs\llvm-mingw. Without one only the
  program is built. -Package also makes the release archive.
.EXAMPLE
  .\scripts\build-windows.ps1 -Version 1.2.0 -Package
#>
param(
    [ValidatePattern('^[0-9A-Za-z.\-]+$')][string]$Version = '1.2.0',
    [switch]$Arm64,
    [switch]$Package,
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

$cc = Join-Path $env:LOCALAPPDATA 'Programs\llvm-mingw\bin\x86_64-w64-mingw32-clang.exe'
if (-not (Test-Path $cc)) { $cc = (Get-Command x86_64-w64-mingw32-gcc, gcc, clang -ErrorAction SilentlyContinue | Select-Object -First 1).Source }
if (-not $cc -and $Package) { throw 'A release needs the plugin, and the plugin needs a C compiler (see README).' }

$saved = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED, $env:CC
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
    if ($cc) {
        $env:GOARCH, $env:CGO_ENABLED, $env:CC = 'amd64', '1', $cc
        $out = Join-Path $dist 'cpa-quota-manager.dll'
        Invoke-Checked 'build plugin windows/amd64' {
            & $go build -buildmode=c-shared -trimpath -ldflags "-s -w -X cpa-quota-manager/internal/app.Version=$Version" -o $out ./cmd/cpa-quota-manager-plugin
        }
        Remove-Item (Join-Path $dist 'cpa-quota-manager.h')
    } else {
        Write-Warning 'No C compiler was found; the plugin was not built.'
    }
    Copy-Item configs\config.example.json, README.md $dist -Force
    if ($Package) {
        $name = "cpa-quota-manager-$Version-windows-amd64"
        $stage = Join-Path $dist $name
        if (Test-Path $stage) { Remove-Item $stage -Recurse -Force }
        New-Item -ItemType Directory "$stage\dist" | Out-Null
        Copy-Item Install.cmd, README.md, README.en.md, LICENSE, THIRD_PARTY_NOTICES.md, docs, scripts $stage -Recurse
        Remove-Item "$stage\scripts\build-windows.ps1"
        Remove-Item "$stage\docs\superpowers" -Recurse # design notes, not user documentation
        foreach ($f in 'cpa-quota-manager.exe', 'cpa-quota-manager.dll', 'config.example.json') { Copy-Item (Join-Path $dist $f) "$stage\dist" }
        Compress-Archive $stage "$dist\$name.zip" -Force
        Remove-Item $stage -Recurse -Force
        $sha = [Security.Cryptography.SHA256]::Create()
        $hash = [BitConverter]::ToString($sha.ComputeHash([IO.File]::ReadAllBytes("$dist\$name.zip"))).Replace('-', '').ToLower()
        [IO.File]::WriteAllText("$dist\$name.zip.sha256", "$hash  $name.zip`n")
    }
    Get-ChildItem $dist -File | Select-Object Name, @{ n = 'MB'; e = { [math]::Round($_.Length / 1MB, 2) } } | Format-Table -AutoSize
}
finally {
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED, $env:CC = $saved
    Pop-Location
}
