# Shared offline Rust environment discovery for helper build/test scripts.
# Dot-source this file from build.ps1 or test.ps1.

function Initialize-HelperRustEnv {
    param(
        [string]$HelperDir = (Split-Path $PSScriptRoot -Parent)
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
        $selected = $null
        foreach ($entry in $entries) {
            if ($entry.Name -like '1.98.1-*') { $selected = $entry.Name; break }
        }
        if (-not $selected) {
            foreach ($entry in $entries) {
                $exe = Join-Path $entry.FullName 'bin\rustc.exe'
                if (-not (Test-Path -LiteralPath $exe)) {
                    $exe = Join-Path $entry.FullName 'bin/rustc'
                }
                if (Test-Path -LiteralPath $exe) {
                    $version = (& $exe --version 2>$null)
                    if ($LASTEXITCODE -eq 0 -and $version -match '^rustc 1\.98\.1\s') {
                        $selected = $entry.Name
                        break
                    }
                }
            }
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
