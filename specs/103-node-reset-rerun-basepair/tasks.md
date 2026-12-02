# Tasks: `NodeActor.ResetForRerun` Base-Pair Atomicity

**Feature**: `103-node-reset-rerun-basepair`
**TDD**: every implementation task is preceded by its failing (RED) test task.

## Phase 1 — Failing tests (RED)

- [x] T001 (RED) Add `TestNodeActor_ResetForRerunClearBaseSHAClearsBasedSource` in
      `internal/actor/node/node_test.go`: rig `("run-reset-basepair", "worker.feature")`,
      `StartOrResume(baseStartReq)` → `AdvanceForRework({BaseSHA: sha2, BasedSource: mergeBranch})`,
      read the pair back through the rig's **staged-first** in-memory state manager and assert it is
      `(mergeBranch, sha2)`, then `ResetForRerun({ClearBaseSHA: true})` and assert **both**
      `BaseSHA` and `BasedSource` empty. This original regression therefore does *not* prove the
      pair was committed; the direct committed-JSON reader, the no-staged-residue assertion, and
      the exact `+1` save delta are introduced by T007.
- [x] T002 (RED) Add `TestNodeActor_ResetForRerunBasePairPrecedence` (table) with the three cases
      the defect requires initially: `(clear, both)` → `(srcNew, shaNew)`, `(clear, SHA only)` →
      `("", shaNew)` (the failing torn-pair case), and `(no clear, no override)` → unchanged
      `(mergeBranch, sha2)`. The remaining contract rows and the whitespace variants are added
      later by the QC tasks (T008, T013) — this RED phase deliberately covers only the three-case
      table recorded in the RED evidence below.
- [x] T003 (RED-RUN) `go test ./internal/actor/node -run 'ResetForRerunClearBaseSHAClearsBasedSource|ResetForRerunBasePairPrecedence' -count=1`
      against the pre-fix `actor.go` and record the failure below.

### RED evidence

```
$ GOPROXY=https://goproxy.io,direct GOSUMDB=off \
  go test ./internal/actor/node \
  -run 'ResetForRerunClearBaseSHAClearsBasedSource|ResetForRerunBasePairPrecedence' -count=1

--- FAIL: TestNodeActor_ResetForRerunClearBaseSHAClearsBasedSource (0.00s)
    node_test.go:963:
        Error:      Should be empty, but was sofa/work/run-reset-basepair/worker_feature_00f6dbc6
        Messages:   ClearBaseSHA must clear the pinned base source
--- FAIL: TestNodeActor_ResetForRerunBasePairPrecedence (0.00s)
    --- FAIL: TestNodeActor_ResetForRerunBasePairPrecedence/clear_then_repin_sha_only (0.00s)
        node_test.go:1019:
            expected: ""
            actual  : "sofa/work/run-reset-basepair/worker_feature_00f6dbc6"
FAIL
FAIL	github.com/lonegunmanb/sofa/internal/actor/node	0.012s
```

Failures are exactly the missing `BasedSource` clear; the no-clear and clear+repin-both cases
already passed, confirming the defect is the asymmetry, not the ordering.

> Note: `proxy.golang.org` is unreachable in this environment, so module downloads used
> `GOPROXY=https://goproxy.io,direct GOSUMDB=off`. This affects only dependency fetching, never the
> code or test behaviour.

## Phase 2 — Implementation (GREEN)

- [x] T004 Add `state.Dispatch.BasedSource = ""` alongside `state.Dispatch.BaseSHA = ""` inside
      the `if req.ClearBaseSHA` block of `ResetForRerun` (`internal/actor/node/actor.go`).
      No other statement in the method may change.
- [x] T005 (GREEN-RUN) `go test ./internal/actor/node -run 'ResetForRerun' -count=1 -v` — see evidence.

## Phase 3 — Refactor

- [x] T006 No helper introduced: after the fix there is exactly one clear site in this file, so a
      `clearDispatchBasePair` helper would add indirection without removing duplication.

## Phase 4 — QC revision (QC-001 … QC-005)

