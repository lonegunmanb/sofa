# Feature Specification: `NodeActor.ResetForRerun` Clears `(BaseSHA, BasedSource)` Atomically

**Feature Branch**: `103-node-reset-rerun-basepair`
**Created**: 2026-12-02
**Status**: Draft
**Blueprint**: `docs/stage5/bugfix-merge-conflict-retry-ref-alignment.md` — §1.2 item 3,
§2.3 item 3, §3 (`internal/actor/node/actor.go` row), §4 item 4
**Input**: A manual or upstream-cascade rerun that clears a node's pinned base leaves a stale
`BasedSource` pointing at the previous merge-integration branch, tearing the
`(BasedSource, BaseSHA)` pair.

## Problem Statement

`NodeActor.ResetForRerun` (`internal/actor/node/actor.go`) currently implements:

```go
if state.Dispatch != nil {
    if req.ClearBaseSHA {
        state.Dispatch.BaseSHA = ""
    }
    ...
}
```

`ClearBaseSHA` clears only `BaseSHA`. After a merge-conflict rework pins the pair
`(BasedSource, BaseSHA) = (sofa/work/<run>/merge_integrate_<hash>, <merge sha>)`, a
cascade/fallback rerun (`ClearBaseSHA: true`) persists
`(BasedSource, BaseSHA) = (sofa/work/<run>/merge_integrate_<hash>, "")` — the stale merge branch
survives. A subsequent `StartOrResume` may then combine that stale branch with an unrelated pinned
SHA (or vice versa), reproducing
`pinned sha <sha> is not a valid commit in fetched branch "<upstream_branch>"`.

The invariant from the blueprint §2 is that `nodeStateRecord` and `DispatchSpec` MUST clear the
`(BasedSource, BaseSHA)` pair together in a single state write. Optional explicit
`req.BaseSHA` / `req.BasedSource` overrides may then be applied independently *after* that clear,
within the same write; only the clear itself is atomic for both members.

## Actors

- **Operator**: triggers a manual rerun / fallback cascade and expects a clean, unpinned dispatch.
- **`RunActor`**: calls `ResetForRerun` when cascading a rerun and relies on the cleared pair so
  `prepareWorkerDispatchLocked` can re-derive the upstream ref and SHA.
- **`NodeActor`**: owns the persisted `Dispatch` pair and its epoch-fenced mutation.

## User Stories

### US-1 — Clearing the pinned base clears the pinned source too (P1)

As an operator, when a rerun clears a node's pinned base SHA, I want the pinned base source
cleared in the same state write, so the next dispatch cannot inherit a stale
merge-integration branch.

**Acceptance scenarios**

1. **Clear both** — Given `Dispatch.BaseSHA = shaMerge` and
   `Dispatch.BasedSource = mergeBranch` (set by `AdvanceForRework` after a merge conflict), when
   `ResetForRerun(&ResetForRerunReq{ClearBaseSHA: true})` runs, then the persisted document has
   `Dispatch.BaseSHA == ""` and `Dispatch.BasedSource == ""`.
2. **Clear then re-pin** — Given the same state, when `ClearBaseSHA: true` is combined with an
   explicit `BaseSHA` and `BasedSource`, then the persisted pair equals exactly the explicit
   values (never a mix of new SHA and stale source).
3. **Clear + partial re-pin** — Given the same state, when `ClearBaseSHA: true` carries only an
   explicit `BaseSHA`, then `BaseSHA` is the explicit value and `BasedSource` stays empty; the
   stale merge branch is NOT resurrected, so the pair is never torn.
4. **No clear** — Given the same state, when `ClearBaseSHA` is `false` and no explicit values are
   supplied, then both `BaseSHA` and `BasedSource` are preserved byte-for-byte.
5. **No clear, source-only override** — Given the same state, when `ClearBaseSHA` is `false` and
   only an explicit (possibly whitespace-padded) `BasedSource` is supplied, then `BasedSource`
   becomes the trimmed value while `BaseSHA` keeps the existing pinned SHA.

## Functional Requirements

- **FR-001**: `ResetForRerun` MUST clear `Dispatch.BaseSHA` and `Dispatch.BasedSource` in the same
  mutation when `req.ClearBaseSHA == true`.
- **FR-002**: An explicit, non-blank `req.BaseSHA` MUST be applied after the conditional clear, so
  clearing plus re-pinning yields exactly the requested SHA.
- **FR-003**: An explicit, non-blank `req.BasedSource` MUST be applied after the conditional
  clear, so clearing plus re-pinning yields exactly the requested source.
- **FR-004**: When `req.ClearBaseSHA == false` and no explicit non-blank value is supplied, the
  existing `Dispatch` pair MUST be left untouched. Explicit non-blank values are applied
  independently regardless of the clear flag.
- **FR-004a**: Explicit values MUST be whitespace-trimmed; whitespace-only values MUST be treated
  as absent and MUST NOT overwrite the pair.
- **FR-005**: All other `ResetForRerun` semantics — epoch increment, lease release, worker abort,
  checkpoint/QC-snapshot clearing, interjection handling (`ClearInterjections`), DecisionCard
  invalidation — MUST remain identical.

## Non-Goals

- `internal/actor/run/*` (`prepareWorkerDispatchLocked`, `OnMergeCandidateResult`,
  `resetWorkerRecordForCascade`, `resetMergeRecordForCascade`) — owned by sibling slices 101/102.
- `AdvanceForRework` and `mergeDispatchSpec` pair semantics — unchanged by this slice.
- Any HCL schema, API, or frontend surface.

## Success Criteria

- `go test ./internal/actor/node -run 'ResetForRerun' -count=1` passes, including the new
  atomic-clear and precedence cases.
- `gofmt -l .` is empty; `go vet ./...` is clean; `go test ./... -count=1` is green.
