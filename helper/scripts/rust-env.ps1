# Shared offline Rust environment discovery for helper build/test scripts.
# Dot-source this file from build.ps1 or test.ps1.

function Initialize-HelperRustEnv {
    param(
        [string]$HelperDir = (Split-Path $PSScriptRoot -Parent),
        [switch]$RequireMuslTargets
    )

    $ErrorActionPreference = 'Stop'
    $env:CARGO_NET_OFFLINE = 'true'
    $env:CARGO_INCREMENTAL = '0'
    $env:SOURCE_DATE_EPOCH = '0'

    # rust-toolchain.toml pins channel 1.98.1. On a host where rustup installed
    # that compiler under the channel name "stable" instead of "1.98.1", the
    # channel file alone would make rustup attempt a network sync. Select an
    # installed toolchain whose rustc is exactly 1.98.1 and expose it through
    # RUSTUP_TOOLCHAIN for this process only.
    if (-not $env:RUSTUP_TOOLCHAIN) {
        $rustupHome = $env:RUSTUP_HOME
        if (-not $rustupHome) {
            if ($env:USERPROFILE) {
                $rustupHome = Join-Path $env:USERPROFILE '.rustup'
            } elseif ($env:HOME) {
                $rustupHome = Join-Path $env:HOME '.rustup'
            }
        }
        $entries = @()
        if ($rustupHome) {
            $toolchainsDir = Join-Path $rustupHome 'toolchains'
        }
        if ($rustupHome -and (Test-Path -LiteralPath $toolchainsDir)) {
            $entries = Get-ChildItem -LiteralPath $toolchainsDir -Directory
        }
        $candidates = @()
        foreach ($entry in $entries) {
            $exe = Join-Path $entry.FullName 'bin\rustc.exe'
            if (-not (Test-Path -LiteralPath $exe)) {
                $exe = Join-Path $entry.FullName 'bin/rustc'
            }
            if (-not (Test-Path -LiteralPath $exe)) { continue }
            $version = (& $exe --version 2>$null)
            if ($LASTEXITCODE -ne 0 -or $version -notmatch '^rustc 1\.98\.1\s') { continue }
            $rustlib = Join-Path $entry.FullName 'lib\rustlib'
            $hasMuslTargets = (Test-Path -LiteralPath (Join-Path $rustlib 'x86_64-unknown-linux-musl')) -and
                (Test-Path -LiteralPath (Join-Path $rustlib 'aarch64-unknown-linux-musl'))
            if ($RequireMuslTargets -and -not $hasMuslTargets) { continue }
            $candidates += [pscustomobject]@{
                Name       = $entry.Name
                HasTargets = $hasMuslTargets
                Named      = $entry.Name -like '1.98.1-*'
            }
        }
        # Prefer a 1.98.1-named toolchain, but only among toolchains that can
        # actually build both Linux musl helper targets. Hosts often keep the
        # compiler under "stable" with the musl targets installed there.
        $selected = ($candidates | Where-Object { $_.Named -and $_.HasTargets } | Select-Object -First 1).Name
        if (-not $selected) {
            $selected = ($candidates | Where-Object { $_.HasTargets } | Select-Object -First 1).Name
        }
        if (-not $selected) {
            $selected = ($candidates | Where-Object { $_.Named } | Select-Object -First 1).Name
        }
        if (-not $selected) {
            $selected = ($candidates | Select-Object -First 1).Name
        }
        if (-not $selected -and $RequireMuslTargets) {
            throw 'Rust 1.98.1 with x86_64-unknown-linux-musl and aarch64-unknown-linux-musl targets is required (install both with rustup target add).'
        }
        if ($selected) {
            $env:RUSTUP_TOOLCHAIN = $selected
        }
    }

    $rustc = Get-Command rustc -ErrorAction SilentlyContinue
    if (-not $rustc) { throw 'rustc was not found on PATH' }
    $actual = (& rustc --version)
    if ($LASTEXITCODE -ne 0 -or $actual -notmatch '^rustc 1\.98\.1\s') {
        throw "Exact Rust 1.98.1 is required, got: $actual"
    }
    if ($RequireMuslTargets) {
        # A caller-provided RUSTUP_TOOLCHAIN must pass the same target check as
        # an auto-discovered toolchain; otherwise a host toolchain without the
        # musl targets bypasses -RequireMuslTargets and fails late in cargo.
        $sysroot = (& rustc --print sysroot 2>$null)
        if ($LASTEXITCODE -ne 0 -or -not $sysroot) {
            throw 'rustc --print sysroot failed for the selected toolchain'
        }
        $sysroot = ([string]$sysroot).Trim()
        $missingTargets = @()
        foreach ($target in @('x86_64-unknown-linux-musl', 'aarch64-unknown-linux-musl')) {
            $targetDir = Join-Path $sysroot (Join-Path 'lib\rustlib' $target)
            if (-not (Test-Path -LiteralPath $targetDir)) {
                $missingTargets += $target
            }
        }
        if ($missingTargets.Count -gt 0) {
            $toolchainName = if ($env:RUSTUP_TOOLCHAIN) { $env:RUSTUP_TOOLCHAIN } else { 'selected toolchain' }
            throw ("Rust toolchain '{0}' is missing musl targets: {1} (install with rustup target add)." -f $toolchainName, ($missingTargets -join ', '))
        }
    }
    Push-Location $HelperDir
    try {
        & cargo --version | Out-Null
        if ($LASTEXITCODE -ne 0) { throw 'cargo --version failed' }
    } finally {
        Pop-Location
    }
}

function Get-HelperRustLld {
    $sysroot = (& rustc --print sysroot).Trim()
    $versionInfo = (& rustc -vV)
    $hostLine = $versionInfo | Where-Object { $_ -like 'host:*' } | Select-Object -First 1
    if (-not $hostLine) { return $null }
    $hostTriple = $hostLine.Substring(5).Trim()
    $binDir = Join-Path $sysroot "lib\rustlib\$hostTriple\bin"
    foreach ($name in @('rust-lld.exe', 'rust-lld')) {
        $candidate = Join-Path $binDir $name
        if (Test-Path -LiteralPath $candidate) { return $candidate }
    }
    return $null
}
