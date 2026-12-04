# Nazgul uninstaller (Administrator PowerShell):  irm {{SAURON_URL}}/uninstall.ps1 | iex
$admin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $admin) { Write-Host 'Please run this in an Administrator PowerShell.' -ForegroundColor Red; return }
$dir = Join-Path $env:ProgramFiles 'Nazgul'
$exe = Join-Path $dir 'nazgul.exe'
if (Test-Path $exe) {
  & $exe stop 2>$null | Out-Null
  & $exe uninstall 2>$null | Out-Null
  Start-Sleep -Seconds 1
}
Get-NetFirewallRule -DisplayName 'Nazgul Agent' -ErrorAction SilentlyContinue | Remove-NetFirewallRule
Remove-Item -Recurse -Force $dir -ErrorAction SilentlyContinue
Remove-Item -Recurse -Force (Join-Path $env:ProgramData 'Nazgul') -ErrorAction SilentlyContinue
Write-Host 'Nazgul removed. (Remove the node from the Sauron dashboard if you like.)' -ForegroundColor Green
