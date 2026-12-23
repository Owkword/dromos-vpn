# Run this script once in an Administrator PowerShell window on Windows.
# It installs WSL2 (Ubuntu) and usbipd-win (optional, only needed for direct USB deploy via `xtool dev`;
# not required if you only build DromosVPN.ipa for SideStore).

$ErrorActionPreference = "Stop"

$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $isAdmin) {
    Write-Host "Please right-click PowerShell and select 'Run as Administrator', then re-run this script." -ForegroundColor Yellow
    exit 1
}

Write-Host "[1/2] Installing WSL2 + Ubuntu..." -ForegroundColor Cyan
wsl --install -d Ubuntu

Write-Host "[2/2] Installing usbipd-win (for optional direct USB iPhone install from WSL)..." -ForegroundColor Cyan
winget install --id dorssel.usbipd-win -e --accept-source-agreements --accept-package-agreements

Write-Host ""
Write-Host "Done! Restart Windows when prompted, finish setting your Ubuntu username/password," -ForegroundColor Green
Write-Host "then open Ubuntu (WSL) and run:" -ForegroundColor Green
Write-Host "  bash /mnt/c/Users/owkwo/.gemini/antigravity/scratch/dromos-vpn/ios/setup_xtool_in_wsl.sh" -ForegroundColor White
