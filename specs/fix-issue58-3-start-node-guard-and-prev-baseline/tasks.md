# Tasks: StartNode Fencing and Previous-Baseline Isolation

## Red

- [x] Add actor tests for the `StartNode` triple ownership guard across completed, failed,
  waiting-human, paused/reset, and superseded-lease mismatches.
- [x] Add actor tests for unknown-RPC epoch bump + `AbortNode` and explicit-rejection epoch
  preservation without abort.
- [x] Add actor tests proving cooperative `PausePending` still wins during a `StartNode` failure.
- [x] Add actor tests for moving checkpoints on a real base change, bounded history, `ClearCheckpoints`
  and `ResetForRerun` clearing both slices, and sequence repair from both slices.
- [x] Add presigning tests proving previous-baseline artifact keys are included and scoped GET
  minting remains authorized.
- [x] Add checkpoint recovery tests for a zero-credential store without a HEAD minter, including
  remote not-found fallback and unauthorized/digest failures.
- [x] Add runner tests for per-candidate cold extraction, no branch registration, the
  `prev-epoch-ref` layout, and read-only container mount wiring.
- [x] Add session tests for changed-file listing, previous file contents, diff, artifact reads, and
  path-traversal rejection.

## Green

- [x] Split `StartNode` failure handling from `enterQueuedSlot` behind the triple guard.
- [x] Implement unknown-vs-explicit start failure epoch/abort semantics and pause priority.
- [x] Add `PreviousBaselineCheckpoints`, deep clone, bounded move/clear, and sequence repair.
- [x] Include previous keys in presigning and scoped URL allow-lists.
- [x] Switch checkpoint recovery artifact checks to digest-verified GET streams.
- [x] Plumb previous records through daemon/runner and extract `execRoot/prev-epoch-ref`.
- [x] Add the read-only `/.sofa/prev_epoch` container mount.
- [x] Add the read-only previous-epoch protocol tools.

## Verify

- [x] Run targeted `go test` packages.
- [x] Run `go run ./scripts/check-go-quality.go`.
- [x] Write `/.sofa/artifacts/summary.md` and complete the slice.
