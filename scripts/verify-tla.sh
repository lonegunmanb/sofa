#!/usr/bin/env bash
# One-shot containerised TLC verification gate.
#
# Run it as `bash scripts/verify-tla.sh` (or `./scripts/verify-tla.sh` when the
# executable bit is present). Every internal invocation goes through `bash`, so
# the gate works even when the checkout does not preserve file modes.
#
#   1. regenerates every <Module>.tla/.cfg from contracts/actors and, in CI mode,
#      refuses to run when a workspace artifact drifted from the committed
#      proofs.lock.json (a hand-edited generated file must not escape TLC);
#   1b. compares each actor's generated *.gen.go with its production package in
#      internal/actor/<name>/ as well, and records those paths in the ledger so a
#      Go-only change still selects the affected model;
#   2. verifies only the models whose fingerprint changed since the base ref
#      (or all models with FORCE=1), then runs the //go:build formal negative
#      controls against the real containerised tlc2.TLC.
#
# Environment knobs:
#   FORCE=1         re-verify every model regardless of the ledger
#   BASE_REF=<ref>  diff against <ref> (for example origin/main) for CI
#   UPDATE_LOCK=1   stamp a fresh proofs.lock.json after a passing run
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${repo_root}"

if [ ! -f "tools/tla/tla2tools.jar" ]; then
  echo "Pinned TLC jar missing; fetching it now" >&2
  # Invoke through bash so the gate never depends on the helper's executable bit.
  bash "${repo_root}/scripts/fetch-tla2tools.sh"
fi

if ! command -v podman >/dev/null 2>&1 && ! command -v docker >/dev/null 2>&1; then
  echo "ERROR: neither podman nor docker is available on PATH" >&2
  exit 1
fi

args=(--verify --tla-out verification/tla/generated)
if [ "${UPDATE_LOCK:-0}" = "1" ]; then
  args+=(--update-lock)
else
  args+=(--check-lock)
fi
if [ "${FORCE:-0}" = "1" ]; then
  args+=(--force)
fi
if [ -n "${BASE_REF:-}" ]; then
  args+=(--base-ref "${BASE_REF}")
fi

shopt -s nullglob
specs=(contracts/actors/*_spec.go)
if [ ${#specs[@]} -eq 0 ]; then
  echo "No actor specs under contracts/actors yet; skipping model generation" >&2
else
  # One invocation carries every actor: proofs.lock.json is a single shared
  # ledger, so a per-actor loop would report every other actor's record as stale
  # and fail as soon as a second model exists.
  spec_args=()
  for spec in "${specs[@]}"; do
    spec_args+=(--spec "${spec}")
  done
  echo "Running: go run ./cmd/sofa-spec-gen ${spec_args[*]} ${args[*]}"
  go run ./cmd/sofa-spec-gen "${spec_args[@]}" "${args[@]}"
fi

echo "Running the containerised formal test suite"
go test -tags formal ./internal/specgen/... -run TestFormal -count=1 -v
