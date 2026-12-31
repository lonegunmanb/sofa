#!/usr/bin/env bash
# One-shot TLC verification gate. It uses podman or docker when available and
# otherwise falls back to a direct host java launcher.
#
# Run it as `bash scripts/verify-tla.sh` (or `./scripts/verify-tla.sh` when the
# executable bit is present). Every internal invocation goes through `bash`, so
# the gate works even when the checkout does not preserve file modes.
#
#   1. regenerates every <Module>.tla/.cfg from contracts/actors and
#      nib/contracts/* — every *_spec.go single-actor model *and* every
#      *_compose.go cross-actor cluster —
#      and, in the default (CI) mode, refuses to run when a workspace artifact
#      drifted from the committed proofs.lock.json (a hand-edited generated file
#      must not escape TLC);
#   1b. compares each actor's generated *.gen.go with its production package in
#      internal/actor/<name>/, internal/actor/gen/<name>/ or
#      nib/actor/gen/<name>/, nib/session/gen/<name>/ or nib/worker/gen/<name>/
#      as well, and records those paths in the ledger so a Go-only change still
#      selects the affected model;
#   2. verifies only the models whose fingerprint changed since the base ref
#      (or all models with --force), walking the //sofa:compose interaction graph
#      so a MergeActor change also re-verifies the cluster it participates in,
#      then runs the //go:build formal negative controls against the real
#      tlc2.TLC;
#   3. always checks the hand-written WorkerRunner, RunPendingGitOp, and MergeRework models,
#      including witnesses and negative controls. These models are outside
#      the generated proof lock.
#
# Usage:
#   bash scripts/verify-tla.sh                       # check-lock, incremental
#   bash scripts/verify-tla.sh --ci --base-ref origin/main
#   bash scripts/verify-tla.sh --update-lock         # stamp proofs.lock.json
#   bash scripts/verify-tla.sh --force               # re-verify every model
#
# Flags may also be supplied through the FORCE=1 / BASE_REF=<ref> /
# UPDATE_LOCK=1 environment knobs used by earlier slices.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${repo_root}"

update_lock="${UPDATE_LOCK:-0}"
force="${FORCE:-0}"
base_ref="${BASE_REF:-}"

while [ $# -gt 0 ]; do
  case "$1" in
    --ci)
      # CI mode is the default; the flag exists so a workflow reads explicitly
      # and so a future default change cannot silently start stamping the ledger.
      update_lock="0"
      shift
      ;;
    --update-lock)
      update_lock="1"
      shift
      ;;
    --force|--all)
      force="1"
      shift
      ;;
    --base-ref)
      if [ $# -lt 2 ]; then
        echo "ERROR: --base-ref needs a git ref" >&2
        exit 2
      fi
      base_ref="$2"
      shift 2
      ;;
    --base-ref=*)
      base_ref="${1#--base-ref=}"
      shift
      ;;
    *)
      echo "ERROR: unknown argument $1" >&2
      exit 2
      ;;
  esac
done

if [ -n "${TLA2TOOLS_JAR:-}" ] && [ -f "${TLA2TOOLS_JAR}" ]; then
  : # Use pre-baked TLC jar from TLA2TOOLS_JAR (e.g. /usr/local/share/tla/tla2tools.jar).
elif [ ! -f "tools/tla/tla2tools.jar" ]; then
  echo "Pinned TLC jar missing; fetching it now" >&2
  # Invoke through bash so the gate never depends on the helper's executable bit.
  bash "${repo_root}/scripts/fetch-tla2tools.sh"
fi

if ! command -v podman >/dev/null 2>&1 && ! command -v docker >/dev/null 2>&1 && ! command -v java >/dev/null 2>&1; then
  echo "ERROR: none of podman, docker, or java is available on PATH" >&2
  exit 1
fi

args=(--verify --tla-out verification/tla/generated)
if [ "${update_lock}" = "1" ]; then
  args+=(--update-lock)
else
  args+=(--check-lock)
fi
if [ "${force}" = "1" ]; then
  args+=(--force)
fi
if [ -n "${base_ref}" ]; then
  args+=(--base-ref "${base_ref}")
fi

shopt -s nullglob
specs=()
composes=()
while IFS= read -r f; do
  [ -n "${f}" ] && specs+=("${f}")
done < <(
  for f in contracts/actors/*_spec.go nib/contracts/*/*_spec.go; do
    case "${f}" in
      nib/contracts/testdata/*|nib/contracts/.*/*|nib/contracts/_*/*) continue ;;
    esac
    printf '%s\n' "${f}"
  done | LC_ALL=C sort
)
while IFS= read -r f; do
  [ -n "${f}" ] && composes+=("${f}")
done < <(
  for f in contracts/actors/*_compose.go nib/contracts/*/*_compose.go; do
    case "${f}" in
      nib/contracts/testdata/*|nib/contracts/.*/*|nib/contracts/_*/*) continue ;;
    esac
    printf '%s\n' "${f}"
  done | LC_ALL=C sort
)
if [ ${#specs[@]} -eq 0 ] && [ ${#composes[@]} -eq 0 ]; then
  echo "No actor specs under contracts/actors or nib/contracts/* yet; skipping model generation" >&2
else
  # One invocation carries every actor and every cluster: proofs.lock.json is a
  # single shared ledger, so a per-file loop would report every other record as
  # stale and fail as soon as a second model exists.
  spec_args=()
  for spec in "${specs[@]}"; do
    spec_args+=(--spec "${spec}")
  done
  for compose in "${composes[@]}"; do
    spec_args+=(--compose "${compose}")
  done
  echo "Running: go run ./cmd/sofa-spec-gen ${spec_args[*]} ${args[*]}"
  go run ./cmd/sofa-spec-gen "${spec_args[@]}" "${args[@]}"
fi

# The hand-written models have no generated lock entry, so they run on every gate.
echo "Running the standalone WorkerRunner, RunPendingGitOp, and MergeRework TLC checks"
standalone_tests='^TestFormal_(Issue197WorkerRunner|Issue198RunPendingGitOp|Issue203MergeRework)'
go test -tags formal -parallel 2 ./verification/tla/... -run "${standalone_tests}" -count=1 -v -timeout 180m

echo "Running the formal TLC test suite"
# The publication model's own context allows up to 60 minutes because its
# liveness graph is much larger than the other fixtures. Go's default 10-minute
# test timeout would kill that legitimate run, especially on a slower local JVM.
if [ "${force}" = "1" ]; then
  export SOFA_TLA_FORCE=1
fi
# Cap parallel TLC invocations: each formal test may spawn a multi-worker JVM
# (up to 4 GiB heap), and running them all at once thrashes the host and trips
# the fixed per-test TLC timeouts.
go test -tags formal -parallel 2 ./internal/specgen/... -run TestFormal -count=1 -v -timeout 180m
go test -tags formal -parallel 2 ./nib/specgen/... -run TestFormal -count=1 -v -timeout 180m
go test -tags formal -parallel 2 ./verification/tla/... -run TestFormal -skip "${standalone_tests}" -count=1 -v -timeout 180m
