# Tasks — Slice 048e (`after` schema on worker / dynamic_worker elements / merge)

Every task is a Red → Green step: the failing test task precedes the implementation task.
All items are `[x]` because the slice is complete.

## Phase 1 — Spec artifacts (before production code)

- [x] T001 Author `spec.md` (problem, scope, out-of-scope verbatim, user stories, acceptance scenarios).
- [x] T002 Author `plan.md` (touched files, data flow, TDD ordering, ordering deferred to `048f`).
- [x] T003 Author `data-model.md` (`Config.After` normalization matrix, element shape, diagnostics).
- [x] T004 Author `contracts/after-list.md` (frozen decoding contract; ordering explicitly not enforced).

## Phase 2 — Worker `after` (US1)

- [x] T005 RED: `worker_test.go` — add `testActionObjType` / `testActionNotifyValue` /
  `testActionRefVariables` helpers and `TestWorkerAfterListAcceptsActionReferences`.
- [x] T006 RED: `TestWorkerAfterOmittedAndEmpty` (omitted/null → `cty.NilVal`, `[]` and
  `tolist([])` → known empty tuple).
- [x] T007 RED: `TestWorkerAfterRejectsNonList`.
- [x] T008 RED: `TestWorkerAfterRejectsNonObjectElement`.
- [x] T009 RED: `TestWorkerAfterRejectsWrongKind`.
- [x] T010 RED: `TestWorkerAfterDefersUnknownValues` (unknown list + `for` over an unknown
  collection).
- [x] T011 RED: `TestWorkerConfigJSONRoundTripPreservesAfter` (known round-trip + marshal of an
  unknown element).
- [x] T012 GREEN: `workerspec.Config.After` field.
- [x] T013 GREEN: `AfterActionKind` const + exported `OptionalAfterList` +
  `validateAfterElement` in `internal/worker/spec/schema.go`.
- [x] T014 GREEN: add `"after"` to `workerAttributes`.
- [x] T015 GREEN: decode `after` in `decodeCore` (after `model_provider`).

## Phase 3 — `dynamic_worker` elements (US2)

- [x] T016 RED: `dynamic_test.go` — `TestDynamicWorkerObjectAfterAcceptsActionReferences`.
- [x] T017 RED: `dynamic_test.go` — `TestDynamicWorkerObjectAfterRejectsWrongKind`.
- [x] T018 GREEN: no production change required; support falls out of the synthesized worker block.
  `object_decode.go` / `object_source.go` untouched (confirmed by Red output naming
  `unsupported argument "after" in worker block`).

## Phase 4 — `merge` (US3)

- [x] T019 RED: `merge/spec/schema_test.go` — `mergeTestActionValue` /
  `mergeTestActionVariables` helpers + `TestMergeAfterAcceptsActionReferences`.
- [x] T020 RED: `TestMergeAfterOmittedAndEmpty`.
- [x] T021 RED: `TestMergeAfterRejectsNonList`.
- [x] T022 RED: `TestMergeAfterRejectsWrongKind`.
- [x] T023 GREEN: `mergespec.Config.After` field + `"after"` in `mergeAttributes`.
- [x] T024 GREEN: delegate to `workerspec.OptionalAfterList` in `MergeBlock.Decode`; no duplicated
  validation.

## Phase 5 — Transport & plan round-trip (US1–US3)

- [x] T025 GREEN: add `After` to the `wireCtyValue` overrides in `Config.MarshalJSON` and
  `Config.UnmarshalJSON`.
- [x] T026 GREEN: `encodeWorkerConfig` exports `after`, normalizing `cty.NilVal` →
  `cty.EmptyTupleVal`.
- [x] T027 GREEN: `encodeMergeConfig` exports `after`, same normalization.
- [x] T028 GREEN: `encodeDynamicWorkerConfig` unchanged (raw `workers` already carries element
  `after`); verified by T031.
- [x] T029 GREEN: `internal/plan/codec.go` unchanged — generic type-tagged msgpack preserved the
  tuple; tests T030–T032 passed without touching it.
- [x] T030 RED: `planner/action_test.go` — `TestWorkerAfterActionListRoundTripsThroughSofaPlan`.
- [x] T031 RED: `TestMergeAfterActionListRoundTripsThroughSofaPlan`.
- [x] T032 RED: `TestDynamicWorkerAfterActionListRoundTripsThroughSofaPlan`.
- [x] T033 RED: `TestPlanRejectsWorkerAfterWithNonActionKind`.

## Phase 5b — QC round 1: element diagnostic coverage (TDD-001)

- [x] T039 RED: `worker_test.go` — `TestWorkerAfterRejectsNullElement` (`after = [null]`).
- [x] T040 RED: `worker_test.go` — `TestWorkerAfterRejectsMissingKind`
  (`after = [{ address = "action.tool.notify" }]`); this run **panicked** in
  `cty.Value.GetAttr` and exposed a real defect.
