[CmdletBinding()]
param(
    [string]$OutDir = (Join-Path (Split-Path $PSScriptRoot -Parent) 'internal\thumbhelper\assets')
)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'scripts\rust-env.ps1')
Initialize-HelperRustEnv -HelperDir $PSScriptRoot -RequireMuslTargets

$helperDir = (Resolve-Path -LiteralPath $PSScriptRoot).Path
$worktreeRoot = Split-Path -Parent $helperDir
$rustLld = Get-HelperRustLld

$rustFlags = @()
if ($rustLld) {
    # The Windows rustup toolchain ships rust-lld.exe with the musl self-contained
    # CRT/libc archives; rustc invokes it as `rust-lld -flavor gnu`.
    $rustFlags += '-C'
    $rustFlags += "linker=$rustLld"
} else {
    Write-Warning 'rust-lld was not found in the selected toolchain; using the default linker'
}
# Emit a static non-PIE executable so there is no PT_INTERP and no PT_DYNAMIC.
$rustFlags += '-C'
$rustFlags += 'relocation-model=static'
# Keep file paths inside panics/symbols independent of checkout and profile paths.
$rustFlags += "--remap-path-prefix=$helperDir=/build/helper"
$rustFlags += "--remap-path-prefix=$worktreeRoot=/build/worktree"
$cargoHome = $env:CARGO_HOME
if (-not $cargoHome) {
    if ($env:USERPROFILE) {
        $cargoHome = Join-Path $env:USERPROFILE '.cargo'
    } elseif ($env:HOME) {
        $cargoHome = Join-Path $env:HOME '.cargo'
    }
}
if ($cargoHome) {
    $registrySrc = Join-Path $cargoHome 'registry\src'
    $rustFlags += "--remap-path-prefix=$registrySrc=/cargo/registry/src"
}
# Cargo ignores RUSTFLAGS when CARGO_ENCODED_RUSTFLAGS is present. Use the
# encoded form (0x1f-separated arguments) so paths containing spaces stay
# intact and an inherited CARGO_ENCODED_RUSTFLAGS cannot silently disable
# the remap/linker flags.
$env:CARGO_ENCODED_RUSTFLAGS = ($rustFlags -join [char]0x1f)
Remove-Item Env:RUSTFLAGS -ErrorAction SilentlyContinue

$libSource = Get-Content -Raw -LiteralPath (Join-Path $helperDir 'src\lib.rs')
$versionMatch = [regex]::Match($libSource, 'HELPER_VERSION:\s*&str\s*=\s*"([^"]+)"')
$buildMatch = [regex]::Match($libSource, 'BUILD_ID:\s*&str\s*=\s*"([^"]+)"')
if (-not $versionMatch.Success -or -not $buildMatch.Success) {
    throw 'Could not read HELPER_VERSION / BUILD_ID from src/lib.rs'
}
$version = $versionMatch.Groups[1].Value
$buildId = $buildMatch.Groups[1].Value

function Assert-HelperStaticElf {
    param(
        [Parameter(Mandatory = $true)][string]$Path,
        [Parameter(Mandatory = $true)][int]$ExpectedMachine
    )
    $bytes = [System.IO.File]::ReadAllBytes($Path)
    if ($bytes.Length -lt 64) { throw "$Path is too small to be ELF64" }
    if ($bytes[0] -ne 0x7F -or $bytes[1] -ne 0x45 -or $bytes[2] -ne 0x4C -or $bytes[3] -ne 0x46) {
        throw "$Path has no ELF magic"
    }
    if ($bytes[4] -ne 2 -or $bytes[5] -ne 1) { throw "$Path is not little-endian ELF64" }
    $type = [BitConverter]::ToUInt16($bytes, 16)
    $machine = [BitConverter]::ToUInt16($bytes, 18)
    if ($type -ne 2 -and $type -ne 3) { throw "$Path has unexpected ELF type $type" }
    if ($machine -ne $ExpectedMachine) {
        throw "$Path has ELF machine $machine, expected $ExpectedMachine"
    }
    $phoff = [BitConverter]::ToUInt64($bytes, 32)
    $phentsize = [BitConverter]::ToUInt16($bytes, 54)
    $phnum = [BitConverter]::ToUInt16($bytes, 56)
    if ($phnum -eq 0) { throw "$Path has no program headers" }
    if ($phnum -eq 0xffff) { throw "$Path uses PN_XNUM extended program header numbering" }
    if ($phentsize -lt 56) { throw "$Path has invalid program header entry size $phentsize" }
    $fileLen = [uint64]$bytes.Length
    if ($phoff -gt $fileLen) { throw "$Path has program header offset past end of file" }
    $tableBytes = [uint64]$phentsize * [uint64]$phnum
    if ($tableBytes -gt ($fileLen - $phoff)) {
        throw "$Path has invalid program header table"
    }
    $hasInterp = $false
    $hasDynamic = $false
    $hasLoad = $false
    for ($i = 0; $i -lt $phnum; $i++) {
        $off = [int]($phoff + ([uint64]$i * [uint64]$phentsize))
        $pType = [BitConverter]::ToUInt32($bytes, $off)
        if ($pType -eq 1) { $hasLoad = $true } # PT_LOAD
        if ($pType -eq 3) { $hasInterp = $true } # PT_INTERP
        if ($pType -eq 2) { # PT_DYNAMIC: must not be present in a static non-PIE executable
            $hasDynamic = $true
            $dynOff = [BitConverter]::ToUInt64($bytes, $off + 8)
            $dynSize = [BitConverter]::ToUInt64($bytes, $off + 32)
            if ($dynOff -gt $fileLen -or $dynSize -gt ($fileLen - $dynOff)) {
                throw "$Path has invalid PT_DYNAMIC"
            }
            $j = [uint64]0
            while ($j + 16 -le $dynSize) {
                $tag = [BitConverter]::ToUInt64($bytes, [int]($dynOff + $j))
                if ($tag -eq 0) { break }
                if ($tag -eq 1) { throw "$Path has DT_NEEDED entries (not statically linked)" }
                $j += 16
            }
        }
    }
    if (-not $hasLoad) { throw "$Path has no PT_LOAD segment" }
    if ($hasInterp) { throw "$Path has PT_INTERP (dynamic executable)" }
    if ($hasDynamic) { throw "$Path has PT_DYNAMIC (not a static non-PIE executable)" }
    return [ordered]@{
        class = 64
        endian = 'little'
        type = $type
        machine = $machine
        static = $true
    }
}

