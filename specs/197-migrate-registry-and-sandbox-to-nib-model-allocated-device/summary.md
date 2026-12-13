# Slice 197 - registry and sandbox runtime use `nib/model.AllocatedDevice`

## Delivered

- Migrated registry DTOs (`SlotLease`, `ClaimSlotResp`) and the registry actor/domain device
  projection helpers to `nib/model.AllocatedDevice`.
- Migrated sandbox runtime mount specs, host engine scoping, CDI argument generation, and host
  `CUDA_VISIBLE_DEVICES` derivation to `nib/model.AllocatedDevice`.
- Removed `nib/sandbox/spec` imports from `nib/actor/registry` and
  `nib/actor/registry/domain`; the runtime retains only its legitimate unrelated
  `SandboxConfig`/nesting imports.
- Added `tests/arch/stage13_slice197_test.go` to enforce the import/selector boundary at AST
  level, including the generated registry package and contracts.
- Regenerated `nib/actor/gen/registry` through `sofa-spec-gen`: zero output drift.
- Regenerated all TLA+ artifacts: zero byte drift. `proofs.lock.json` remains unchanged with
  `ProcessRegistry = 85140` and `MergeRegistryCluster = 546` distinct states.
- Updated the Stage 13 dependency snapshot only for the intended edges: registry/domain now
  import `nib/model`, and the registry package no longer reaches HCL/golden through
  `nib/sandbox/spec`.

`contracts/actors/registry_spec.go` contains no direct `AllocatedDevice` symbol or import; its
shared DTOs already point at `nib/actor/registry`, so no synthetic unused import was added. The
mandated generator confirms the contract remains valid and byte-stable.

## Verification

- Red/green architecture test:
  `go test ./tests/arch -run TestSlice197RegistryAndRuntimeUseNibModelDevice -count=1`.
  It initially failed on 3 old registry imports and 9 runtime selectors, then passed.
- Targeted tests: `go test ./nib/actor/registry/... ./nib/sandbox/runtime/... -count=1` PASS.
- `gopls check` on all touched Go files: no diagnostics.
- `go run ./cmd/hookspurity ./nib/...`: PASS, zero findings.
- `go run ./cmd/nibboundary ./nib/...`: PASS.
- `go test ./tests/arch -count=1`: PASS after reviewing and updating the intended snapshot.
- `go run ./scripts/check-go-quality.go`: PASS. gofmt, `go vet ./...`, nibboundary,
  all configured `golangci-lint` runs (0 issues), and `go test ./... -count=1 -p 1` passed.

## Formal gate status

- `bash scripts/verify-tla.sh` fetched the pinned TLA jar, then stopped with
  `ERROR: neither podman nor docker is available on PATH`. This Podman execution sandbox has no
  host container daemon, so containerised TLC could not be executed here.
- Compensating evidence: full TLA regeneration is byte-identical, the lock and state counts are
  unchanged, and these formal test binaries compile successfully:
  `go test -tags=formal ./internal/specgen/... -c`,
  `go test -tags=formal ./internal/actor/gen/registry -c`, and
  `go test -tags=formal ./internal/actor/gen/merge -c`.

## Scope / isolation

- No changes under `nib/artifact/**`, `nib/harness/**`, `nib/tool/**`,
  `nib/spec/taints.go`, or `tests/chaos/**`.
- No scheduler, Actor transition, protocol, JSON wire, or sandbox flag behavior changed.
- No `//nolint` or production test backdoor added.
