# One-shot containerised TLC verification gate.
#
#   1. regenerates every .tla/.cfg from contracts/actors and
#      nib/contracts/* - every *_spec.go single-actor model and every
#      *_compose.go cross-actor cluster - and
#      refuses to run when a generated file drifted from the committed
#      proofs.lock.json;
#   1b. compares each actor's generated *.gen.go with its production package in
#      internal/actor/<name>/, internal/actor/gen/<name>/ or
#      nib/actor/gen/<name>/, nib/session/gen/<name>/ or nib/worker/gen/<name>/
#      as well, and records those paths in the ledger so a Go-only change still
#      selects the affected model;
#   2. verifies only the models whose fingerprint changed since the base ref
#      (or all models with -Force / -All), walking the //sofa:compose interaction
#      graph so a MergeActor change also re-verifies the cluster it belongs to.
#
# Usage:
#   ./scripts/verify-tla.ps1                                   # check-lock
#   ./scripts/verify-tla.ps1 -CI -BaseRef origin/main
#   ./scripts/verify-tla.ps1 -UpdateLock                       # stamp the ledger
[CmdletBinding()]
param(
    [string]$BaseRef = "",
    [switch]$All,
    [switch]$Force,
    [switch]$UpdateLock,
    [switch]$CI
)

$ErrorActionPreference = "Stop"

$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
Set-Location $repoRoot

if ($CI) { $UpdateLock = $false }

if (-not (Test-Path "tools/tla/tla2tools.jar")) {
    Write-Host "Pinned TLC jar missing; fetching it now"
    & (Join-Path $PSScriptRoot "fetch-tla2tools.ps1")
}

if (-not (Get-Command podman -ErrorAction SilentlyContinue) -and
    -not (Get-Command docker -ErrorAction SilentlyContinue) -and
    -not (Get-Command java -ErrorAction SilentlyContinue)) {
    throw "none of podman, docker, or java is available on PATH"
}

$specGenArgs = @("--verify", "--tla-out", "verification/tla/generated")
if ($UpdateLock) { $specGenArgs += "--update-lock" } else { $specGenArgs += "--check-lock" }
if ($Force -or $All) { $specGenArgs += "--force" }
if ($BaseRef) { $specGenArgs += @("--base-ref", $BaseRef) }

$specRoots = @("contracts/actors")
if (Test-Path "nib/contracts") {
    $nibDirs = @(Get-ChildItem -Path "nib/contracts" -Directory -ErrorAction SilentlyContinue |
        Where-Object { $_.Name -notlike '.*' -and $_.Name -notlike '_*' -and $_.Name -ne 'testdata' } |
        ForEach-Object { "nib/contracts/" + $_.Name })
    $specRoots += $nibDirs
}
$collectSortedRel = {
    param([string[]]$roots, [string]$filter)
    $paths = New-Object System.Collections.Generic.List[string]
    foreach ($r in $roots) {
        foreach ($item in @(Get-ChildItem -Path $r -File -Filter $filter -ErrorAction SilentlyContinue)) {
            $paths.Add($item.FullName.Substring($repoRoot.Length + 1).Replace('\', '/'))
        }
    }
    $paths.Sort([System.StringComparer]::Ordinal)
    return ,$paths.ToArray()
}
$specs = & $collectSortedRel $specRoots "*_spec.go"
$composes = & $collectSortedRel $specRoots "*_compose.go"
if ($specs.Count -eq 0 -and $composes.Count -eq 0) {
    Write-Host "No actor specs under contracts/actors or nib/contracts/* yet; skipping model generation"
} else {
    # One invocation carries every actor and cluster: proofs.lock.json is a single
    # shared ledger, so a per-file loop would report every other record as stale
    # and fail as soon as a second model exists.
    $specArgs = @()
    foreach ($spec in $specs) {
        $specArgs += @("--spec", $spec)
    }
    foreach ($compose in $composes) {
        $specArgs += @("--compose", $compose)
    }
    Write-Host ("Running: go run ./cmd/sofa-spec-gen " + ($specArgs -join " ") + " " + ($specGenArgs -join " "))
    & go run ./cmd/sofa-spec-gen @specArgs @specGenArgs
    if ($LASTEXITCODE -ne 0) {
        throw "sofa-spec-gen failed with exit code $LASTEXITCODE"
    }
}

Write-Host "Running the containerised formal test suite"
$prevForce = $env:SOFA_TLA_FORCE
try {
    if ($Force -or $All) { $env:SOFA_TLA_FORCE = "1" }
    & go test -tags formal ./internal/specgen/... -run TestFormal -count=1 -v -timeout 180m
    if ($LASTEXITCODE -ne 0) { throw "formal TLC tests failed with exit code $LASTEXITCODE" }
    & go test -tags formal ./nib/specgen/... -run TestFormal -count=1 -v -timeout 180m
    if ($LASTEXITCODE -ne 0) { throw "nib formal TLC tests failed with exit code $LASTEXITCODE" }
    & go test -tags formal ./verification/tla/... -run TestFormal -count=1 -v -timeout 180m
    if ($LASTEXITCODE -ne 0) { throw "verification/tla formal TLC tests failed with exit code $LASTEXITCODE" }
} finally {
    if ($null -eq $prevForce) { Remove-Item Env:SOFA_TLA_FORCE -ErrorAction SilentlyContinue }
    else { $env:SOFA_TLA_FORCE = $prevForce }
}
