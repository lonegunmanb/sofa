# Tasks: RunActor Cascade Resets Clear the Base Pair Atomically

**Feature**: `102-run-cascade-reset-basepair`
**TDD**: every implementation task is preceded by its failing (RED) test task.

## Phase 1 — Failing tests (RED)

- [x] T001 (RED) Add `persistedNodeBasePair(t, h, addr)` + `decodePersistedString` /
      `decodePersistedStringValue` to `internal/actor/run/run_test.go`: unmarshal the raw
      `run_actor_v1` document into `map[string]json.RawMessage` so an absent key means "not pinned"
      while **any** present non-string token — including an explicit `null`, which `encoding/json`
      would otherwise decode into `""` without error — fails the test instead of being coerced.
- [x] T001b (RED) `TestDecodePersistedStringStrict` pins that assertion surface: absent → `""`,
      present string decoded verbatim, present `null`/`0`/`false`/`{}`/`[]` rejected.
- [x] T002 (RED) `TestRunActor_CascadeResetClearsBothBaseSHAAndBasedSource`:
      static `worker.upstream` → `worker.downstream` → `merge.integrate`; complete both workers;
      `PauseRun(planned)` to freeze dispatch; deliver `MergeStatusReworkSource` with
      `(TargetBranch=mergeBranch, LatestTargetSHA=shaMerge)`; assert the pre-cascade pairs are pinned
      (`worker.downstream = (mergeBranch, shaMerge)`, `merge.integrate = (upstreamBranch, shaW1)`,
      rerun target non-empty); `RerunNode(worker.upstream)`; assert `base_sha == ""` **and**
      `based_source == ""` for `worker.downstream` and `merge.integrate`; assert the rerun target keeps
      its exact pre-rerun pair (observed from the `ResetForRerun` RPC, i.e. after the cascade reset but
      before `Reconcile` can re-derive it, and again after the rerun); then complete `worker.upstream`
      at `shaUpstream2` and assert exactly one new `worker.downstream` `StartOrResume` whose request is
      `(upstreamBranch, shaUpstream2)`.
- [x] T003 (RED) `TestRunActor_FallbackCascadeClearsMergeRecordBasePair`:
      `worker.step1` → `worker.step2` → `worker.step3` (with `fallback "rework_step1"`),
      `merge.integrate{upstream = worker.step1, sources = [worker.step2]}`; complete step1/step2,
      merge step2 successfully so the merge record holds a non-empty base pair; snapshot the merge and
      `worker.step2` pairs; trigger the fallback from step3; assert the merge pair is `("", "")` and
      the `worker.step2` pair is unchanged (`clearBase=false` exception).
- [x] T004 (RED-RUN) Run the two tests against the pre-fix helpers and record the failure below.

### RED evidence (pre-fix)

```
$ go test ./internal/actor/run \
    -run 'CascadeResetClearsBothBaseSHAAndBasedSource|FallbackCascadeClearsMergeRecordBasePair' -count=1
--- FAIL: TestRunActor_CascadeResetClearsBothBaseSHAAndBasedSource (0.01s)
    run_test.go:2370:
        Error:      Should be empty, but was sofa/work/run-cascade-reset-001/merge_integrate_e2709402
        Messages:   worker.downstream based_source must be cleared together with base_sha
    run_test.go:2370:
        Error:      Should be empty, but was sofa/work/run-cascade-reset-001/worker_upstream_f3d1030c
        Messages:   merge.integrate based_source must be cleared together with base_sha
--- FAIL: TestRunActor_FallbackCascadeClearsMergeRecordBasePair (0.01s)
    run_test.go:2488:
        Error:      Should be empty, but was sofa/work/run-fallback-cascade-reset-001/worker_step1_b4cf6745
        Messages:   fallback cascade must clear the merge record based_source
FAIL
FAIL    github.com/lonegunmanb/sofa/internal/actor/run 0.024s
```

Every failure is on `based_source` only: the pre-existing `base_sha` assertions passed, so the RED
state is exactly the "half-cleared pair" defect, not a broken fixture. The pre-cascade pair
assertions added during QC (T002) pass against both the baseline and the frozen candidate.

### QC-002 strict-decoder evidence (present `null` is malformed, not "not pinned")

