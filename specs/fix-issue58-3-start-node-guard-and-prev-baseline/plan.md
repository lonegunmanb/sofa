# Implementation Plan: StartNode Fencing and Previous-Baseline Isolation

## Approach

- Split the `StartNode` failure branch out of `enterQueuedSlot` into a dedicated
  `handleStartNodeFailure` that releases the lease, reports the suspect process, re-locks, reloads
  persisted state, and only mutates state after the triple ownership guard passes.
- Keep epoch semantics explicit: unknown RPC increments the epoch and aborts off-lock; an explicit
  rejection keeps the epoch and does not abort. `PausePending` is checked before either branch.
- Add `PreviousBaselineCheckpoints` to `persistedNodeState`, deep-clone it, bound it on every
  baseline move, and repair both sequence counters from the union of both slices.
- Feed the previous records through `StartNodeRequest` -> `NodeExecutionRequest`, presign their
  artifact keys, and let the runner materialize a read-only previous reference without touching the
  checkpoint branch ledger.
- Add a `session.PreviousEpochReference` descriptor plus four read-only host tools. The tools operate
  on the host-extracted workspace/artifacts directories and are mounted only when extraction
  succeeds.
- Replace artifact availability `Stat` checks in checkpoint recovery with a digest-verified `Get`
  stream so zero-credential recovery does not require a HEAD minter.

## Files

- `internal/actor/node/actor.go` — failure split, guard, previous checkpoints, sequence repair,
  presigning.
- `internal/actor/node/node_test.go` (or a focused new test file) — actor guard/isolation tests.
- `internal/checkpoint/manager.go` — direct GET verification.
- `internal/worker/daemon/daemon.go` — carry previous records from the start request.
- `internal/worker/runner/types.go`, `worker_runner.go`, `previous_epoch.go` — extraction and
  request plumbing.
- `internal/sandbox/runtime/spec.go`, `podman.go` — read-only `/.sofa/prev_epoch` mount.
- `internal/session/previous_epoch_tools.go`, `runner.go` — read-only protocol tools.
- `specs/fix-issue58-3-start-node-guard-and-prev-baseline/` — spec/plan/tasks.

## TDD Order

1. Red: actor triple-guard, epoch semantics, pause priority, checkpoint move/clear, sequence repair,
   previous-key presigning, checkpoint cold-cache GET recovery, runner extraction, and protocol tool
   tests.
2. Green: implement the actor state machine and sequence repair.
3. Green: implement checkpoint GET verification and request plumbing.
4. Green: implement prior-reference extraction, mount, and protocol tools.
5. Refactor and run targeted packages, then `go run ./scripts/check-go-quality.go`.

## Constitution Check

- Spec-first artifacts exist before production edits.
- Every requirement has failing tests authored before the implementation.
- Node state remains deterministic, epoch-fenced, and actor-local.
- No suspended Stage 7 Track A IM types, `wontonsched`, or unrelated slices are touched.
