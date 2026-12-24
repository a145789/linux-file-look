[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)][string]$Version,
    [switch]$DryRun,
    [switch]$Push,
    [switch]$SkipTests
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$cleanVersion = $Version.Trim().TrimStart('v')
if ($cleanVersion -notmatch '^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$') {
    throw "Invalid SemVer version: '$Version'"
}
$tag = "v$cleanVersion"

Push-Location $root
try {
    $branch = (& git rev-parse --abbrev-ref HEAD | Out-String).Trim()
    if ($branch -ne 'main') {
        throw "Release must be run from 'main' branch (current: '$branch')"
    }
    $dirty = (& git status --porcelain | Out-String).Trim()
    if ($dirty) {
        throw "Working tree is not clean. Commit or stash changes first:`n$dirty"
    }
    $existingTag = (& git tag -l $tag | Out-String).Trim()
    if ($existingTag) {
        throw "Git tag '$tag' already exists."
    }

    $cfgPath = Join-Path $root 'mygo.json'
    $cfgRaw = Get-Content -Raw -LiteralPath $cfgPath
    $cfgObj = $cfgRaw | ConvertFrom-Json
    $oldVersion = [string]$cfgObj.version
    $repoSlug = if ($cfgObj.updates -and $cfgObj.updates.github) { [string]$cfgObj.updates.github } else { 'a145789/linux-file-look' }

    # Prepare updated CHANGELOG.md (promote [Unreleased] if target section doesn't exist yet).
    $changelogPath = Join-Path $root 'CHANGELOG.md'
    $changelogRaw = (Get-Content -Raw -LiteralPath $changelogPath) -replace "`r`n", "`n"
    $hasVersionSection = $changelogRaw -match "(?m)^## \[?v?$([regex]::Escape($cleanVersion))\]?(\s|$)"
    $updatedChangelog = $changelogRaw
    if (-not $hasVersionSection) {
        $today = (Get-Date).ToUniversalTime().ToString('yyyy-MM-dd')
        if ($changelogRaw -notmatch '(?m)^## \[Unreleased\]\s*$') {
            throw "CHANGELOG.md has no '## [$cleanVersion]' section and no '## [Unreleased]' section to promote."
        }
        $updatedChangelog = [regex]::Replace(
            $changelogRaw,
            '(?m)^## \[Unreleased\]\s*$',
            "## [Unreleased]`n`n## [$cleanVersion] - $today",
            1
        )
        $compareBlock = "[Unreleased]: https://github.com/$repoSlug/compare/$tag...HEAD`n[$cleanVersion]: https://github.com/$repoSlug/compare/v$oldVersion...$tag"
        if ($updatedChangelog -match '(?m)^\[Unreleased\]:\s+https?://.*$') {
            $updatedChangelog = [regex]::Replace($updatedChangelog, '(?m)^\[Unreleased\]:\s+https?://.*$', $compareBlock, 1)
        }
    }

    if ($DryRun) {
        Write-Host "[DryRun] Would bump mygo.json: $oldVersion -> $cleanVersion"
        if ($hasVersionSection) {
            Write-Host "[DryRun] CHANGELOG.md already has section for $cleanVersion"
        } else {
            Write-Host "[DryRun] Would promote [Unreleased] to [$cleanVersion] in CHANGELOG.md"
        }
        Write-Host "[DryRun] Would commit 'chore(release): $tag' and create annotated tag '$tag'"
        if ($Push) {
            Write-Host "[DryRun] Would push 'main' and '$tag' to origin"
        }
        return
    }

    # Update mygo.json preserving clean formatting.
    $updatedCfg = [regex]::Replace(
        ($cfgRaw -replace "`r`n", "`n"),
        '("version"\s*:\s*)"[^"]*"',
        "`${1}`"$cleanVersion`"",
        1
    )
    [System.IO.File]::WriteAllText($cfgPath, $updatedCfg, [System.Text.UTF8Encoding]::new($false))
    if (-not $hasVersionSection) {
        [System.IO.File]::WriteAllText($changelogPath, $updatedChangelog, [System.Text.UTF8Encoding]::new($false))
    }

    # Validate changelog notes exist and are non-empty.
    & (Join-Path $PSScriptRoot 'extract-changelog.ps1') -Version $cleanVersion -ChangelogPath $changelogPath | Out-Null

    if (-not $SkipTests) {
        if (-not $env:GOTOOLCHAIN) { $env:GOTOOLCHAIN = 'go1.27.3' }
        Write-Host '==> Running pre-release tests and vets'
        & go test -count=1 ./... -timeout 240s
        if ($LASTEXITCODE -ne 0) { throw "go test failed (exit $LASTEXITCODE)" }
        & go vet ./...
        if ($LASTEXITCODE -ne 0) { throw "go vet failed (exit $LASTEXITCODE)" }
        & go tool mygo vet ./...
        if ($LASTEXITCODE -ne 0) { throw "mygo vet failed (exit $LASTEXITCODE)" }
        & (Join-Path $root 'helper\test.ps1')
        if ($LASTEXITCODE -ne 0) { throw "helper tests failed (exit $LASTEXITCODE)" }
    }

    & git add mygo.json CHANGELOG.md
    & git commit -m "chore(release): $tag"
    if ($LASTEXITCODE -ne 0) { throw "git commit failed" }
    & git tag -a $tag -m "Release $tag"
    if ($LASTEXITCODE -ne 0) { throw "git tag failed" }

    Write-Host "Prepared release commit and tag: $tag"
    if ($Push) {
        & git push origin main
        if ($LASTEXITCODE -ne 0) { throw "git push origin main failed" }
        & git push origin $tag
        if ($LASTEXITCODE -ne 0) { throw "git push origin $tag failed" }
        Write-Host "Pushed main and $tag. Release workflow will run on GitHub Actions."
    } else {
        Write-Host "Run 'git push origin main && git push origin $tag' to trigger GitHub Actions release."
    }
} finally {
    Pop-Location
}