function Get-Sha256Hex {
    param([Parameter(Mandatory = $true)][string]$Path)
    $sha = [System.Security.Cryptography.SHA256]::Create()
    try {
        $stream = [System.IO.File]::OpenRead($Path)
        try {
            return (($sha.ComputeHash($stream) | ForEach-Object { $_.ToString('x2') }) -join '')
        } finally {
            $stream.Dispose()
        }
    } finally {
        $sha.Dispose()
    }
}

$targets = [ordered]@{
    amd64 = @{
        rust = 'x86_64-unknown-linux-musl'
        file = 'lfl-thumb-helper-linux-amd64'
        machine = 62
    }
    arm64 = @{
        rust = 'aarch64-unknown-linux-musl'
        file = 'lfl-thumb-helper-linux-arm64'
        machine = 183
    }
}

Push-Location $helperDir
try {
    foreach ($name in @('amd64', 'arm64')) {
        $target = $targets[$name]
        Write-Host "==> cargo build --locked --offline --release --target $($target.rust)"
        & cargo build --locked --offline --release --target $target.rust
        if ($LASTEXITCODE -ne 0) { throw "cargo build failed for $($target.rust)" }
    }
} finally {
    Pop-Location
}

$outFull = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutDir)
New-Item -ItemType Directory -Force -Path $outFull | Out-Null
if ($env:CARGO_TARGET_DIR) {
    $targetRoot = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($env:CARGO_TARGET_DIR)
} else {
    $targetRoot = Join-Path $helperDir 'target'
}
foreach ($name in @('amd64', 'arm64')) {
    $target = $targets[$name]
    $source = Join-Path $targetRoot "$($target.rust)\release\lfl-thumb-helper"
    if (-not (Test-Path -LiteralPath $source)) { throw "missing built binary $source" }
    $target.elf = Assert-HelperStaticElf -Path $source -ExpectedMachine $target.machine
    $dest = Join-Path $outFull $target.file
    Copy-Item -Force -LiteralPath $source -Destination $dest
    $hash = Get-Sha256Hex -Path $dest
    $target.sha256 = $hash
    $target.size = (Get-Item -LiteralPath $dest).Length
    $target.path = $dest
}

$manifestObject = [ordered]@{
    schema       = 1
    version      = $version
    build_id     = $buildId
    protocol     = 1
    capabilities = @('jpeg', 'png', 'cache', 'cancel', 'image_preview', 'probe_read', 'stream_read', 'list_dir', 'video_probe')
    targets      = [ordered]@{
        amd64 = [ordered]@{
            file   = $targets.amd64.file
            sha256 = $targets.amd64.sha256
            size   = [int64]$targets.amd64.size
        }
        arm64 = [ordered]@{
            file   = $targets.arm64.file
            sha256 = $targets.arm64.sha256
            size   = [int64]$targets.arm64.size
        }
    }
}
$manifest = ($manifestObject | ConvertTo-Json -Depth 8)
$manifest = ($manifest -replace "`r`n", "`n") + "`n"
$manifestPath = Join-Path $outFull 'manifest.json'
[System.IO.File]::WriteAllText($manifestPath, $manifest, [System.Text.UTF8Encoding]::new($false))

Write-Host ''
Write-Host "Output directory: $outFull"
Write-Host "version=$version build_id=$buildId protocol=1 capabilities=jpeg,png,cache,cancel,image_preview,probe_read,stream_read,list_dir,video_probe"
foreach ($name in @('amd64', 'arm64')) {
    $target = $targets[$name]
    Write-Host ("{0}: {1} bytes sha256={2} static=ELF64/{3}" -f $name, $target.size, $target.sha256, $target.elf.type)
}
Write-Host "manifest: $manifestPath"
