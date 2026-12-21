[CmdletBinding()]
param(
    [Parameter(ValueFromRemainingArguments = $true)]
    [string[]]$CargoArgs
)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'scripts\rust-env.ps1')
Initialize-HelperRustEnv -HelperDir $PSScriptRoot

Push-Location $PSScriptRoot
try {
    if (-not $CargoArgs -or $CargoArgs.Count -eq 0) {
        & cargo test --offline
    } else {
        & cargo test --offline @CargoArgs
    }
    exit $LASTEXITCODE
} finally {
    Pop-Location
}