- [x] T041 RED: `worker_test.go` — `TestWorkerAfterRejectsNullKind`, `TestWorkerAfterRejectsNonStringKind`.
- [x] T042 RED: `worker_test.go` — `TestWorkerAfterRejectsEmptyAddress` (delegated
  `corespec.ValidateBlockReference` message).
- [x] T043 GREEN: `validateAfterElement` guards `Type().HasAttribute("kind")` before `GetAttr`,
  returning `(missing kind)` instead of panicking.
- [x] T044 RED/GREEN: `merge/spec/schema_test.go` — `TestMergeAfterRejectsMissingKind`,
  `TestMergeAfterRejectsEmptyAddress`; `dynamic_test.go` —
  `TestDynamicWorkerObjectAfterRejectsMissingKind`. Both carriers reproduced the panic before
  T043 and pass with the guard.

## Phase 6 — Gates

- [x] T034 `gofmt -w` touched files, then `gofmt -l .` → no output.
- [x] T035 `go vet ./...` → clean.
- [x] T036 `go test ./internal/worker/spec/ ./internal/merge/spec/ ./internal/planner/ -count=1` → green.
- [x] T037 `go test ./... -count=1` → full Tier 1 green (incl. `internal/plan`,
  `internal/applyeval`, `internal/action/spec`, `cmd/sofa`).
- [x] T038 Read-only `git status` captured for the host; no `git add`/`commit`/`push`/`checkout`/
  `reset`/`clean` executed.

## Red evidence

### R1 — field absent (compile failure), `internal/worker/spec`

```
$ go test ./internal/worker/spec/ -run 'TestWorkerAfter|TestWorkerConfigJSONRoundTripPreservesAfter|TestDynamicWorkerObjectAfter' -count=1
# github.com/lonegunmanb/sofa/internal/worker/spec [github.com/lonegunmanb/sofa/internal/worker/spec.test]
internal/worker/spec/worker_test.go:1908:22: cfg.After undefined (type Config has no field or method After)
internal/worker/spec/worker_test.go:1909:26: cfg.After undefined (type Config has no field or method After)
internal/worker/spec/worker_test.go:1927:48: w.WorkerConfig().After undefined (type Config has no field or method After)
...
FAIL	github.com/lonegunmanb/sofa/internal/worker/spec [build failed]
```

### R2 — schema rejects `after`, `internal/worker/spec`

```
$ go test ./internal/worker/spec/ -run 'TestWorkerAfter|TestWorkerConfigJSONRoundTripPreservesAfter|TestDynamicWorkerObjectAfter' -count=1
--- FAIL: TestWorkerAfterListAcceptsActionReferences
    Received unexpected error:
        	unsupported argument "after" in worker block
--- FAIL: TestWorkerAfterOmittedAndEmpty
    Received unexpected error:
        	unsupported argument "after" in worker block
--- FAIL: TestWorkerAfterRejectsNonList
    Error "unsupported argument \"after\" in worker block" does not contain
        "worker \"w\" after must be a list or tuple of action block references, got string"
--- FAIL: TestWorkerAfterRejectsNonObjectElement
    Error "unsupported argument \"after\" in worker block" does not contain
        "worker \"w\" after element 0 must be an action block reference, got string"
--- FAIL: TestWorkerAfterRejectsWrongKind
    Error "unsupported argument \"after\" in worker block" does not contain
        "worker \"w\" after element 0 must reference an action block"
--- FAIL: TestWorkerAfterDefersUnknownValues
    Received unexpected error:
        	unsupported argument "after" in worker block
--- FAIL: TestWorkerConfigJSONRoundTripPreservesAfter
    Received unexpected error:
        	unsupported argument "after" in worker block
FAIL	github.com/lonegunmanb/sofa/internal/worker/spec	0.012s
```

### R3 — schema rejects `after`, `internal/merge/spec`

```
$ go test ./internal/merge/spec/ -run 'TestMergeAfter' -count=1
--- FAIL: TestMergeAfterAcceptsActionReferences
    Received unexpected error:
        	unsupported argument "after" in merge block
--- FAIL: TestMergeAfterOmittedAndEmpty
    Received unexpected error:
        	unsupported argument "after" in merge block
--- FAIL: TestMergeAfterRejectsNonList
    Error "unsupported argument \"after\" in merge block" does not contain
        "merge \"integrate\" after must be a list or tuple of action block references, got string"
--- FAIL: TestMergeAfterRejectsWrongKind
    Error "unsupported argument \"after\" in merge block" does not contain
        "merge \"integrate\" after element 0 must reference an action block"
FAIL	github.com/lonegunmanb/sofa/internal/merge/spec	0.010s
```

### R4 — planner rejects `after`, `internal/planner`

