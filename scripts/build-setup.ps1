<#
  build-setup.ps1 - build ScrewLogger-Setup.exe, the one-click agent installer.

  It embeds a release's monsvc.exe plus the server URL and install key, so the
  installed agent is byte-identical to what the server advertises for
  auto-update (no redundant update right after install).

      powershell -ExecutionPolicy Bypass -File scripts\build-setup.ps1 -Release release\2026.12.17-1

  -KeyFile defaults to the production install key the server reads
  (C:\ProgramData\ScrewLogger\enroll-key.txt, Administrators-only, so run this
  elevated). Anyone holding the built setup.exe can enroll a PC: rotate the key
  file and restart the server to revoke it.
#>
param(
    [Parameter(Mandatory = $true)][string]$Release,
    [string]$Server  = 'http://192.168.0.246:8998',
    [string]$KeyFile = 'C:\ProgramData\ScrewLogger\enroll-key.txt',
    [string]$Out
)
$ErrorActionPreference = 'Stop'
$repo    = Split-Path -Parent $PSScriptRoot
$Release = (Resolve-Path $Release).Path
$agent   = Join-Path $Release 'monsvc.exe'
if (-not $Out) { $Out = Join-Path $Release 'ScrewLogger-Setup.exe' }
foreach ($f in $agent, $KeyFile) { if (-not (Test-Path $f)) { throw "missing $f" } }

$key     = (Get-Content -Raw $KeyFile).Trim()
$version = (& $agent -version | Out-String).Trim()
if (-not $key) { throw "$KeyFile is empty" }

$payload = Join-Path $repo 'cmd\setup\payload\monsvc.exe'
Copy-Item $agent $payload -Force
try {
    Push-Location $repo
    $ld = "-X main.serverURL=$Server -X main.enrollKey=$key -X main.version=$version"
    & go build -trimpath -ldflags $ld -o $Out ./cmd/setup
    if ($LASTEXITCODE -ne 0) { throw "go build failed ($LASTEXITCODE)" }
} finally {
    Pop-Location
    Remove-Item $payload -Force -ErrorAction SilentlyContinue
}
Write-Host "Built $Out (agent $version, server $Server)" -ForegroundColor Green
