# Tasks: `serialized_worker` card shows 串行实例 (Issue #31)

**Feature Directory**: `specs/fix-issue31-serialized-worker-label/`

**Scope**: `web/src/components/DagCanvas.vue` + `web/src/components/DagCanvas.spec.ts` only.

## Phase 1 — Red: failing regression test

- [x] T001 Add a Vitest test in `web/src/components/DagCanvas.spec.ts` mounting a `serialized_worker` and a `dynamic_worker` that both carry `dynamic_keys`, asserting the serialized card summary is `串行实例: <n>` and the dynamic card summary is `并行实例: <n>`.
- [x] T002 Run `npx vitest run src/components/DagCanvas.spec.ts` and confirm the new test fails against `HEAD` (serialized card still says `并行实例`).

## Phase 2 — Green: minimal implementation

- [x] T003 In `summaryLineOf()` (`web/src/components/DagCanvas.vue`) derive the label from `n.kind === 'serialized_worker' ? '串行实例' : '并行实例'`, preserving the `muted` tone and precedence.
- [x] T004 Re-run the targeted Vitest file and confirm the new test plus all pre-existing `DagCanvas` tests pass.

## Phase 3 — Verification & artifacts

- [x] T005 Run `npm run typecheck` in `web/`.
- [x] T006 Run `npx vitest run` (full frontend suite) in `web/`.
- [x] T007 Run `npm run build` in `web/`.
- [x] T008 Run `go run ./scripts/check-go-quality.go` (repo quality gate).
- [x] T009 Mark every task `[x]`, write `/.sofa/artifacts/summary.md`, and checkpoint/complete the slice. No `git add/commit/push`.

## Evidence

- **T002 Red** (`npx vitest run src/components/DagCanvas.spec.ts`, 2026-12-09): `1 failed | 49 passed (50)`.
  The new test failed at `HEAD` with `expected '并行实例: 3' to contain '串行实例: 3'`.
- **T004 Green** (same command after the change): `50 passed (50)`.
- **T005** `npm run typecheck`: `tsc --noEmit` passed with no errors.
- **T006** `npx vitest run` (full suite): `Test Files 30 passed (30)`, `Tests 556 passed (556)`.
- **T007** `npm run build`: `✓ built in 2.58s`.
- **T008** `go run ./scripts/check-go-quality.go`: gofmt/vet passed; `go test ./...` fails on
  pre-existing, unrelated base-revision breakage (`cmd/sofa-spec-gen` `TestRun`,
  `internal/sandbox/runtime` `TestStartNodeContainer_NerdctlPortAllocationIsConcurrencySafe`,
  `internal/specgen`, `internal/worker/daemon` `TestOneShotContainerRunnerGVisorUsesDetachedExec`).
  No Go file is touched by this slice; the failures are inherited from `HEAD` (recent
  `fix(sandbox,gvisor|nerdctl)` commits) and are out of scope for Issue #31.
- **T009** Working tree contains only `web/src/components/DagCanvas.vue`,
  `web/src/components/DagCanvas.spec.ts`, and this spec directory. No `git add/commit/push`.
