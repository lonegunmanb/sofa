# Quickstart: Verify Non-Blocking Rerun

## Focused unit regression

```bash
go test ./internal/actor/run -run 'TestRunActor_RerunNode' -count=1
go test ./internal/actor/node -run 'TestNodeActor_ResetForRerun' -count=1
```

Expected:

- Asynchronous RerunNode returns while node reset is deliberately blocked or unavailable.
- Reconstructed RunActor state replays pending reset actions.
- Normal Reconcile does not dispatch until the pending cascade finishes.

## Package verification

```bash
go test ./nib/actor/run ./nib/actor/node ./internal/actor/run ./internal/actor/node -count=1
go vet ./...
```

Expected: all affected packages and static checks pass.
