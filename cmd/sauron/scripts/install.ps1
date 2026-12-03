# Nazgul installer for Windows (run in an Administrator PowerShell):
#   & ([scriptblock]::Create((irm {{SAURON_URL}}/install.ps1))) -Token <TOKEN>
param(
  [Parameter(Mandatory = $true)][string]$Token,
  [int]$Port = 9877,
  [string]$Name = $env:COMPUTERNAME,
  [switch]$NoRegister
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
$Sauron = '{{SAURON_URL}}'

$admin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $admin) { Write-Host 'Please run this in an Administrator PowerShell.' -ForegroundColor Red; return }

$arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
$dir = Join-Path $env:ProgramFiles 'Nazgul'
$exe = Join-Path $dir 'nazgul.exe'
New-Item -ItemType Directory -Force -Path $dir | Out-Null

if (Test-Path $exe) {
  Write-Host '>> Removing previous Nazgul service'
  try { & $exe stop 2>&1 | Out-Null } catch {}
  try { & $exe uninstall 2>&1 | Out-Null } catch {}
  Start-Sleep -Seconds 1
}

Write-Host ">> Downloading nazgul-windows-$arch.exe from Sauron"
Invoke-WebRequest -UseBasicParsing -Uri "$Sauron/download/nazgul-windows-$arch.exe" -OutFile "$exe.tmp"
Move-Item -Force "$exe.tmp" $exe

Write-Host '>> Installing boot-time service'
& $exe install --token $Token --port $Port
& $exe start

Write-Host ">> Opening firewall port $Port"
Get-NetFirewallRule -DisplayName 'Nazgul Agent' -ErrorAction SilentlyContinue | Remove-NetFirewallRule
New-NetFirewallRule -DisplayName 'Nazgul Agent' -Direction Inbound -Protocol TCP -LocalPort $Port -Action Allow | Out-Null

if (-not $NoRegister) {
  $ip = ''
  $ts = Get-Command tailscale -ErrorAction SilentlyContinue
  if (-not $ts -and (Test-Path "$env:ProgramFiles\Tailscale\tailscale.exe")) { $ts = "$env:ProgramFiles\Tailscale\tailscale.exe" }
  if ($ts) { try { $ip = (& $ts ip -4 2>$null | Select-Object -First 1) } catch {} }
  Write-Host ">> Registering with Sauron as '$Name' $ip"
  try {
    $body = @{ name = $Name; ip = "$ip"; port = $Port } | ConvertTo-Json
    Invoke-RestMethod -Method Post -Uri "$Sauron/api/register" -Headers @{ Authorization = "Bearer $Token" } -ContentType 'application/json' -Body $body | Out-Null
  } catch { Write-Host '!! Could not register automatically - add this machine in the Sauron UI instead.' -ForegroundColor Yellow }
}

Write-Host ''
Write-Host "The Nazgul rides. Listening on port $Port and starts on boot." -ForegroundColor Green
Write-Host 'Tip: for full temps/clocks/fans/power, run LibreHardwareMonitor with Options > Remote Web Server enabled.'
Write-Host "Uninstall: irm $Sauron/uninstall.ps1 | iex"
