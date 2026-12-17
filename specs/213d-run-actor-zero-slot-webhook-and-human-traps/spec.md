# 213d: RunActor Zero-Slot Webhook and Human Traps

## Objective

Converge `RunActor` after-chain trap gates onto zero-slot control-plane mechanisms:

1. Remove all `after`-chain slot claims/releases against `ProcessRegistryActor` (no `AfterSlotManager`,
   no `TrapPoller` slot-holding paths).
2. Webhook-class traps (`probe` / `github_pr`) run as zero-slot control-plane gates without opening
   any worker lease or empty Task.
3. Human traps use the `nib` Decision Center through `nib/client` (`CreateDecision`, `ListDecisions`)
   without creating an empty Task or occupying any worker slot.

## Forbidden Areas

- No `after`-chain code may claim a worker slot from `ProcessRegistryActor`.
- Human traps must never create an empty/placeholder `Task`.
- Do not modify `internal/cli/server_cmd.go` or `internal/server/`.
- No test backdoors in production code; obey `.golangci.yml` (`funlen <= 80`, `gocognit <= 30`,
  `nolintlint`).

## Acceptance Criteria

1. `internal/actor/run` has no slot-claiming `TrapPoller` or `ProcessRegistryActor` slot logic for
   `after` chains.
2. Webhook traps and Human traps hold zero worker slots and create zero empty `Task`s; gate
   triggering and decisions complete end-to-end.
3. `go test ./internal/actor/run/...` and `go run ./scripts/check-go-quality.go` pass.
