# Requirements Checklist: 060b

- [x] Goal, non-goals, and frozen invariants are stated in `spec.md`.
- [x] Stable `EventKind` numbering documented and enforced by append-only change.
- [x] Monotonic `TimelineSeq` ordering, legacy `TimelineSeq == 0` rule, and watermark text are
      frozen in `spec.md` / `contracts/timeline-interleaving.md`.
- [x] Hard-gate determinism (`unrepliedHumanMessages > 0` blocks completion/terminate) is a
      runtime rejection, not a prompt instruction.
- [x] `ControlHooks` remains byte-identical; `BoardMessageHooks` is optional with a no-op default.
- [x] `sofa_post_message` never ends the turn and reserves no business quota.
- [x] Gate 1 (`WaitForConfirmation`) remains independent of the reply counter.
- [x] Every acceptance scenario in `spec.md` maps to a RED test task in `tasks.md`.
- [x] No forbidden path is touched (`internal/actor/**`, `internal/worker/runner/**`,
      `internal/server/**`, `internal/cli/**`, `web/**`, HCL schemas, `go.mod` / `go.sum`).
- [x] Determinism: rendering uses no map iteration and no ambient clock.
