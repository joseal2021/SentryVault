param(
    [switch]$All,
    [string]$Version = "dev"
)

$ErrorActionPreference = "Stop"
$RepoRoot = Split-Path -Parent $PSScriptRoot
$DistDir = Join-Path $RepoRoot "dist"
New-Item -ItemType Directory -Force -Path $DistDir | Out-Null

function Build-Target {
    param(
        [string]$GOOS,
        [string]$GOARCH,
        [string]$GOARM,
        [string]$OutputName
    )
    Write-Host "Building $OutputName ($GOOS/$GOARCH, version=$Version)..." -ForegroundColor Cyan
    $env:CGO_ENABLED = "0"
    $env:GOOS = $GOOS
    $env:GOARCH = $GOARCH
    if ($GOARM) {
        $env:GOARM = $GOARM
    } else {
        Remove-Item Env:GOARM -ErrorAction SilentlyContinue
    }

    $outPath = Join-Path $DistDir $OutputName
    Push-Location $RepoRoot
    try {
        & go build -trimpath -ldflags="-s -w -X main.Version=$Version" -o $outPath ./cmd/sentryvault
        if ($LASTEXITCODE -ne 0) {
            throw "go build failed for $OutputName"
        }
    } finally {
        Pop-Location
    }
    $sizeMB = [math]::Round((Get-Item $outPath).Length / 1MB, 2)
    Write-Host "  -> $outPath ($sizeMB MB)" -ForegroundColor Green
}

# Primary target: Raspberry Pi Zero 2 W (64-bit Raspberry Pi OS Lite)
Build-Target -GOOS "linux" -GOARCH "arm64" -OutputName "sentryvault-linux-arm64"

if ($All) {
    # Fallback: 32-bit Raspberry Pi OS
    Build-Target -GOOS "linux" -GOARCH "arm" -GOARM "7" -OutputName "sentryvault-linux-armv7"
    # Local Windows development/testing build
    Build-Target -GOOS "windows" -GOARCH "amd64" -OutputName "sentryvault-windows-amd64.exe"
}

$sumLines = Get-ChildItem $DistDir -File | Where-Object { $_.Name -like 'sentryvault-*' -and $_.Name -notlike '*~' } | Sort-Object Name | ForEach-Object {
    $h = (Get-FileHash -Algorithm SHA256 -Path $_.FullName).Hash.ToLowerInvariant()
    "$h  $($_.Name)"
}
if ($sumLines) {
    [System.IO.File]::WriteAllText((Join-Path $DistDir "SHA256SUMS"), ($sumLines -join "`n") + "`n", (New-Object System.Text.UTF8Encoding($false)))
    Write-Host "  -> $(Join-Path $DistDir 'SHA256SUMS')" -ForegroundColor Green
}

Write-Host "`nDone! Copy dist\sentryvault-linux-arm64 to your Pi Zero 2 W." -ForegroundColor Green
