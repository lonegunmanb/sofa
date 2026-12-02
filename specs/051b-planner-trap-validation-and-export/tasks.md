# Tasks — Slice 051b

Strict TDD: every failing-test task precedes the implementation tasks it drives.
Path prefixes: `worker` = `internal/worker/spec`, `merge` = `internal/merge/spec`,
`planner` = `internal/planner`.

## Phase A — Red (tests first)

- [x] A1 `worker/worker_test.go`: extend `testActionRefVariables` with `trap.human.review`
      (object carrying `kind`/`address` plus a `blue` instance) and add trap element acceptance
      tests for `human`, `timer`, `probe`, `github_pr`, the indexed `trap.human.review[blue]`
      reference, wrong kind (`refs.worker` kind `worker`), non-object, null, non-list, deferred
      unknown values and JSON round-trip.
- [x] A2 `worker/worker_test.go`: add the `dynamic_worker` workers-element regression
      (`after = [trap.human.review]`) proving `object_decode.go` needs no semantic change.
- [x] A3 `merge/schema_test.go`: mixed `after = [action..., trap...]` accepted, trap element
      preserved in `MergeConfig().After`, wrong kind rejected, JSON round-trip preserved.
- [x] A4 `planner/trap_test.go` (NEW): trap registration, single/for_each plan+export, node kind and
      address, all 29 export keys, unreferenced trap node, `.sofaplan` lossless round-trip.
- [x] A5 `planner/trap_test.go`: `trap "probe"` sandbox `0 / 1 / >=2` defaults, explicit sandbox
      wins, `human`/`timer`/`github_pr` never receive one, nested-module inheritance.
- [x] A6 `planner/trap_test.go`: mixed `after` on worker / dynamic_worker / merge, trap ordering
      failures (later / self / unlisted) and outside-`after` trap reads.
- [x] A7 `planner/trap_test.go`: merge-host rework omitted/`caller` rejection, explicit ancestor
      acceptance, non-ancestor rejection, worker-host `caller` acceptance.
- [x] A8 Run the focused test command and record the failing output in *Red Evidence* below.

## Phase B — Green (in order)

- [x] B1 `worker/schema.go`: `AfterTrapKind`, allowed-kind set, generalized `OptionalAfterList` /
      `validateAfterElement` with frozen diagnostics.
- [x] B2 `planner/config.go`: `trapspec.Register()` in `RegisterBlocks`; override
      `(*SofaConfig).RunPlan` to call `c.validateTrapReworkChains()` after
      `golden.BaseConfig.RunPlan()` (trap decode happens in the plan walk).
- [x] B3 `planner/export.go`: local `trapPlannedBlock`; trap cases in `exportPlan`/`exportNode`;
      `encodeTrapConfig`, `encodeTrapReworks`, `encodeTrapOptions`.
- [x] B4 `planner/defaults.go`: `trap "probe"` sandbox default via `resolveDimensionDefault` +
      `cloneBlockWithTraversalAttribute`.
- [x] B5 `planner/action_after.go`: index action+trap, resolve both roots, collect both output-read
      families, exempt both roots from R2, enforce R1 for both.
- [x] B6 `planner/worker_fallback.go`: `validateReworkTargetAncestor` reusing
      `ValidateWorkerFallbackTargets`; host discovery + rework checks.
- [x] B7 Run the focused test command until green; record output.
- [x] B8 `docs/hcl-contract.md`: generalize §7 and add §8 `trap "<type>" "<name>"`.

## Phase C — Refactor

- [x] C1 De-duplicate kind/root helpers in `action_after.go` without changing frozen diagnostics.
- [x] C2 Keep `internal/worker/spec/object_decode.go` untouched; the A2 regression test is the proof.

## Phase D — Gates

- [x] D1 `gofmt -l .` → empty.
- [x] D2 `go vet ./...` → clean.
- [x] D3 `go test ./... -count=1` → all green, no skipped tests added.
- [x] D4 Focused run → new tests pass.
- [x] D5 Spec artifacts consistent with shipped code; `/.sofa/artifacts/summary.md` written.

## Red Evidence (Phase A)

### A1–A3 — `worker/spec` + `merge/spec`

Tests were authored first and failed against the pre-051b `OptionalAfterList`, which accepted only
`kind == "action"`: every trap element case (`human` / `timer` / `probe` / `github_pr`, indexed
`trap.human.review[blue]`), the `dynamic_worker` workers-element case and the mixed merge case were
rejected while the old wording asserted `... must be a list or tuple of action block
references ...`. The stuck cases were:

