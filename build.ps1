[CmdletBinding()]
param(
    [switch]$SkipInstaller,
    [Parameter(ValueFromRemainingArguments = $true)]
    [string[]]$MyGoArgs
)

$ErrorActionPreference = 'Stop'
$root = (Resolve-Path -LiteralPath $PSScriptRoot).Path

# The app pins Go 1.27.3 and MyGo v1.0.0-beta.14 in go.mod. Keep a caller's
# explicit toolchain override, otherwise use the pinned toolchain.
if (-not $env:GOTOOLCHAIN) {
    $env:GOTOOLCHAIN = 'go1.27.3'
}
# Keep compiler/MyGo staging files inside this checkout. This also avoids
# inheriting a locked-down or read-only system TEMP directory on Windows.
$workspaceCache = Join-Path $root '.gocache'
$workspaceTmp = Join-Path $root '.gotmp'
New-Item -ItemType Directory -Force -Path $workspaceCache, $workspaceTmp | Out-Null
if (-not $env:GOCACHE) {
    $env:GOCACHE = $workspaceCache
}
if (-not $env:GOTMPDIR) {
    $env:GOTMPDIR = $workspaceTmp
}
$env:TEMP = $workspaceTmp
$env:TMP = $workspaceTmp

# Cargo's vendored-source checksums cover the original LF bytes. A Windows
# checkout with core.autocrlf=true can otherwise turn those files into CRLF
# and make an offline build fail before compiling anything. Normalize the
# text files byte-for-byte (Latin-1 round-trip) without touching binaries.
$vendorDir = Join-Path $root 'helper\vendor'
if (Test-Path -LiteralPath $vendorDir) {
    $latin1 = [System.Text.Encoding]::GetEncoding(28591)
    $normalized = 0
    foreach ($file in Get-ChildItem -LiteralPath $vendorDir -Recurse -File -Force) {
        $bytes = [System.IO.File]::ReadAllBytes($file.FullName)
        if ([Array]::IndexOf($bytes, [byte]0) -ge 0) { continue }
        $text = $latin1.GetString($bytes)
        if (-not $text.Contains("`r`n")) { continue }
        $text = $text.Replace("`r`n", "`n")
        [System.IO.File]::WriteAllBytes($file.FullName, $latin1.GetBytes($text))
        $normalized++
    }
    if ($normalized -gt 0) {
        Write-Host "Normalized line endings in $normalized vendored source file(s)."
    }
}

Write-Host '==> [1/2] Compiling Rust thumbnail helpers (linux amd64 + arm64, offline)'
& (Join-Path $root 'helper\build.ps1')
if ($LASTEXITCODE -ne 0) {
    throw "Rust helper build failed (exit $LASTEXITCODE)"
}

Write-Host ''
if ($SkipInstaller) {
    Write-Host '==> [2/2] Building Windows app and executable with MyGo (installer skipped)'
} else {
    Write-Host '==> [2/2] Building Windows app, executable and MyGo installer'
}
$goArgs = @('tool', 'mygo', 'build', '.')
if ($SkipInstaller) {
    $goArgs += '-skip-installer'
}
if ($MyGoArgs) {
    $goArgs += $MyGoArgs
}
Push-Location $root
try {
    & go @goArgs
    if ($LASTEXITCODE -ne 0) {
        throw "MyGo build failed (exit $LASTEXITCODE)"
    }
} finally {
    Pop-Location
}

$outDir = Join-Path $root 'build\windows-amd64'
Write-Host ''
Write-Host "Build complete: $outDir"
$exe = Join-Path $outDir 'Linux File Look.exe'
if (Test-Path -LiteralPath $exe) {
    Write-Host "Executable: $exe"
}
if (-not $SkipInstaller) {
    Get-ChildItem -LiteralPath $outDir -File -Filter '*-setup-*.exe' -ErrorAction SilentlyContinue | ForEach-Object {
        Write-Host "Installer:  $($_.FullName)"
    }
}
