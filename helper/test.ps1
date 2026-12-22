[CmdletBinding()]
param(
    [Parameter(ValueFromRemainingArguments = $true)]
    [string[]]$CargoArgs
)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'scripts\rust-env.ps1')
Initialize-HelperRustEnv -HelperDir $PSScriptRoot

# Keep temporary test files inside the checkout so a locked-down system TEMP
# directory does not make the Rust tests fail spuriously on Windows.
$workspaceTmp = Join-Path (Split-Path $PSScriptRoot -Parent) '.gotmp'
New-Item -ItemType Directory -Force -Path $workspaceTmp | Out-Null
$env:TEMP = $workspaceTmp
$env:TMP = $workspaceTmp

Push-Location $PSScriptRoot
try {
    if (-not $CargoArgs -or $CargoArgs.Count -eq 0) {
        & cargo test --offline --locked
    } else {
        & cargo test --offline --locked @CargoArgs
    }
    exit $LASTEXITCODE
} finally {
    Pop-Location
}
