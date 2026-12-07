# Fetch and verify the pinned tla2tools.jar used by the containerised TLC gate.
[CmdletBinding()]
param(
    [string]$TLA2ToolsUrl = "https://github.com/tlaplus/tlaplus/releases/download/v1.7.1/tla2tools.jar"
)

$ErrorActionPreference = "Stop"

$TLA2ToolsSha256 = "d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5"

$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
$targetDir = Join-Path $repoRoot "tools/tla"
$target = Join-Path $targetDir "tla2tools.jar"

New-Item -ItemType Directory -Force -Path $targetDir | Out-Null

function Get-Sha256([string]$Path) {
    return (Get-FileHash -Algorithm SHA256 -Path $Path).Hash.ToLowerInvariant()
}

if (Test-Path $target) {
    $current = Get-Sha256 $target
    if ($current -eq $TLA2ToolsSha256) {
        Write-Host "tla2tools.jar already pinned ($TLA2ToolsSha256)"
        exit 0
    }
    Write-Warning "Existing tla2tools.jar has unexpected sha256 $current; re-downloading"
    Remove-Item $target -Force
}

Write-Host "Downloading $TLA2ToolsUrl"
$tmp = "$target.tmp"
Invoke-WebRequest -Uri $TLA2ToolsUrl -OutFile $tmp -UseBasicParsing

$actual = Get-Sha256 $tmp
if ($actual -ne $TLA2ToolsSha256) {
    Remove-Item $tmp -Force
    throw "sha256 mismatch for tla2tools.jar: expected $TLA2ToolsSha256, actual $actual"
}

Move-Item -Force $tmp $target
Write-Host "Pinned $target (sha256 $TLA2ToolsSha256)"