```
worker "w" after element 0 must reference an action block, got kind "trap"
worker "w" after must be a list or tuple of action block references, got string
```

### A4–A7 — `planner/trap_test.go`

`trap` was unregistered in `RegisterBlocks`, so every plan fixture failed before reaching the
assertions:

```
unregistered trap: human
```

After B1/B3/B4/B5 landed, a genuine red run isolated the still-missing behaviour. Reproduced by
restoring the pre-051b `internal/planner/{config,defaults,worker_fallback}.go` while keeping the new
tests:

```
--- FAIL: TestPlanErrorsWhenProbeTrapSandboxIsAmbiguous (0.00s)
    Error: "trap.probe.ci encounters multiple sandbox blocks in root module (a, b); set sandbox explicitly"
           does not contain "trap \"probe\" \"ci\" encounters multiple sandbox blocks in root module (a, b); set sandbox explicitly"
--- FAIL: TestPlanErrorsWhenProbeTrapHasNoSandbox (0.00s)
    Error: "trap.probe.ci requires a sandbox, but the root module declares no sandbox block"
           does not contain "trap \"probe\" \"ci\" requires a sandbox, but the root module declares no sandbox block"
--- FAIL: TestPlanRejectsMergeMountedTrapReworkDefaultingToCaller (0.00s)
    Error: An error is expected but got nil.
--- FAIL: TestPlanRejectsMergeMountedTrapReworkWithUnknownTarget (0.00s)
    Error: An error is expected but got nil.
--- FAIL: TestPlanRejectsWorkerMountedTrapReworkWithUnknownTarget (0.00s)
    Error: An error is expected but got nil.
FAIL	github.com/lonegunmanb/sofa/internal/planner	0.021s
```

A second red observation drove R-11: with `validateTrapReworkChains()` called from `Init`, the
diagnostic never fired because `TrapConfig.Reworks` was still empty (trap blocks decode during
`golden.BaseConfig.RunPlan`). Instrumentation showed:

```
DEBUG trap trap.human.review reworks=[]
```

### A8 — focused run

`go test ./internal/planner/... ./internal/worker/spec/... ./internal/merge/spec/... ./internal/trap/spec/... ./internal/plan/... -count=1`
→ all packages `FAIL`/`ok` observed per above before Phase B, all `ok` after.

## Phase B/C observations

- B2 moved rework validation from `Init` to a `(*SofaConfig).RunPlan` override because trap blocks
  return `CanExecutePrePlan() == false` (R-11). `Init` remains unchanged for every other rule, so
  `Init`-only unit tests keep their previous behavior.
- B6 reuses `c.ValidateWorkerFallbackTargets(hostAddress, []string{target})` verbatim; the only new
  code is the trap-scoped wrap. Because a `rework` target traversal is itself a positive dependency
  edge, an existing target is always a positive ancestor; the surviving negative case is a target
  that does not exist (`worker <host> fallback target <target> does not exist`), documented as
  R-12. No ancestry logic is duplicated.
- Probe sandbox diagnostics print `trap "<type>" "<name>"` via `moduleDefaultResolver.trapConsumerLabel`,
  which falls back to the canonical module-prefixed address inside nested modules so the path is
  never lost.
- C1: the kind/root helpers (`afterBlockTypes`, `isAfterBlockType`, `afterBlocksByAddress`,
  `afterReferenceAddress`, `afterAddressFromTraversal`, `afterOutputReadAddress`) are shared by R1
  and R2; no diagnostic string changed.
- C2: `internal/worker/spec/object_decode.go` is untouched;
  `TestDynamicWorkerElementAfterAcceptsTrapReference` is the regression proof.

## Green Evidence (Phase D)

```
$ gofmt -l .
$ go vet ./...
$ go test ./... -count=1
ok  github.com/lonegunmanb/sofa/internal/planner        0.862s
ok  github.com/lonegunmanb/sofa/internal/worker/spec    0.172s
ok  github.com/lonegunmanb/sofa/internal/merge/spec     0.042s
ok  github.com/lonegunmanb/sofa/internal/trap/spec      0.042s
ok  github.com/lonegunmanb/sofa/internal/plan           0.057s
(all other packages ok)
```