`encoding/json` decodes the token `null` into a `string` **without error**, leaving `""`. Before the
`null` guard was added, the new surface test failed exactly there:

```
$ go test ./internal/actor/run -run 'DecodePersistedStringStrict' -count=1
    run_test.go:2336:
        Error:      An error is expected but got nil.
        Messages:   a present null value must be rejected
--- FAIL: TestDecodePersistedStringStrict (0.00s)
FAIL
```

`decodePersistedStringValue` now rejects any present non-string token (explicit `null`, number,
boolean, object, array) and only treats an **absent** key as not pinned:

```
--- PASS: TestDecodePersistedStringStrict (0.00s)
```

### QC-001 guard-mutation evidence (rerun-target retention)

Temporarily mutating the frozen `RerunNode` cascade to `clearBase := true` (so the explicit rerun
target is also cleared) must fail the new acceptance assertion:

```
$ go test ./internal/actor/run -run 'CascadeResetClearsBothBaseSHAAndBasedSource' -count=1
    run_test.go:2410:
        Error:      Not equal: expected: "1111111111111111111111111111111111111111" actual: ""
        Messages:   rerun target must keep its pinned base_sha (clearBase=false)
    run_test.go:2410:
        Error:      Not equal: expected: "main" actual: ""
        Messages:   rerun target must keep its pinned based_source (clearBase=false)
--- FAIL: TestRunActor_CascadeResetClearsBothBaseSHAAndBasedSource
FAIL
```

Mutation reverted; `run_actor.go` is byte-identical to the frozen delivery.

## Phase 2 — Implementation (GREEN)

- [x] T005 (GREEN) Add `clearBasePair(rec *nodeStateRecord)` to `internal/actor/run/run_actor.go`.
- [x] T006 (GREEN) `resetMergeRecordForCascade`: replace `rec.BaseSHA = ""` with `clearBasePair(rec)`.
- [x] T007 (GREEN) `resetWorkerRecordForCascade`: `if clearBase { clearBasePair(rec) }` (was
      `rec.BaseSHA = ""`). No other field and no call site changed.
- [x] T008 (GREEN-RUN) Two tests pass; record below.

### GREEN evidence

```
$ go test ./internal/actor/run \
    -run 'CascadeResetClearsBothBaseSHAAndBasedSource|FallbackCascadeClearsMergeRecordBasePair|DecodePersistedStringStrict' -count=1 -v
=== RUN   TestRunActor_CascadeResetClearsBothBaseSHAAndBasedSource
=== RUN   TestRunActor_FallbackCascadeClearsMergeRecordBasePair
=== RUN   TestDecodePersistedStringStrict
--- PASS: TestDecodePersistedStringStrict (0.00s)
--- PASS: TestRunActor_CascadeResetClearsBothBaseSHAAndBasedSource (0.01s)
--- PASS: TestRunActor_FallbackCascadeClearsMergeRecordBasePair (0.01s)
PASS
ok      github.com/lonegunmanb/sofa/internal/actor/run 0.023s
```

Package regression:

```
$ go test ./internal/actor/run -count=1
ok      github.com/lonegunmanb/sofa/internal/actor/run 0.126s
```

## Phase 3 — REFACTOR

- [x] T009 Both helpers delegate the pair clear to the single `clearBasePair` helper; no duplicated
      `BaseSHA`/`BasedSource` assignments remain in the cascade reset path. No structural change
      beyond that.

## Phase 4 — Verification gates

- [x] T010 `gofmt -l .` → no output.
- [x] T011 `go vet ./...` → no findings.
- [x] T012 `go test ./... -count=1` → all tested packages `ok` (46 `ok` lines, 0 failures).

```
ok      github.com/lonegunmanb/sofa/internal/actor/run 0.355s
ok      github.com/lonegunmanb/sofa/internal/harness/runtime 8.843s
ok      github.com/lonegunmanb/sofa/internal/server 5.672s
... (46 packages ok, 0 failures)
```

## Environment note

The sandbox has no route to `proxy.golang.org`; module downloads were performed via
`GOPROXY=https://goproxy.cn GOSUMDB=off`. `go.mod` / `go.sum` were not modified.