- [x] T007 (QC-001) Replace the staged-first reader with `readCommittedDispatch`, which decodes the
      committed `persisted["node_actor_v1"]` JSON and asserts no staged entry is left behind, so a
      reset that stages without saving cannot pass. Add `resetForRerunAndReadCommitted`, which
      asserts an exact `+1` `SaveCount` delta across the reset (catches double/half writes).
- [x] T008 (QC-002) Extend the precedence table to the contract rows — add clear+source-only,
      no-clear+explicit-both, no-clear+sha-only, whitespace-padded, and whitespace-only cases —
      and update the contract coverage note accordingly.
- [x] T009 (QC-003) Qualify the preservation claim in `/.sofa/artifacts/summary.md`: preservation
      applies only to `ClearBaseSHA: false` with no explicit non-blank values; explicit values are
      applied independently regardless of the flag.
- [x] T010 (QC-004) Remove the trailing blank line from this document and re-run
      `git diff --check`.
- [x] T011 (QC-005) Clarify spec/data-model/contract wording: the clear is atomic for both members
      in one write, optional overrides are applied independently afterwards, and the pre-fix state
      is shown in the labelled `(BasedSource, BaseSHA)` order.
- [x] T012 (QC-RE-RUN) Re-run the focused tests, `gofmt -l .`, `git diff --check`,
      `go vet ./...`, and `go test ./... -count=1` after the revisions.
- [x] T013 (QC-006) Add the `no clear explicit source only keeps sha` row to the precedence table:
      padded explicit `BasedSource` with no `BaseSHA` under `ClearBaseSHA: false`, asserting the
      trimmed source plus the unchanged `sha2` in the single committed save; contract row 8 and
      the data-model transition added.
- [x] T014 (QC-007) Rewrite guarantee G-2: after a clear an absent override leaves that member
      empty with no exception (consistent with rows 3–4); without a clear an absent override
      preserves the existing member.
- [x] T015 (QC-008) Rewrite research R4 to state the real assertion surface: `memoryStateManager.Get`
      reads staged before persisted and is therefore insufficient; the tests read
      `persisted["node_actor_v1"]` directly, assert no staged residue, and require a `+1` save delta.
- [x] T016 (QC-009) Correct the verification records: `git diff --check` / `git status` are
      read-only inspections; all Git write operations belong to the sofa host and were never run.

## Phase 5 — QC revision 3 (QC-010 … QC-012)

- [x] T017 (QC-010) Split the TDD timeline honestly: T002 now records the original three-case
      table (clear+both, clear+SHA-only, no-clear preservation) that produced the RED evidence,
      while the remaining contract rows and whitespace variants stay attributed to T008 and T013.
- [x] T018 (QC-011) Fix the blueprint attribution in
      `contracts/reset-for-rerun-basepair.md`: only row 1 (the bare clear) is the blueprint §4
      item 4 requirement; rows 2–8 are additional feature-contract coverage for override
      precedence (2–4) and no-clear preservation (5–8).
- [x] T019 (QC-012) Assert the epoch contract on the clear path in
      `TestNodeActor_ResetForRerunClearBaseSHAClearsBasedSource`: capture the `AdvanceForRework`
      epoch (and confirm it is the persisted `current_epoch`), then require
      `resp.Epoch == rework.Epoch+1` plus `resp.Epoch == readCommittedNodeState(t, rig).CurrentEpoch`
      for the same single committed write.

## Phase 6 — QC revision 4 (QC-013 … QC-015)

- [x] T020 (QC-014) Correct T001: the original RED regression read the pair through the
      staged-first state manager, so it never proved commit durability; direct committed-JSON
      reads, the no-staged-residue assertion, and the exact `+1` save delta remain attributed to
      T007.
- [x] T021 (QC-015) Replace `readCommittedDispatch` + `readCommittedEpoch` with a single
      `readCommittedNodeState` reader that decodes `Dispatch` and `CurrentEpoch` from one committed
      JSON snapshot (retaining the committed-key lookup and no-staged-residue assertion);
      `readCommittedDispatch` stays as a thin wrapper, and the bare-clear test now reads the state
      once per step instead of twice.
