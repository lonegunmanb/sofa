# Plan: 213d

## Scope

- Rework `internal/actor/run/after_chain.go` so webhook-class traps and human traps are control-plane
  zero-slot gates.
- Rework `internal/actor/run/after_chain_poll.go` to remove `AfterSlotManager` / worker slot polling.
- Remove `internal/actor/run/after_slot_manager.go` and the `AfterSlotManager` wiring.
- Add/update tests in `after_taints_test.go` and `self_host_pipeline_test.go` asserting zero registry
  slot claims, zero empty tasks, and closed-loop webhook/human gate behavior.

## Design

1. Remove `AfterSlotManager`, `daprAfterSlotManager`, `afterSlotReleases`, `AfterSlotLeases`, and all
   `ClaimSlot`/`ReleaseSlot` calls from the after chain and task dispatcher.
2. Webhook traps remain zero-slot control-plane gates: they arm and advance via control-plane state
   and reminders without claiming a worker slot or dispatching through `SlotManager`.
3. Human traps register/query decisions through a narrow `nib/client` Decision Center surface
   (`CreateDecision`/`ListDecisions`), never creating an empty Task.
4. Keep all functions within golangci limits (`funlen <= 80`, `gocognit <= 30`); do not bypass with
   `//nolint`.

## Verification

- `go test ./internal/actor/run/...`
- `go run ./scripts/check-go-quality.go`
