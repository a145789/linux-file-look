[CmdletBinding()]
param(
    [switch]$SkipInstaller,
    [switch]$SkipHelper,
    [switch]$SkipVendorNormalize,
    [string]$Version,
    [switch]$PortableZip,
    [Parameter(ValueFromRemainingArguments = $true)]
    [string[]]$MyGoArgs
)

$ErrorActionPreference = 'Stop'
$root = (Resolve-Path -LiteralPath $PSScriptRoot).Path
$outerTemp = $env:TEMP
if (-not $outerTemp) {
    $outerTemp = [System.IO.Path]::GetTempPath()
}

# The app pins Go 1.27.3 and MyGo v1.0.0-beta.17 in go.mod. Keep a caller's
# explicit toolchain override, otherwise use the pinned toolchain.
if (-not $env:GOTOOLCHAIN) {
    $env:GOTOOLCHAIN = 'go1.27.3'
}
# Keep compiler/MyGo staging files inside this checkout. This also avoids
# inheriting a locked-down or read-only system TEMP directory on Windows.
$workspaceCache = Join-Path $root '.gocache'
$workspaceTmp = Join-Path $root '.gotmp'
New-Item -ItemType Directory -Force -Path $workspaceCache, $workspaceTmp | Out-Null
if (-not $env:GOCACHE -and -not $env:CI) {
    $env:GOCACHE = $workspaceCache
}
if (-not $env:GOTMPDIR) {
    $env:GOTMPDIR = $workspaceTmp
}
$env:TEMP = $workspaceTmp
$env:TMP = $workspaceTmp
# MyGo keeps native libraries for plugins (the terminal plugin's
# libghostty-vt) in the user's cache directory. Redirect that cache into the
# workspace for local builds so a restricted LocalAppData cannot block native
# packaging. In CI, keep the runner's LOCALAPPDATA so go test / mygo vet /
# mygo build share the cached native libraries.
if (-not $env:CI) {
    $workspaceLocalAppData = Join-Path $workspaceCache 'localappdata'
    New-Item -ItemType Directory -Force -Path $workspaceLocalAppData | Out-Null
    $env:LOCALAPPDATA = $workspaceLocalAppData
}

$vendorBackups = [System.Collections.Generic.List[object]]::new()
$vendorBackupDir = Join-Path $workspaceTmp ('vendor-crlf-backup-' + [guid]::NewGuid().ToString('N'))

