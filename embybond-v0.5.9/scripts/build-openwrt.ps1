# Reproducible OpenWrt builds. Run from the repository root on Windows with PowerShell 7+.
#   pwsh -File scripts/build-openwrt.ps1 [-GoExe <path-to-go.exe>] [-OutDir dist] [-Arch all|arm64|amd64|armv7|mipsle]
# Produces dist/embybond-openwrt-<arch>.tar.gz and .sha256 for each selected architecture.
param(
    [string]$GoExe = "",
    [string]$OutDir = "dist",
    [ValidateSet("all", "arm64", "amd64", "armv7", "mipsle")]
    [string]$Arch = "all",
    [string]$ConfigPath = ""
)
$ErrorActionPreference = "Stop"
$Root = Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)
Set-Location $Root
if (-not $GoExe) {
    $cmd = Get-Command go -ErrorAction SilentlyContinue
    if ($cmd) { $GoExe = $cmd.Source }
}
if (-not $GoExe) { throw "Go toolchain not found; install Go 1.23+ or pass -GoExe" }

if ($ConfigPath) { $Config = $ConfigPath } else { $Config = Join-Path $Root "config\openwrt.json" }
if (-not (Test-Path $Config)) { $Config = Join-Path $Root "config\openwrt.example.json" }
if (-not (Test-Path $Config)) { throw "No config/openwrt.json or config/openwrt.example.json found" }

$Targets = @(
    @{ Name = "arm64";  GOARCH = "arm64";  GOARM = "";  GOMIPS = "" },
    @{ Name = "amd64";  GOARCH = "amd64";  GOARM = "";  GOMIPS = "" },
    @{ Name = "armv7";  GOARCH = "arm";    GOARM = "7"; GOMIPS = "" },
    @{ Name = "mipsle"; GOARCH = "mipsle"; GOARM = "";  GOMIPS = "softfloat" }
)
if ($Arch -ne "all") { $Targets = @($Targets | Where-Object { $_.Name -eq $Arch }) }

$Dist = Join-Path $Root $OutDir
New-Item -ItemType Directory -Force -Path $Dist | Out-Null

# Keep version/commit in sync with the single source of truth unless overridden.
$Version = $env:EMBYBOND_VERSION
if (-not $Version) {
    $verFile = Join-Path $Root "internal\version\version.go"
    if (Test-Path $verFile) {
        $m = [regex]::Match((Get-Content $verFile -Raw), 'Version\s*=\s*"([^"]+)"')
        if ($m.Success) { $Version = $m.Groups[1].Value }
    }
}
if (-not $Version) { $Version = "0.3.0" }
$Commit = $env:EMBYBOND_COMMIT
if (-not $Commit) {
    try { $Commit = (& git -C $Root rev-parse --short=12 HEAD 2>$null).Trim() } catch { $Commit = "" }
}
if (-not $Commit) { $Commit = "unknown" }
$LdFlags = "-s -w -X embybond/internal/version.Version=$Version -X embybond/internal/version.Commit=$Commit"
Write-Host "building EmbyBond $Version ($Commit)"

foreach ($t in $Targets) {
    $name = $t.Name
    $env:GOOS = "linux"
    $env:GOARCH = $t.GOARCH
    $env:CGO_ENABLED = "0"
    if ($t.GOARM) { $env:GOARM = $t.GOARM } else { Remove-Item Env:GOARM -ErrorAction SilentlyContinue }
    if ($t.GOMIPS) { $env:GOMIPS = $t.GOMIPS } else { Remove-Item Env:GOMIPS -ErrorAction SilentlyContinue }

    $Bin = Join-Path $Root "embybond-linux-$name"
    & $GoExe build -trimpath -ldflags="$LdFlags" -o $Bin ./cmd/embybond
    if ($LASTEXITCODE -ne 0) { throw "go build failed for $name" }

    $Stage = Join-Path $Dist "embybond-openwrt-$name"
    if (Test-Path $Stage) { Remove-Item -Recurse -Force $Stage }
    New-Item -ItemType Directory -Force -Path $Stage | Out-Null
    Copy-Item $Bin (Join-Path $Stage "embybond") -Force
    Copy-Item $Config (Join-Path $Stage "config.json") -Force
    Copy-Item (Join-Path $Root "openwrt\embybond.init") (Join-Path $Stage "embybond.init") -Force
    Copy-Item (Join-Path $Root "openwrt\embybond-xray.init") (Join-Path $Stage "embybond-xray.init") -Force
    Copy-Item (Join-Path $Root "openwrt\embybond-exits.init") (Join-Path $Stage "embybond-exits.init") -Force
    Copy-Item (Join-Path $Root "openwrt\embybond-admin.init") (Join-Path $Stage "embybond-admin.init") -Force
    Copy-Item (Join-Path $Root "openwrt\luci-app-embybond.json") (Join-Path $Stage "luci-app-embybond.json") -Force
    Copy-Item (Join-Path $Root "openwrt\embybond-admin.js") (Join-Path $Stage "embybond-admin.js") -Force
    Copy-Item (Join-Path $Root "scripts\gen-xray-split.sh") (Join-Path $Stage "gen-xray-split.sh") -Force
    Copy-Item (Join-Path $Root "scripts\install-openwrt.sh") (Join-Path $Stage "install.sh") -Force
    Copy-Item (Join-Path $Root "scripts\uninstall-openwrt.sh") (Join-Path $Stage "uninstall.sh") -Force

    # Normalize shell scripts to LF for the router.
    Get-ChildItem $Stage -Filter "*.sh" | ForEach-Object { (Get-Content $_.FullName -Raw) -replace "`r`n", "`n" | Set-Content -NoNewline -Encoding ascii $_.FullName }
    foreach ($f in @("embybond.init", "embybond-xray.init", "embybond-exits.init", "embybond-admin.init")) {
        $p = Join-Path $Stage $f
        (Get-Content $p -Raw) -replace "`r`n", "`n" | Set-Content -NoNewline -Encoding ascii $p
    }

    $Tar = Join-Path $Dist "embybond-openwrt-$name.tar.gz"
    if (Test-Path $Tar) { Remove-Item $Tar -Force }
    tar -czf $Tar -C $Dist "embybond-openwrt-$name"
    $Hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $Tar).Hash.ToLowerInvariant()
    Set-Content -LiteralPath "$Tar.sha256" -Value "$Hash  embybond-openwrt-$name.tar.gz" -Encoding ascii -NoNewline
    Write-Host "built $Bin ($((Get-Item $Bin).Length) bytes)"
    Write-Host "bundle $Tar ($((Get-Item $Tar).Length) bytes)"
}

Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED -ErrorAction SilentlyContinue
Remove-Item Env:GOARM, Env:GOMIPS -ErrorAction SilentlyContinue