- [x] T022 (QC-013) Recompute and restate the delivery diff scope in
      `/.sofa/artifacts/summary.md` from the frozen candidate instead of the pre-QC revision, and
      label the earlier counts as historical.

### GREEN evidence

```
$ GOPROXY=https://goproxy.io,direct GOSUMDB=off \
  go test ./internal/actor/node -run 'ResetForRerun' -count=1 -v

--- PASS: TestNodeActor_ResetForRerunClearBaseSHAClearsBasedSource (0.00s)
--- PASS: TestNodeActor_ResetForRerunBasePairPrecedence (0.00s)
    --- PASS: .../clear_then_repin_both
    --- PASS: .../clear_then_repin_sha_only
    --- PASS: .../clear_then_repin_source_only
    --- PASS: .../clear_trims_padded_explicit_values
    --- PASS: .../clear_ignores_whitespace_only_values
    --- PASS: .../no_clear_preserves_pair
    --- PASS: .../no_clear_explicit_override_both
    --- PASS: .../no_clear_explicit_sha_only_keeps_source
    --- PASS: .../no_clear_explicit_source_only_keeps_sha
    --- PASS: .../no_clear_whitespace_only_values_keep_pair
PASS
ok 	github.com/lonegunmanb/sofa/internal/actor/node	0.012s
```

### Gate evidence

```
$ gofmt -l .
(no output)

$ git diff --check      # read-only whitespace inspection
(no output)

$ go vet ./...
(no output; exit 0, re-run after QC revisions)

$ go test ./... -count=1
(exit 0; 46 packages report ok, zero FAIL lines; re-run after QC revisions)

Working tree scope: internal/actor/node/actor.go (one-line fix),
internal/actor/node/node_test.go, and specs/103-node-reset-rerun-basepair/**. Only read-only
`git diff --check` / `git status` inspections were run; Git writes (add/commit/push/checkout/
reset/clean) are owned by the sofa host and were never executed by the agent.
```

### QC revision 3 evidence

```
$ gofmt -l .
(no output)

$ GOPROXY=https://goproxy.io,direct GOSUMDB=off go test ./internal/actor/node \
  -run 'ResetForRerun' -count=1 -v

--- PASS: TestNodeActor_ResetForRerunClearBaseSHAClearsBasedSource (0.00s)
--- PASS: TestNodeActor_ResetForRerunBasePairPrecedence (0.00s)  # 10 subtests PASS
PASS
ok  github.com/lonegunmanb/sofa/internal/actor/node  0.011s

$ GOPROXY=https://goproxy.io,direct GOSUMDB=off go vet ./...
(no output; exit 0)

$ GOPROXY=https://goproxy.io,direct GOSUMDB=off go test ./... -count=1
(exit 0; zero FAIL lines)

$ git diff --check      # read-only whitespace inspection
(no output)
```

The bare-clear regression now proves the epoch contract on the changed path: it captures the
`AdvanceForRework` response epoch, confirms it equals the persisted `current_epoch`, and then
requires the reset response epoch to be exactly `+1` and to match the committed `current_epoch`
from the same single state save.

### QC revision 4 evidence

```
$ gofmt -l .
(no output)

$ GOPROXY=https://goproxy.io,direct GOSUMDB=off go test ./internal/actor/node \
  -run 'ResetForRerun' -count=1 -v

--- PASS: TestNodeActor_ResetForRerunClearBaseSHAClearsBasedSource (0.00s)
--- PASS: TestNodeActor_ResetForRerunBasePairPrecedence (0.00s)  # 10 subtests PASS
PASS
ok  github.com/lonegunmanb/sofa/internal/actor/node  0.013s

$ GOPROXY=https://goproxy.io,direct GOSUMDB=off go vet ./...
(no output; exit 0)

$ GOPROXY=https://goproxy.io,direct GOSUMDB=off go test ./... -count=1
(exit 0; zero FAIL lines)

$ git diff --check      # read-only whitespace inspection
(no output)
```

The bare-clear test now obtains the pre-reset pair+epoch and the post-reset pair+epoch from one
`readCommittedNodeState` snapshot each, so the committed-state read happens exactly once per step.
