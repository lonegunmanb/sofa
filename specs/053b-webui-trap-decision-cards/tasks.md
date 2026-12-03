# Tasks — Slice 053b

Every group lists RED tests before GREEN implementation. Frontend tasks use Vitest; the only
Go step is the embedded-asset rebuild.

## Group 1 — Types

- [x] T001 (RED) Author `web/src/__tests__/trap-decision-cards.spec.ts` covering US1–US5; observe
      it fail because `trap_options` and `after_steps` are untyped/unrendered.
- [x] T002 (GREEN) `web/src/api/types.ts`: add `TrapOption`, widen `DecisionCardKind` to
      `trap_human` / `trap_pr_closed` (dropping `human_approval`), add
      `trap_options`/`trap_type`/`trap_name`, trim `DecisionCard` and `RespondDecisionPayload`,
      add `AfterStepView`, `RunAfterStepRecord`, and `NodeRunSummary.after_steps`.

## Group 2 — Trap human card

- [x] T003 (RED) Assert option ids/labels, blank-feedback disabled submit + inline hint,
      filled-feedback submit payload, and bound artifact previews.
- [x] T004 (GREEN) `DecisionCardItem.vue`: option radio group from `trap_options`, required
      feedback gating, submit payload without legacy approval fields; delete the
      `human_approval` fingerprint block and Approve/Reject/Return-Upstream actions.

## Group 3 — Closed PR card

- [x] T005 (RED) Assert the closed-PR banner, extracted PR link, and both explicit actions
      (`continue_rework`, `abort_run`) with their `selected_option` payloads.
- [x] T006 (GREEN) `DecisionCardItem.vue`: `trap_pr_closed` block with banner, external link,
      explicit action buttons, optional note.

## Group 4 — After-step progress

- [x] T007 (RED) Assert `after_steps` renders in order with statuses and the polling/wait
      summaries (timer deadline, poll cadence/in-flight, awaiting-human card, error).
- [x] T008 (GREEN) `NodeInspectorDrawer.vue`: `After Chain` panel over
      `summary.after_steps` (fallback `after_steps`) with summary helper + styles.

## Group 5 — Legacy fixture migration & copy

- [x] T009 Migrate `decisions-and-secrets.spec.ts`, `node-pending-artifacts.spec.ts`, and
      `waiting-human-contract.spec.ts` off `human_approval`; keep their selection/ reload /
      sandbox guarantees. `node-pending-artifacts.spec.ts` is renamed to
      `node-inspector-artifacts.spec.ts` because its "Pending Approval Artifacts" coverage was
      bound to `pending_publication`, which 053a deleted from the REST contract.
- [x] T010 `DecisionsView.vue`: heading copy "Human Decisions & Trap Cards".

## Group 6 — Build & verify

- [x] T011 `npm --prefix web run typecheck`.
- [x] T012 `npm --prefix web test -- --run`.
- [x] T013 `go run ./scripts/build-webui.go` and confirm `internal/webui/dist` changes.
- [x] T014 `go run ./scripts/check-go-quality.go`.

## Group 7 — Timer remaining time (QC-004)

- [x] T015 (RED) Assert in `trap-decision-cards.spec.ts`, with a Date-only fake clock, that an
      armed timer step renders both the absolute deadline and its remaining wait (`in 10m`), and
      that an elapsed deadline renders `expired 3m ago`.
- [x] T016 (GREEN) `NodeInspectorDrawer.vue`: `formatRemaining` / `deadlineSummary` derive the
      compact remaining wait from `deadline_at` and render it beside the absolute deadline.

## Verification record

- `npm --prefix web run typecheck`: exit 0.
- `npm --prefix web test -- --run`: 8 files / 79 tests passed (RED observed first for
  `trap-decision-cards.spec.ts`: 7 failed / 1 passed).
- `go run ./scripts/build-webui.go`: rebuilt `internal/webui/dist` (new hashed assets).
- `go run ./scripts/check-go-quality.go`: exit 0 (gofmt, go vet, `go test ./... -count=1`).
