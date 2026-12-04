# Nazgul updater for Windows (Administrator PowerShell). Keeps the existing token and port.
#   irm {{SAURON_URL}}/update.ps1 | iex
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
$Sauron = '{{SAURON_URL}}'

$admin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $admin) { Write-Host 'Please run this in an Administrator PowerShell.' -ForegroundColor Red; return }

$exe = Join-Path (Join-Path $env:ProgramFiles 'Nazgul') 'nazgul.exe'
if (-not (Test-Path $exe)) { Write-Host 'Nazgul is not installed here. Install it with the command from the Sauron dashboard.' -ForegroundColor Red; return }

$arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
$old = try { (& $exe version) } catch { '?' }
Write-Host ">> Downloading nazgul-windows-$arch.exe from Sauron"
Invoke-WebRequest -UseBasicParsing -Uri "$Sauron/download/nazgul-windows-$arch.exe" -OutFile "$exe.new"

try { & $exe stop 2>&1 | Out-Null } catch {}
# wait for the service to release the file
for ($i = 0; $i -lt 20; $i++) {
  try { Move-Item -Force "$exe.new" $exe; break } catch { Start-Sleep -Milliseconds 500 }
}
if (Test-Path "$exe.new") { Write-Host '!! Could not replace nazgul.exe (still in use).' -ForegroundColor Red; return }
& $exe start | Out-Null
Write-Host "Nazgul updated: $old -> $(& $exe version)" -ForegroundColor Green
