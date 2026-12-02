# Feature Specification: RunActor Cascade Resets Clear the Base Pair Atomically

**Feature Branch**: `102-run-cascade-reset-basepair`
**Created**: 2026-12-02
**Status**: Draft
**Blueprint**: `docs/stage5/bugfix-merge-conflict-retry-ref-alignment.md` — §1.2 items 1–2,
§2.3 items 1–2, §4 test case 3
**Input**: A `(BasedSource, BaseSHA)` pair pinned by a merge-conflict rework (`mergeBranch`,
`shaMerge`) is only half-cleared by `RunActor` cascade resets: `BaseSHA` is emptied while
`BasedSource` survives, so the next dispatch can reintroduce a stale merge branch.

## Problem Statement

`RunActor` stores the pinned base of a worker / merge node as two fields of `nodeStateRecord`:

- `BaseSHA` (`json:"base_sha,omitempty"`) — the commit the workspace must be checked out from;
- `BasedSource` (`json:"based_source,omitempty"`) — the ref that commit must exist on.

The pair is written together (`OnMergeCandidateResult` `MergeStatusReworkSource`,
`prepareWorkerDispatchLocked`, `reconcileMergeNodeLocked`) and must be consumed together by
`git.PrepareWorkspace`, which rejects a pinned SHA that is not reachable from the fetched ref.

Two cascade resets clear only half of the pair:

| Function | Current behaviour |
|---|---|
| `resetMergeRecordForCascade` | `rec.BaseSHA = ""` — leaves a stale `BasedSource` |
| `resetWorkerRecordForCascade` | `if clearBase { rec.BaseSHA = "" }` — leaves a stale `BasedSource` |

A cascade (fallback rework or explicit `RerunNode`) that clears the base therefore leaves the
**persisted** record in a torn state: `BaseSHA == ""` while `BasedSource` still names the old merge
branch. That torn `(base_sha, based_source)` document is the defect this slice owns. It is directly
observable in the `run_actor_v1` state document and is reloaded verbatim after a restart, so it needs
no downstream actor, Git fetch, or dispatch step to manifest.

The dispatch-side consequence is a **separate** defect owned by sibling slice 101
(`prepareWorkerDispatchLocked` / `OnMergeCandidateResult`, same file, different functions): that slice
decides whether a *non-empty* pinned pair is preserved or re-derived when a worker is dispatched,
including the rework case where a pinned `(mergeBranch, shaMerge)` must survive intact. Slice 102
deliberately does not touch those functions. Its guarantee is narrower and complementary: a reset that
clears the base clears the whole pair, so every later dispatch observes either both fields or neither.

The fallback cascade deliberately calls `resetWorkerRecordForCascade(rec, false)` for downstream
workers: their pinned base is still the correct branch/SHA for the rework, so it MUST be preserved.
Only the pair-clearing semantics are broken, not the `clearBase` call sites.

## Invariant

> **Every cascade reset that clears the pinned base clears the pair atomically:**
> after the reset, `BaseSHA == ""` ⟺ `BasedSource == ""`.

**Explicit exception.** `resetWorkerRecordForCascade(rec, clearBase=false)` — used by the fallback
cascade for every downstream worker — must leave both `BaseSHA` and `BasedSource` untouched.

## Actors

- **RunActor**: owns `persistedRunState.Nodes[*].BaseSHA/BasedSource` and performs both cascade
  resets (`OnNodeEvent` fallback path, `RerunNode`).
- **Operator / rework pipeline**: triggers `RerunNode` from the dashboard / REST API, or a worker
  fallback through a QC-exhausted outcome.
- **NodeWorker dispatch**: consumes the persisted pair on the next `StartOrResume`.

## User Stories

### US-1 — `RerunNode` cascade leaves no stale base ref (P1)

As an operator, when I rerun an upstream node, I want every downstream worker and merge record to
forget the base pinned by a previous merge conflict, so the new dispatch resolves its base from the
live upstream instead of a branch that no longer matches the run's intent.

**Acceptance scenarios**

