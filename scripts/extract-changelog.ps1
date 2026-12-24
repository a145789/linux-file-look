[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)][string]$Version,
    [string]$ChangelogPath = (Join-Path (Split-Path $PSScriptRoot -Parent) 'CHANGELOG.md'),
    [string]$OutFile
)

$ErrorActionPreference = 'Stop'
$cleanVersion = $Version.Trim().TrimStart('v')
if (-not (Test-Path -LiteralPath $ChangelogPath -PathType Leaf)) {
    throw "Changelog not found: $ChangelogPath"
}

$raw = (Get-Content -Raw -LiteralPath $ChangelogPath) -replace "`r`n", "`n"
$lines = $raw -split "`n"
$inFence = $false
$fenceChar = ''
$fenceLen = 0
$capturing = $false
$collected = [System.Collections.Generic.List[string]]::new()

foreach ($line in $lines) {
    $trimmedLeft = $line.TrimStart(' ')
    $leadingSpaces = $line.Length - $trimmedLeft.Length
    if ($leadingSpaces -le 3 -and $trimmedLeft.Length -ge 3 -and ($trimmedLeft[0] -eq '`' -or $trimmedLeft[0] -eq '~')) {
        $ch = $trimmedLeft[0]
        $count = 0
        while ($count -lt $trimmedLeft.Length -and $trimmedLeft[$count] -eq $ch) { $count++ }
        $tail = $trimmedLeft.Substring($count)
        if ($inFence) {
            if ($ch -eq $fenceChar -and $count -ge $fenceLen -and [string]::IsNullOrWhiteSpace($tail)) {
                $inFence = $false
            }
        } elseif ($count -ge 3 -and ($ch -ne '`' -or -not $tail.Contains('`'))) {
            $inFence = $true
            $fenceChar = $ch
            $fenceLen = $count
        }
    }

    if (-not $inFence -and $line.StartsWith('## ')) {
        if ($capturing) {
            break
        }
        $afterHeading = $line.Substring(3).Trim()
        if ($afterHeading -match '^\[?v?([^\s\]\(]+)') {
            $headingVer = $Matches[1]
            if ($headingVer -eq $cleanVersion) {
                $capturing = $true
                continue
            }
        }
    }

    if ($capturing) {
        $collected.Add($line)
    }
}

if (-not $capturing) {
    throw "Version '$cleanVersion' not found in $ChangelogPath (expected a '## [$cleanVersion]' or '## $cleanVersion' section)."
}

# Drop leading/trailing blank lines and trailing link-reference definitions.
while ($collected.Count -gt 0 -and [string]::IsNullOrWhiteSpace($collected[0])) {
    $collected.RemoveAt(0)
}
while ($collected.Count -gt 0 -and (
    [string]::IsNullOrWhiteSpace($collected[$collected.Count - 1]) -or
    $collected[$collected.Count - 1] -match '^\[[^\]]+\]:\s+https?://'
)) {
    $collected.RemoveAt($collected.Count - 1)
}

$notes = ($collected -join "`n").Trim()
if ([string]::IsNullOrWhiteSpace($notes)) {
    throw "Changelog section for '$cleanVersion' is empty in $ChangelogPath."
}

if ($OutFile) {
    $outFull = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutFile)
    $parent = Split-Path -Parent $outFull
    if ($parent -and -not (Test-Path -LiteralPath $parent)) {
        New-Item -ItemType Directory -Force -Path $parent | Out-Null
    }
    [System.IO.File]::WriteAllText($outFull, $notes + "`n", [System.Text.UTF8Encoding]::new($false))
} else {
    [Console]::Out.Write($notes + "`n")
}
