# Reproducible ARM64 (OpenWrt) build. Run from the repository root on Windows with PowerShell 7+.
#   pwsh -File scripts/build-openwrt.ps1 [-GoExe <path-to-go.exe>] [-OutDir dist]
param(
    [string]$GoExe = "",
    [string]$OutDir = "dist"
)
$ErrorActionPreference = "Stop"
$Root = Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)
Set-Location $Root
if (-not $GoExe) {
    $cmd = Get-Command go -ErrorAction SilentlyContinue
    if ($cmd) { $GoExe = $cmd.Source }
}
if (-not $GoExe) { throw "Go toolchain not found; install Go 1.23+ or pass -GoExe" }

$env:GOOS = "linux"
$env:GOARCH = "arm64"
$env:CGO_ENABLED = "0"
$Bin = Join-Path $Root "embybond-linux-arm64"
& $GoExe build -trimpath -ldflags="-s -w" -o $Bin ./cmd/embybond
if ($LASTEXITCODE -ne 0) { throw "go build failed" }

$Dist = Join-Path $Root $OutDir
$Stage = Join-Path $Dist "embybond-openwrt-arm64"
New-Item -ItemType Directory -Force -Path $Stage | Out-Null
Copy-Item $Bin (Join-Path $Stage "embybond") -Force
$Config = Join-Path $Root "config\openwrt.json"
if (-not (Test-Path $Config)) { $Config = Join-Path $Root "config\openwrt.example.json" }
if (-not (Test-Path $Config)) { throw "No config/openwrt.json or config/openwrt.example.json found" }
Copy-Item $Config (Join-Path $Stage "config.json") -Force
Copy-Item (Join-Path $Root "openwrt\embybond.init") (Join-Path $Stage "embybond.init") -Force
Copy-Item (Join-Path $Root "openwrt\embybond-xray.init") (Join-Path $Stage "embybond-xray.init") -Force
Copy-Item (Join-Path $Root "openwrt\embybond-exits.init") (Join-Path $Stage "embybond-exits.init") -Force
Copy-Item (Join-Path $Root "openwrt\embybond-admin.init") (Join-Path $Stage "embybond-admin.init") -Force
Copy-Item (Join-Path $Root "scripts\gen-xray-split.sh") (Join-Path $Stage "gen-xray-split.sh") -Force
Copy-Item (Join-Path $Root "scripts\install-openwrt.sh") (Join-Path $Stage "install.sh") -Force
Copy-Item (Join-Path $Root "scripts\uninstall-openwrt.sh") (Join-Path $Stage "uninstall.sh") -Force
# Normalize shell scripts to LF for the router.
Get-ChildItem $Stage -Filter "*.sh" | ForEach-Object { (Get-Content $_.FullName -Raw) -replace "`r`n", "`n" | Set-Content -NoNewline -Encoding ascii $_.FullName }
foreach ($f in @("embybond.init", "embybond-xray.init", "embybond-exits.init", "embybond-admin.init")) {
    $p = Join-Path $Stage $f
    (Get-Content $p -Raw) -replace "`r`n", "`n" | Set-Content -NoNewline -Encoding ascii $p
}
$Tar = Join-Path $Dist "embybond-openwrt-arm64.tar.gz"
if (Test-Path $Tar) { Remove-Item $Tar -Force }
tar -czf $Tar -C $Dist "embybond-openwrt-arm64"
Write-Host "built $Bin ($((Get-Item $Bin).Length) bytes)"
Write-Host "bundle $Tar ($((Get-Item $Tar).Length) bytes)"
