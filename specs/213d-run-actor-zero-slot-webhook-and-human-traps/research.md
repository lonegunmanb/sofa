# Research: 213d

## Confirmed Facts

- `internal/actor/run/after_slot_manager.go` holds the legacy `AfterSlotManager` /
  `daprAfterSlotManager` slot-lease implementation used by after-chain steps.
- `internal/actor/run/types.go` defines `AfterSlotManager` and `AfterSlotLeases`.
- `internal/actor/run/run_actor.go` wires `AfterSlotManager` and drives reconciliation of
  after-slot leases.
- `internal/actor/run/task_dispatcher.go` claims and releases after-task slots via
  `ProcessRegistryActor` (`ClaimSlot` / `ReleaseSlot`).
- `internal/actor/run/after_chain_poll.go` dispatches `WorkerActionDispatcher.PollTrap` and
  interacts with the legacy slot path.
- `internal/actor/run/after_chain.go` parks after-step slots, reconciles/releases after-slot
  leases, and executes after-step tasks.
- `nib/client` Decision Center exposes taskless `CreateDecision`, `ListDecisions`, and
  `AnswerDecision`; decisions can be keyed by `OwnerRef` with an empty `TaskID`.

## Design Decisions

- Remove `AfterSlotManager`, all after-slot lease tracking, and every `ClaimSlot`/`ReleaseSlot`
  call from after-chain and trap polling.
- Webhook-class traps (`probe`, `github_pr`) remain control-plane zero-slot gates driven by the
  existing after-chain trap state machine and `WorkerActionDispatcher.PollTrap`, selecting healthy
  workers read-only through the existing process lister without claiming a worker slot.
- Human traps create/list taskless decisions in the nib Decision Center with `TaskID` empty and a
  deterministic `OwnerRef`, using a narrow optional interface wired into `RunActor`.