1. **Pinned merge-conflict pair is fully cleared** — Given `worker.downstream` was reworked to
   `(mergeBranch, shaMerge)` and `merge.integrate` holds a non-empty pair, when
   `RerunNode(worker.upstream)` cascades, then both persisted records end with
   `base_sha == ""` and `based_source == ""`.
2. **Next dispatch re-derives from the upstream** — Given the same cascade, when
   `worker.upstream` completes again at a new commit `shaUpstream2`, then the re-dispatched
   `worker.downstream` request carries `(upstreamBranch, shaUpstream2)` — the stale `mergeBranch`
   does not survive into any later dispatch.
3. **Rerun target keeps its own base** — Given `worker.upstream` holds a non-empty pinned pair, when
   `RerunNode(worker.upstream)` cascades (`clearBase := addr != targetAddr`), then the target's
   persisted pair observed inside `ResetForRerun` (after the cascade reset, before `Reconcile` can
   re-derive it) and after the rerun is byte-identical to its pre-rerun value. Mutating the guard to
   `clearBase := true` MUST fail this assertion.

### US-2 — Fallback cascade clears the merge record pair but preserves worker pairs (P1)

As a maintainer, I want a downstream merge reset to clear both base fields while the underlying
workers keep their pinned base, so a rework after a fallback never merges onto a stale ref and never
loses a valid one.

**Acceptance scenarios**

1. **Merge pair cleared** — Given `merge.integrate` holds a non-empty `(BasedSource, BaseSHA)` after a
   successful candidate merge, when a downstream worker triggers a fallback, then the persisted merge
   record has `base_sha == ""` and `based_source == ""`.
2. **Worker pair preserved** — Given a downstream worker holds `(step1Branch, shaW1)`, when the same
   fallback cascade runs through `resetWorkerRecordForCascade(rec, false)`, then both fields are byte
   identical to their pre-fallback values.

### US-3 — No behavioural drift for non-cascade resets (P2)

As a maintainer, I want the change confined to the two cascade reset helpers.

**Acceptance scenarios**

1. `resetDynamicParentForCascade`, `resetModuleRecordForCascade`, the rerun-target path
   (`clearBase=false`), and `NodeActor.ResetForRerun` (sibling slice 103) are untouched by this slice.
2. `gofmt`, `go vet ./...`, and the full `go test ./... -count=1` suite stay green.

## Functional Requirements

- **FR-1**: `resetMergeRecordForCascade` MUST clear `BasedSource` in the same statement group as
  `BaseSHA`. All other fields it already resets (`MergeEpoch`, `Status`, `CommitSHA`,
  `LatestTargetSHA`, `ExpectedSources`, `SourcesKnown`, `EnqueuedSources`, `ErrorMessage`) keep their
  current values/semantics.
- **FR-2**: `resetWorkerRecordForCascade(rec, clearBase=true)` MUST clear `BasedSource` together with
  `BaseSHA`. With `clearBase=false` neither field is written.
- **FR-3**: No call site of `resetWorkerRecordForCascade` may change: the fallback cascade keeps
  `false`, the rerun cascade keeps `addr != targetAddr`.
- **FR-4**: The two helpers MAY share a tiny unexported `clearBasePair(rec *nodeStateRecord)` helper.
- **FR-5**: `prepareWorkerDispatchLocked` and `OnMergeCandidateResult` are out of scope (sibling
  slice 101); `internal/actor/node/*` is out of scope (sibling slice 103).

## Out of Scope

- Dispatch-time preservation of `(rec.BasedSource, rec.BaseSHA)` (slice 101).
- `NodeActor.ResetForRerun` `ClearBaseSHA` handling (slice 103).
- Any change to `git.PrepareWorkspace` validation.

## Success Criteria

- Two new tests in `internal/actor/run/run_test.go` fail before the change on `based_source` only,
  and pass after it.
- The rerun-target retention assertion fails under a `clearBase := true` guard mutation, so the
  `clearBase=false` exception cannot be silently removed.
- The full Go suite passes with no new vet/gofmt findings.
