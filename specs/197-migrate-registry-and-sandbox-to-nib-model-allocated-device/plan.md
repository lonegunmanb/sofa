# Implementation Plan - Slice 197

## Approach

This is a mechanical structural migration with a failing architecture test first.

1. Add `tests/arch/stage13_slice197_test.go` to parse production Go files and assert:
   - `nib/actor/registry` and `nib/actor/registry/domain` do not import `nib/sandbox/spec`;
   - no file under `nib/sandbox/runtime` imports `nib/sandbox/spec` under an alias and selects
     `AllocatedDevice` through it;
   - the registry contract and generated registry package do not reintroduce the old device
     import edge.
   Run it and confirm it fails for those exact reasons before implementation.
2. Change only type qualifiers/imports:
   - `nib/actor/registry/types.go`, `actor.go`, and `domain/logic.go` use
     `model.AllocatedDevice`; remove the now-unused `sandboxspec` import where applicable.
   - `nib/sandbox/runtime/spec.go` and `host.go` use `model.AllocatedDevice`; retain the
     `sandboxspec` import for the unrelated sandbox configuration contract.
3. Run `gopls imports -w` on touched files and `gopls check` to prove type/import correctness.
4. Regenerate the registry Go backend through `cmd/sofa-spec-gen`; do not hand-edit generated
   files.
5. Regenerate all TLA+ artifacts through the generator without `--verify`, compare them to the
   committed files, and inspect the lock. Container TLC execution is attempted separately; if
   no podman/docker exists in this sandbox, record that and compile the formal tests.
6. Regenerate `tests/arch/testdata/nib_dependency_snapshot.json` and review that only intended
   direct/transitive edges changed.
7. Run targeted tests, hookspurity, nibboundary, and the full quality gate. Write the required
   completion summary.

## Files

- Create: `tests/arch/stage13_slice197_test.go`
- Modify: `nib/actor/registry/types.go`, `nib/actor/registry/actor.go`
- Modify: `nib/actor/registry/domain/logic.go`
- Modify: `nib/sandbox/runtime/spec.go`, `nib/sandbox/runtime/host.go`
- Regenerate: `nib/actor/gen/registry/*`
- Regenerate if intended: `verification/tla/generated/*`, `proofs.lock.json`
- Update: `tests/arch/testdata/nib_dependency_snapshot.json`
- Create: `specs/197-migrate-registry-and-sandbox-to-nib-model-allocated-device/{spec,plan,tasks}.md`

## Constitution Check

- Spec-first: artifacts exist before production edits.
- TDD: the architecture test is observed red for the current import/selector violations.
- Pure core: only type qualifiers change; no scheduling/state transition logic changes.
- Runtime enforcement: no prompt or test-backdoor behavior is introduced.
- Surgical scope: no forbidden sibling paths or chaos tests are touched.
- Quality gates: every production function remains untouched, so `funlen <= 80` and
  `gocognit <= 30` cannot regress; no `//nolint` is added.

## Risks and Mitigations

- Generated/TLA drift: regenerate with the mandated tool and compare byte-for-byte.
- Alias masking: an alias would let old code compile, so an AST import/selector test, not only
  type identity, enforces the migration.
- Snapshot over-update: inspect the snapshot diff and reject unrelated package changes.
- Container unavailability: run non-container regeneration/lock checks and compile
  `-tags=formal`, then document that host-side TLC was not executable here.
