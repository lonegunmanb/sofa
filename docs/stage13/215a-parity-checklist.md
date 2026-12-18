# Slice 215a — Legacy `NodeActor` Responsibility Parity Checklist

Source: `docs/stage13/nib-standalone-scheduler-decoupling-design.md` §2.4.

> This table is populated by `tests/integration/legacy_parity_audit_test.go`
> (`go test ./tests/integration/... -run TestLegacyParityAudit -count=1`).
> No file under `internal/legacy/` is deleted or modified in this slice.

| # | Legacy `NodeActor` responsibility | New-architecture owner | Parity test (this slice) | Existing owning-package coverage |
| :---: | :--- | :--- | :--- | :--- |
| 1 | Two-phase persistent checkpoint & cross-machine recovery | `nib.TaskActor` + `nib/checkpoint` | TBD | TBD |
| 2 | Pause, cancel, lease request & compensating release | `nib.TaskActor` + `nib.ProcessRegistryActor` | TBD | TBD |
| 3 | Human-question suspension & interjection drain | `nib` Decision Center + `TaskActor` + `Runtime.Decisions()` | TBD | TBD |
| 4 | Sidecar Ask native session fork & quota watchdog | `nib/session` (`Runtime.Sessions()`) | TBD | TBD |
| 5 | Executor-internal Gatekeeper self-check revision loop | `internal/worker/runner` (`sofa.worker.v1`) | TBD | TBD |
| 6 | Cross-node independent QC, arbitration & Merge rework | `sofa.RunActor` / `Arbitrator` (`Generation + 1`) | TBD | TBD |
| 7 | Diverge parallel candidates & best promotion | `sofa.RunActor` independent `TaskSpec`s | TBD | TBD |
| 8 | Post-gates (0-slot Webhook Trap + taskless Human Trap) | `sofa.RunActor` control-plane | TBD | TBD |