function Restore-VendoredLineEndings {
    # Cargo checks vendored crates against their original LF checksums. Restore
    # any CRLF checkout bytes after the build so normalizing never dirties the
    # working tree (and so a failed build also leaves the checkout untouched).
    foreach ($entry in $vendorBackups) {
        if (Test-Path -LiteralPath $entry.Backup -PathType Leaf) {
            Copy-Item -Force -LiteralPath $entry.Backup -Destination $entry.Path
        }
    }
    if (Test-Path -LiteralPath $vendorBackupDir) {
        Remove-Item -LiteralPath $vendorBackupDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}

function Reset-BuildOutputIntegrity {
    param([string[]]$Paths)
    # A sandboxed checkout can carry a Low integrity label. Build outputs then
    # inherit it and Windows starts them at Low integrity, where writing to
    # the user's AppData (config/logs/window state) is denied. Re-stage only
    # those affected files through a private directory inside the checkout
    # (never a sibling of the repository) so the rename keeps a normal label.
    $lowFiles = @()
    foreach ($path in $Paths) {
        if (-not (Test-Path -LiteralPath $path -PathType Leaf)) { continue }
        $aclText = (& icacls.exe $path 2>$null | Out-String)
        if ($aclText -match 'Low Mandatory Level') { $lowFiles += $path }
    }
    if ($lowFiles.Count -eq 0) { return }

    # Prefer staging inside .gotmp so normal builds never create directories
    # outside the checkout. A Low-integrity sandbox checkout makes .gotmp
    # inherit Low as well; only then fall back to a private, same-volume
    # staging directory in the checkout's parent so Move-Item can preserve a
    # Medium integrity label, and finally to the caller's temp root.
    $candidates = @($workspaceTmp)
    $parentRoot = Split-Path -Parent $root
    if ($parentRoot -and $parentRoot -ne $root -and (Split-Path -Qualifier $parentRoot) -eq (Split-Path -Qualifier $root)) {
        $candidates += $parentRoot
    }
    if ($outerTemp -and $outerTemp -ne $workspaceTmp) { $candidates += $outerTemp }
    $remaining = $lowFiles
    foreach ($base in $candidates) {
        if ($remaining.Count -eq 0) { break }
        $stage = Join-Path $base ('lfl-build-stage-' + [guid]::NewGuid().ToString('N'))
        $nextRemaining = @()
        try {
            New-Item -ItemType Directory -Path $stage -Force | Out-Null
            foreach ($path in $remaining) {
                $leaf = [System.IO.Path]::GetFileName($path)
                $staged = Join-Path $stage $leaf
                Copy-Item -LiteralPath $path -Destination $staged -Force
                $stageAcl = (& icacls.exe $staged 2>$null | Out-String)
                if ($stageAcl -match 'Low Mandatory Level') {
                    $nextRemaining += $path
                    continue
                }
                Move-Item -LiteralPath $staged -Destination $path -Force
            }
        } finally {
            if (Test-Path -LiteralPath $stage) {
                Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue
            }
        }
        $remaining = $nextRemaining
    }
    foreach ($path in $remaining) {
        Write-Warning "Cannot clear Low integrity label for $path because both staging locations inherit Low integrity."
    }
}

try {
    # Cargo's vendored-source checksums cover the original LF bytes. A Windows
    # checkout with core.autocrlf=true can otherwise turn those files into CRLF
    # and make an offline build fail before compiling anything. Normalize the
    # text files byte-for-byte (Latin-1 round-trip) without touching binaries;
    # Restore-VendoredLineEndings puts the original bytes back in finally.
    if (-not $SkipHelper -and -not $SkipVendorNormalize) {
        $vendorDir = Join-Path $root 'helper\vendor'
        if (Test-Path -LiteralPath $vendorDir) {
            $latin1 = [System.Text.Encoding]::GetEncoding(28591)
            $normalized = 0
            foreach ($file in Get-ChildItem -LiteralPath $vendorDir -Recurse -File -Force) {
                $bytes = [System.IO.File]::ReadAllBytes($file.FullName)
                if ([Array]::IndexOf($bytes, [byte]0) -ge 0) { continue }
                $text = $latin1.GetString($bytes)
                if (-not $text.Contains("`r`n")) { continue }
                # Keep compatibility with Windows PowerShell 5.1 (no Path.GetRelativePath).
                $relative = $file.FullName.Substring($vendorDir.Length).TrimStart('\', '/')
                $backup = Join-Path $vendorBackupDir $relative
                $backupParent = Split-Path -Parent $backup
                if (-not (Test-Path -LiteralPath $backupParent)) {
                    New-Item -ItemType Directory -Force -Path $backupParent | Out-Null
                }
                Copy-Item -Force -LiteralPath $file.FullName -Destination $backup
                $vendorBackups.Add([pscustomobject]@{ Path = $file.FullName; Backup = $backup })
                $text = $text.Replace("`r`n", "`n")
                [System.IO.File]::WriteAllBytes($file.FullName, $latin1.GetBytes($text))
                $normalized++
            }
            if ($normalized -gt 0) {
                Write-Host "Normalized line endings in $normalized vendored source file(s) (will restore after build)."
            }
        }
    }

    if ($SkipHelper) {
        Write-Host '==> [1/2] Skipping Rust thumbnail helper build (using existing embedded assets)'
        $assetsDir = Join-Path $root 'internal\thumbhelper\assets'
        foreach ($assetName in @('manifest.json', 'lfl-thumb-helper-linux-amd64', 'lfl-thumb-helper-linux-arm64')) {
            $assetPath = Join-Path $assetsDir $assetName
            if (-not (Test-Path -LiteralPath $assetPath -PathType Leaf)) {
                throw "Missing embedded helper asset required by -SkipHelper: $assetPath"
            }
            if ((Get-Item -LiteralPath $assetPath).Length -le 0) {
                throw "Embedded helper asset is empty: $assetPath"
            }
        }
    } else {
        Write-Host '==> [1/2] Compiling Rust thumbnail helpers (linux amd64 + arm64, offline)'
        & (Join-Path $root 'helper\build.ps1')
        if ($LASTEXITCODE -ne 0) {
            throw "Rust helper build failed (exit $LASTEXITCODE)"
        }
    }

    Write-Host ''
    if ($SkipInstaller) {
        Write-Host '==> [2/2] Building Windows app and executable with MyGo (installer skipped)'
    } else {
        Write-Host '==> [2/2] Building Windows app, executable and MyGo installer'
    }
    $goArgs = @('tool', 'mygo', 'build')
    if ($Version) {
        $cleanVersion = $Version.Trim().TrimStart('v')
        $goArgs += '-version'
        $goArgs += $cleanVersion
    }
    if ($SkipInstaller) {
        $goArgs += '-skip-installer'
    }
    if ($MyGoArgs) {
        $goArgs += $MyGoArgs
    }
    $goArgs += '.'

    # Inject build commit and UTC timestamp into internal/buildinfo while
    # preserving any caller-supplied MYGO_LDFLAGS.
    $commit = ''
    try {
        $gitOut = (& git -C $root rev-parse --short=7 HEAD 2>$null | Out-String).Trim()
        if ($LASTEXITCODE -eq 0 -and $gitOut -match '^[0-9a-f]+$') {
            $commit = $gitOut
        }
    } catch {}
    $buildDate = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
    $extraLd = "-X linux-file-look/internal/buildinfo.BuildDate=$buildDate"
    if ($commit) {
        $extraLd = "-X linux-file-look/internal/buildinfo.Commit=$commit " + $extraLd
    }
    if ($env:MYGO_LDFLAGS) {
        $env:MYGO_LDFLAGS = "$env:MYGO_LDFLAGS $extraLd"
    } else {
        $env:MYGO_LDFLAGS = $extraLd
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
    $buildRoot = Join-Path $root 'build'
    $exe = Join-Path $outDir 'Linux File Look.exe'
    $installers = @()
    if (-not $SkipInstaller -and (Test-Path -LiteralPath $outDir)) {
        $installers = @(Get-ChildItem -LiteralPath $outDir -File -Filter '*-setup-*.exe' -ErrorAction SilentlyContinue | ForEach-Object FullName)
    }

    $portableZipPath = ''
    if ($PortableZip -and (Test-Path -LiteralPath $exe -PathType Leaf)) {
        $cfgJson = Get-Content -Raw -LiteralPath (Join-Path $root 'mygo.json') | ConvertFrom-Json
        $pkgSlug = if ($cfgJson.slug) { [string]$cfgJson.slug } else { 'linux-file-look' }
        $pkgVersion = if ($Version) { $Version.Trim().TrimStart('v') } else { [string]$cfgJson.version }
        $zipName = "$pkgSlug-$pkgVersion-windows-amd64-portable.zip"
        $portableZipPath = Join-Path $outDir $zipName
        if (Test-Path -LiteralPath $portableZipPath) {
            Remove-Item -LiteralPath $portableZipPath -Force
        }
        $portableItems = @(Get-ChildItem -LiteralPath $outDir -Force | Where-Object {
            if ($_.PSIsContainer) { return $true }
            $n = $_.Name
            if ($n -like '*-setup-*.exe') { return $false }
            if ($n -like '*.tar.gz') { return $false }
            if ($n -like '*.delta') { return $false }
            if ($n -like 'update-*.json') { return $false }
            if ($n -like '*-portable.zip') { return $false }
            if ($n -eq 'install.ps1' -or $n -eq 'SHA256SUMS' -or $n -eq '.mygo-files') { return $false }
            return $true
        })
        $zipStage = Join-Path $workspaceTmp ('portable-' + [guid]::NewGuid().ToString('N'))
        New-Item -ItemType Directory -Force -Path $zipStage | Out-Null
        try {
            foreach ($item in $portableItems) {
                Copy-Item -LiteralPath $item.FullName -Destination (Join-Path $zipStage $item.Name) -Recurse -Force
            }
            Compress-Archive -Path (Join-Path $zipStage '*') -DestinationPath $portableZipPath -CompressionLevel Optimal -Force
        } finally {
            if (Test-Path -LiteralPath $zipStage) {
                Remove-Item -LiteralPath $zipStage -Recurse -Force -ErrorAction SilentlyContinue
            }
        }
        # Append portable zip checksum into build\SHA256SUMS if mygo build generated one.
        $sumsPath = Join-Path $buildRoot 'SHA256SUMS'
        if (Test-Path -LiteralPath $sumsPath -PathType Leaf) {
            $zipHash = (Get-FileHash -Algorithm SHA256 -LiteralPath $portableZipPath).Hash.ToLowerInvariant()
            $existing = @(Get-Content -LiteralPath $sumsPath | Where-Object { $_ -and ($_ -notmatch ('\s' + [regex]::Escape($zipName) + '$')) })
            $existing += "$zipHash  $zipName"
            $sorted = $existing | Sort-Object { ($_ -split '\s+', 2)[1] }
            [System.IO.File]::WriteAllText($sumsPath, (($sorted -join "`n") + "`n"), [System.Text.UTF8Encoding]::new($false))
        }
    }

    $integrityTargets = @($exe) + $installers
    if ($portableZipPath) { $integrityTargets += $portableZipPath }
    Reset-BuildOutputIntegrity -Paths $integrityTargets

    Write-Host ''
    Write-Host "Build complete: $outDir"
    if (Test-Path -LiteralPath $exe) {
        Write-Host "Executable: $exe"
    }
    if (-not $SkipInstaller) {
        foreach ($installer in $installers) {
            Write-Host "Installer:  $installer"
        }
    }
    if ($portableZipPath -and (Test-Path -LiteralPath $portableZipPath)) {
        Write-Host "Portable:   $portableZipPath"
    }
} finally {
    Restore-VendoredLineEndings
}
