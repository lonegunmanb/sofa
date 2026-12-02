# Implementation Plan: `NodeActor.ResetForRerun` Base-Pair Atomicity

**Feature**: `103-node-reset-rerun-basepair`
**Blueprint**: `docs/stage5/bugfix-merge-conflict-retry-ref-alignment.md` — §1.2 item 3, §2.3 item 3
**Scope**: `internal/actor/node/actor.go` (`ResetForRerun`) + `internal/actor/node/node_test.go`
**Depends on**: nothing (sibling slices 101/102 own `internal/actor/run/*`; file sets are disjoint)

## Architecture

`ResetForRerun` runs entirely inside `a.mu` and persists through `saveStateLocked`, so the pair
mutation is already atomic at the state-manager level (`Set` + `Save` in one call). The only defect
is the missing field assignment:

```
a.mu.Lock()
  state := loadStateLocked(ctx)
  … epoch++, clearLease, status=PENDING, clear checkpoints/QC/publication/approval/outcome …
  invalidatePendingCardsLocked(…)
  if state.Dispatch != nil {
      if req.ClearBaseSHA {          ← atomic pair clear
          state.Dispatch.BaseSHA = ""
          state.Dispatch.BasedSource = ""   ← added
      }
      if sha := trim(req.BaseSHA); sha != "" { state.Dispatch.BaseSHA = sha }
      if src := trim(req.BasedSource); src != "" { state.Dispatch.BasedSource = src }
  }
  saveStateLocked(ctx, state)
a.mu.Unlock()
  … abort worker / release slot / unregister reminder (unchanged) …
```

Ordering is deliberate: clear first, then apply explicit values, so a caller that clears *and*
re-pins ends in exactly the requested pair. Because the clear path leaves `BasedSource` empty when
only `BaseSHA` is supplied, the stale merge-integration branch can never be paired with a new SHA.

## Files

| File | Change |
| :--- | :--- |
| `internal/actor/node/actor.go` | Inside the `req.ClearBaseSHA` block of `ResetForRerun`, also set `state.Dispatch.BasedSource = ""`. Nothing else changes. |
| `internal/actor/node/node_test.go` | Add `TestNodeActor_ResetForRerunClearBaseSHAClearsBasedSource` and `TestNodeActor_ResetForRerunBasePairPrecedence` (+ a small persisted-dispatch reader helper). |
| `specs/103-node-reset-rerun-basepair/**` | This slice's spec-first artifacts and RED/GREEN evidence. |

## Constitution Check

- **I. Spec-First Delivery**: spec, plan, research, data-model, contract, and TDD tasks precede code.
- **II. Strict TDD**: the two tests below fail on `BasedSource` before the one-line fix.
- **III/V. Pure core & parity**: pure in-memory `memoryStateManager` unit test; no external deps; the
  same actor code path serves standalone and distributed modes.
- **VI. Surgical sizing**: single method, single invariant, disjoint file set from slices 101/102.
- **Golden**: untouched — no HCL, DAG, or meta-attribute logic involved.

## Verification

```
gofmt -l .
go vet ./...
go test ./internal/actor/node -run 'ResetForRerun' -count=1 -v
go test ./... -count=1
```

## Complexity Tracking

No violations; no architectural exceptions requested.
