[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)][string]$Version,
    [string]$BuildDir = (Join-Path (Split-Path $PSScriptRoot -Parent) 'build')
)

$ErrorActionPreference = 'Stop'
$cleanVersion = $Version.Trim().TrimStart('v')
$root = Split-Path -Parent $PSScriptRoot
$cfg = Get-Content -Raw -LiteralPath (Join-Path $root 'mygo.json') | ConvertFrom-Json
$slug = if ($cfg.slug) { [string]$cfg.slug } else { 'linux-file-look' }
$winDir = Join-Path $BuildDir 'windows-amd64'

$installerName = "$slug-setup-$cleanVersion-amd64.exe"
$portableName  = "$slug-$cleanVersion-windows-amd64-portable.zip"
$archiveName   = "$slug-$cleanVersion-windows-amd64.tar.gz"
$manifestName  = 'update-windows-amd64.json'
$installName   = 'install.ps1'

$requiredWinFiles = @(
    $installerName,
    $portableName,
    $archiveName,
    $manifestName,
    $installName
)

$missing = @()
foreach ($name in $requiredWinFiles) {
    $p = Join-Path $winDir $name
    if (-not (Test-Path -LiteralPath $p -PathType Leaf)) {
        $missing += $p
    } elseif ((Get-Item -LiteralPath $p).Length -le 0) {
        throw "Release artifact is empty: $p"
    }
}
$sumsPath = Join-Path $BuildDir 'SHA256SUMS'
if (-not (Test-Path -LiteralPath $sumsPath -PathType Leaf)) {
    $missing += $sumsPath
}
if ($missing.Count -gt 0) {
    throw "Missing release artifact(s):`n  " + ($missing -join "`n  ")
}

# Verify portable ZIP contains the main executable.
Add-Type -AssemblyName System.IO.Compression.FileSystem
$zip = [System.IO.Compression.ZipFile]::OpenRead((Join-Path $winDir $portableName))
try {
    $hasExe = $false
    foreach ($entry in $zip.Entries) {
        if ($entry.FullName -eq 'Linux File Look.exe') {
            $hasExe = $true
            break
        }
    }
    if (-not $hasExe) {
        throw "Portable zip $portableName does not contain Linux File Look.exe"
    }
} finally {
    $zip.Dispose()
}

# Verify update manifest structure and version.
$manifestPath = Join-Path $winDir $manifestName
$manifest = Get-Content -Raw -LiteralPath $manifestPath | ConvertFrom-Json
if ([string]$manifest.version -ne $cleanVersion) {
    throw "Manifest version '$($manifest.version)' does not match expected '$cleanVersion'"
}
if ([string]::IsNullOrWhiteSpace($manifest.url)) {
    throw 'Manifest url is empty'
}
if ([string]::IsNullOrWhiteSpace($manifest.signature2)) {
    throw 'Manifest signature2 is empty (was MYGO_UPDATER_PRIVATE_KEY set during build?)'
}
if ([string]::IsNullOrWhiteSpace($manifest.notes)) {
    throw 'Manifest notes is empty (check CHANGELOG.md)'
}
$archiveSize = (Get-Item -LiteralPath (Join-Path $winDir $archiveName)).Length
if ([int64]$manifest.size -ne [int64]$archiveSize) {
    throw "Manifest size ($($manifest.size)) does not match $archiveName size ($archiveSize)"
}

# Verify SHA256SUMS entries exist and match actual hashes.
$sums = @{}
foreach ($line in (Get-Content -LiteralPath $sumsPath)) {
    $t = $line.TrimEnd("`r", "`n")
    if ([string]::IsNullOrWhiteSpace($t)) { continue }
    if ($t -notmatch '^([0-9a-fA-F]{64}) [ *](.+)$') {
        throw "Invalid SHA256SUMS line: $t"
    }
    $hash = $Matches[1].ToLowerInvariant()
    $name = $Matches[2]
    $sums[$name] = $hash
    $candidate = Join-Path $winDir $name
    if (-not (Test-Path -LiteralPath $candidate -PathType Leaf)) {
        throw "SHA256SUMS references missing file: $candidate"
    }
    $actual = (Get-FileHash -Algorithm SHA256 -LiteralPath $candidate).Hash.ToLowerInvariant()
    if ($actual -ne $hash) {
        throw "SHA256 mismatch for $name (expected $hash, got $actual)"
    }
}

foreach ($mustHash in @($installerName, $portableName, $archiveName)) {
    if (-not $sums.ContainsKey($mustHash)) {
        throw "SHA256SUMS is missing required entry: $mustHash"
    }
}

Write-Host "Verified release assets for v$cleanVersion in $winDir"
foreach ($name in $requiredWinFiles) {
    $size = (Get-Item -LiteralPath (Join-Path $winDir $name)).Length
    Write-Host ("  OK  {0} ({1:N0} bytes)" -f $name, $size)
}
Write-Host ("  OK  SHA256SUMS ({0} entries verified)" -f $sums.Count)
