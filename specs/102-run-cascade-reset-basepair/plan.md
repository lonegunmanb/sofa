# Implementation Plan: RunActor Cascade Resets Clear the Base Pair Atomically

**Feature**: `102-run-cascade-reset-basepair`
**Blueprint**: `docs/stage5/bugfix-merge-conflict-retry-ref-alignment.md` — §1.2 items 1–2,
§2.3 items 1–2, §4 item 3
**Scope**: `internal/actor/run/run_actor.go` (2 cascade reset helpers) +
`internal/actor/run/run_test.go` (2 tests + 1 persisted-state helper)
**Depends on**: nothing at compile time. Slice 101 and slice 103 are sibling slices that operate on
**disjoint functions**, not disjoint files: slice 101 owns `prepareWorkerDispatchLocked` /
`OnMergeCandidateResult` in this same `run_actor.go`, slice 103 owns `internal/actor/node/*`. This
slice owns only `resetMergeRecordForCascade`, `resetWorkerRecordForCascade`, and the new
`clearBasePair` helper. The three slices can therefore land independently even though 101 and 102
share a file.

## Architecture

```
OnNodeEvent (StatusFallbackTriggered)
  └─ cascade loop over collectDownstreamNodes(target)
       merge   → resetMergeRecordForCascade(rec)          clearBasePair(rec)
       worker  → resetWorkerRecordForCascade(rec, false)   ← keeps the pair (explicit exception)
       dynamic → resetDynamicParentForCascade              (unchanged)
       module  → resetModuleRecordForCascade               (unchanged)

RerunNode(target)
  └─ cascade loop over [target]+downstream
       merge  → resetMergeRecordForCascade(rec)            clearBasePair(rec)
       worker → resetWorkerRecordForCascade(rec, addr != target)   clearBasePair(rec) when true
```

The change is a two-line semantic fix plus one unexported helper:

```go
// clearBasePair clears the pinned (BasedSource, BaseSHA) pair atomically.
func clearBasePair(rec *nodeStateRecord) {
	rec.BasedSource = ""
	rec.BaseSHA = ""
}
```

`resetMergeRecordForCascade` and `resetWorkerRecordForCascade` both delegate to it. Every other
field keeps its existing reset semantics, and both `resetWorkerRecordForCascade` call sites keep
their current `clearBase` argument.

## Why the helper

The pair is a single logical value persisted as two `omitempty` JSON keys. Naming the operation once
prevents a third partial clear from being added later; the helper is three lines and keeps both call
sites readable (REFACTOR step of the blueprint).

## Test strategy

Tier 1 only (no Git/container processes): `internal/actor/run/run_test.go` drives `RunActor` through
`OnNodeEvent` / `OnMergeCandidateResult` / `RerunNode` with the in-memory state manager, the fake
node controller, and the fake merge controller, then asserts on the raw `run_actor_v1` document.

| Test | Cascade path | Key assertions |
|---|---|---|
| `TestRunActor_CascadeResetClearsBothBaseSHAAndBasedSource` | `RerunNode(worker.upstream)` | pre-cascade pairs are pinned (downstream `(mergeBranch, shaMerge)`, merge `(upstreamBranch, shaW1)`); downstream + merge `base_sha`/`based_source` empty afterwards; rerun target keeps its exact pair (observed at `ResetForRerun`, before `Reconcile` can re-derive it, and after the rerun); downstream dispatched exactly once more with `(upstreamBranch, shaUpstream2)` |
| `TestRunActor_FallbackCascadeClearsMergeRecordBasePair` | `OnNodeEvent(StatusFallbackTriggered)` | merge pair empty; `clearBase=false` worker pair unchanged |
| `TestDecodePersistedStringStrict` | n/a (helper contract) | absent key → `""`; present string decoded verbatim; present `null`/number/boolean/object/array rejected |

Both cascade tests read the persisted document (not the public `GetRunState`) because `based_source`
is an internal record field with no public projection. `decodePersistedStringValue` returns an error
for any present non-string token, so malformed state fails instead of decoding as "not pinned".

### Pre-state construction detail (Test A)

The blueprint's §4.3 premise is "the node was already reworked to `(mergeBranch, shaMerge)`". In a
merged tree containing slice 101 that pair survives the rework notification's reconcile. This tree
does **not** contain slice 101 yet, so `prepareWorkerDispatchLocked` would overwrite `BasedSource`
with the upstream ref immediately after the rework notification. To keep this slice independent of
101, the test issues `PauseRun(planned)` before delivering `MergeStatusReworkSource`: `ManualPaused`
makes `OnMergeCandidateResult` skip its reconcile (`shouldReconcile = !st.ManualPaused`), so the
pinned pair is persisted exactly as written. `RerunNode` then unpauses and cascades as usual. The
production code under test is unchanged by this sequencing.

## Non-goals / guardrails

- Do not touch `prepareWorkerDispatchLocked` / `OnMergeCandidateResult` (slice 101, same file,
  different functions).
- Do not touch `internal/actor/node/*` (slice 103).
- Do not add clears to any other helper; `resetDynamicParentForCascade` / `resetModuleRecordForCascade`
  do not hold a base pair.

## Constitution Check

Gate required by constitution workflow step 3. Slice-scoped evidence:

| Principle | Compliance | Evidence |
|---|---|---|
| I. Spec-First Delivery | PASS | `spec.md` (invariant, US-1..US-3, FR-1..FR-5), this plan, `research.md` R1–R6, `data-model.md`, `contracts/cascade-reset-invariant.md`, and `tasks.md` were frozen before the production edit; the two RED tests exist and fail on `based_source` only before `clearBasePair` is wired in. |
| II. Strict TDD | PASS | `tasks.md` T001–T004 are the failing tests and their captured RED output, preceding implementation tasks T005–T008; `TestDecodePersistedStringStrict` pins the assertion surface itself; a `clearBase := true` guard mutation was applied, observed to fail, then reverted. |
| III. Pure Core & Real-Dependency Boundaries | PASS | The change lives entirely in `internal/actor/run` actor state-machine code; the tests use the in-memory state manager and fake node/merge controllers, so Tier 1 stays deterministic with no Git, container, or Dapr process. No interface or adapter was added or moved. |
| IV. Runtime Enforcement Over Prompt Trust | PASS | The invariant is enforced by deterministic code (`clearBasePair`), not by prompts or agent claims; the tests assert persisted state read from `run_actor_v1` rather than reported status, and the guard mutation proves the assertion can fail. |
| V. Single-Node & Distributed Parity with End-to-End Traceability | PASS | Both modes share `RunActor`, so the fix applies to standalone and Dapr Actor topologies identically; the cleared/retained pair is auditable in the persisted run state, and epoch/`MergeEpoch` handling is untouched. |
| VI. Research-First & Surgical Task Sizing | PASS | `research.md` records the pre-existing library/actor behaviour that was inspected before scoping (pair writers, `omitempty` projection gap, `PrepareWorkspace` consumption, `ManualPaused` reconcile skip); the slice is limited to two helper functions and their `clearBase` semantics, with slice 101 and 103 explicitly excluded. |

Git closure note: this environment delegates branch creation, commits, and pushes to the **sofa host**
checkpoint mechanism; no in-sandbox `git add` / `commit` / `push` is required or permitted. The host
captures the slice atomically, which satisfies the per-slice Commit & Push gate without an agent-run
Git operation.

## Verification

```
gofmt -l .
go vet ./...
go test ./internal/actor/run -run 'CascadeResetClearsBothBaseSHAAndBasedSource|FallbackCascadeClearsMergeRecordBasePair' -count=1 -v
go test ./... -count=1
```