```
$ go test ./internal/planner/ -run 'TestWorkerAfterActionListRoundTripsThroughSofaPlan|TestMergeAfterActionListRoundTripsThroughSofaPlan|TestDynamicWorkerAfterActionListRoundTripsThroughSofaPlan|TestPlanRejectsWorkerAfterWithNonActionKind' -count=1
--- FAIL: TestWorkerAfterActionListRoundTripsThroughSofaPlan
    Received unexpected error:
        	5 errors occurred:
        		* worker.w(...) Decode error: unsupported argument "after" in worker block
        		...
--- FAIL: TestDynamicWorkerAfterActionListRoundTripsThroughSofaPlan
    Received unexpected error:
        	4 errors occurred:
        		* dynamic_worker.impl(...) Decode error: unsupported argument "after" in worker block
        		...
--- FAIL: TestMergeAfterActionListRoundTripsThroughSofaPlan
    Received unexpected error:
        	6 errors occurred:
        		* merge.integrate(...) Decode error: unsupported argument "after" in merge block
        		...
FAIL	github.com/lonegunmanb/sofa/internal/planner	0.014s
```

### R5 — intermediate Red after adding only the struct fields

```
$ go test ./internal/worker/spec/ ./internal/merge/spec/ -run 'After' -count=1
--- FAIL: TestWorkerAfterDefersUnknownValues
    Received unexpected error:
        	worker "w" after must be a list or tuple of action block references, got dynamic
    Messages:    [for item in refs.unknown_items : action.tool.notify]
--- FAIL: TestMergeAfterRejectsWrongKind
    An error is expected but got nil.
FAIL
```

R5 drove the final semantics: `cty.DynamicPseudoType` unknown values pass the type gate and defer,
and element deferral uses the shallow `IsKnown()` (not `IsWhollyKnown()`) so a real block reference
that carries unknown `commit_sha`/`work_branch` attributes is still kind-checked.

### R6 — missing `kind` panics (QC round 1), `internal/worker/spec`

```
$ go test ./internal/worker/spec/ -run 'TestWorkerAfterRejects(NullElement|MissingKind|NullKind|NonStringKind|EmptyAddress)' -count=1
--- FAIL: TestWorkerAfterRejectsMissingKind (0.00s)
panic: value has no attribute of that name [recovered, repanicked]

goroutine 37 [running]:
cty.Value.GetAttr(...)
	/go/pkg/mod/github.com/zclconf/go-cty@v1.20.0/cty/value_ops.go:848
github.com/lonegunmanb/sofa/internal/worker/spec.validateAfterElement(...)
	/workspace/internal/worker/spec/schema.go:1503
github.com/lonegunmanb/sofa/internal/worker/spec.OptionalAfterList(...)
	/workspace/internal/worker/spec/schema.go:1490
FAIL	github.com/lonegunmanb/sofa/internal/worker/spec	0.012s
```

### R7 — the same panic through the merge and dynamic_worker carriers

Captured by temporarily reverting the `HasAttribute("kind")` guard (test-sensitivity check) and
restoring it immediately after:

```
$ go test ./internal/merge/spec/ -run 'TestMergeAfterRejectsMissingKind' -count=1
--- FAIL: TestMergeAfterRejectsMissingKind (0.00s)
panic: value has no attribute of that name [recovered, repanicked]

$ go test ./internal/worker/spec/ -run 'TestDynamicWorkerObjectAfterRejectsMissingKind' -count=1
--- FAIL: TestDynamicWorkerObjectAfterRejectsMissingKind (0.00s)
panic: value has no attribute of that name [recovered, repanicked]
```

After restoring the guard: both packages `ok`.

## Green evidence

```
$ go test ./internal/worker/spec/ ./internal/merge/spec/ ./internal/planner/ -count=1
ok  	github.com/lonegunmanb/sofa/internal/worker/spec	0.073s
ok  	github.com/lonegunmanb/sofa/internal/merge/spec	0.024s
ok  	github.com/lonegunmanb/sofa/internal/planner	0.469s

$ go test ./internal/worker/spec/ ./internal/merge/spec/ -run 'After' -count=1
ok  	github.com/lonegunmanb/sofa/internal/worker/spec	0.015s
ok  	github.com/lonegunmanb/sofa/internal/merge/spec	0.010s

$ go test ./... -count=1
ok  	github.com/lonegunmanb/sofa/internal/plan	0.079s
ok  	github.com/lonegunmanb/sofa/internal/applyeval	0.237s
ok  	github.com/lonegunmanb/sofa/internal/planner	0.886s
ok  	github.com/lonegunmanb/sofa/internal/worker/spec	0.091s
ok  	github.com/lonegunmanb/sofa/internal/merge/spec	0.038s
ok  	github.com/lonegunmanb/sofa/cmd/sofa	0.010s
... (all packages ok)

$ gofmt -l .
(no output)

$ go vet ./...
(no output)
```
