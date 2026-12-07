# One-shot containerised TLC verification gate.
#
#   1. regenerates every .tla/.cfg from contracts/actors and refuses to run when
#      a generated file drifted from the committed proofs.lock.json;
#   1b. compares each actor's generated *.gen.go with its production package in
#      internal/actor/<name>/ as well, and records those paths in the ledger so a
#      Go-only change still selects the affected model;
#   2. verifies only the models whose fingerprint changed since the base ref
#      (or all models with -All / -Force).
[CmdletBinding()]
param(
    [string]$BaseRef = "",
    [switch]$All,
    [switch]$Force,
    [switch]$UpdateLock
)

$ErrorActionPreference = "Stop"

$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
Set-Location $repoRoot

if (-not (Test-Path "tools/tla/tla2tools.jar")) {
    Write-Host "Pinned TLC jar missing; fetching it now"
    & (Join-Path $PSScriptRoot "fetch-tla2tools.ps1")
}

if (-not (Get-Command podman -ErrorAction SilentlyContinue) -and
    -not (Get-Command docker -ErrorAction SilentlyContinue)) {
    throw "neither podman nor docker is available on PATH"
}

$specGenArgs = @("--verify", "--tla-out", "verification/tla/generated")
if ($UpdateLock) { $specGenArgs += "--update-lock" } else { $specGenArgs += "--check-lock" }
if ($Force -or $All) { $specGenArgs += "--force" }
if ($BaseRef) { $specGenArgs += @("--base-ref", $BaseRef) }

$specs = @(Get-ChildItem -Path "contracts/actors" -Filter "*_spec.go" -ErrorAction SilentlyContinue)
if ($specs.Count -eq 0) {
    Write-Host "No actor specs under contracts/actors yet; skipping model generation"
} else {
    # One invocation carries every actor: proofs.lock.json is a single shared
    # ledger, so a per-actor loop would report every other actor's record as stale
    # and fail as soon as a second model exists.
    $specArgs = @()
    foreach ($spec in $specs) {
        $specPath = $spec.FullName.Substring($repoRoot.Length + 1).Replace('\', '/')
        $specArgs += @("--spec", $specPath)
    }
    Write-Host ("Running: go run ./cmd/sofa-spec-gen " + ($specArgs -join " ") + " " + ($specGenArgs -join " "))
    & go run ./cmd/sofa-spec-gen @specArgs @specGenArgs
    if ($LASTEXITCODE -ne 0) {
        throw "sofa-spec-gen failed with exit code $LASTEXITCODE"
    }
}

Write-Host "Running the containerised formal test suite"
& go test -tags formal ./internal/specgen/... -run TestFormal -count=1 -v
if ($LASTEXITCODE -ne 0) {
    throw "formal TLC tests failed with exit code $LASTEXITCODE"
}
