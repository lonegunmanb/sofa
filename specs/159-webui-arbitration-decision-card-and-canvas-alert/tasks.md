# Tasks — Slice 159: Web UI arbitration decision card and canvas alert

**Blueprint**: `docs/stage10/159-webui-arbitration-decision-card-and-canvas-alert.md`
**Spec**: `specs/159-webui-arbitration-decision-card-and-canvas-alert/spec.md`
**Plan**: `specs/159-webui-arbitration-decision-card-and-canvas-alert/plan.md`

## Phase 1 — US1: three-party divergence summary

- [x] T001 [P] Red: `web/src/components/DecisionCardItem.spec.ts` — split card renders QC summary, failed criteria, both verdicts and `internal/foo.go:42` evidence
- [x] T002 [P] Red: `web/src/components/DecisionCardItem.spec.ts` — override-confirm card renders the 2:1 label
- [x] T003 Green: `web/src/api/types.ts` — `ArbitratorEvidence`, `ArbitratorOpinion`, `ArbitrationDecisionContext`, `'arbitration'` kind, `arbitration?` field
- [x] T004 Green: `web/src/components/DecisionCardItem.vue` — `isArbitration` + arbitration summary template branch

## Phase 2 — US2: one-click ruling actions

- [x] T005 [P] Red: `DecisionCardItem.spec.ts` — split card exposes 4 actions, `approve_e2` / `adopt_expert1` payloads
- [x] T006 [P] Red: `DecisionCardItem.spec.ts` — `clarify_and_rework` requires text, submits `{ selected_option, answer_text }`
- [x] T007 [P] Red: `DecisionCardItem.spec.ts` — override-confirm card hides `adopt_expert1` / `adopt_expert2`
- [x] T008 [P] Red: `DecisionCardItem.spec.ts` — arbitration card never renders `Other (Custom answer)`
- [x] T009 Green: `DecisionCardItem.vue` — `submitArbitration`, clarify expansion, custom-answer gating

## Phase 3 — US3: board chat disabled while arbitration is pending

- [x] T010 [P] Red: `DecisionCardItem.spec.ts` / existing inline specs stay green
- [x] T011 Green: `NodeInlinePanel.vue` — `boardDisabledReason` includes pending arbitration
- [x] T012 Green: `NodeInspectorDrawer.vue` — `boardPostDisabledReason` includes pending arbitration

## Phase 4 — US4: canvas `WAITING_HUMAN` always bright

- [x] T013 [P] Red: `web/src/components/DagCanvas.spec.ts` — search state keeps `worker.gate` `is-hot-live` and `worker.live` / `worker.bad` `is-dimmed-search`
- [x] T014 Green: `DagCanvas.vue` — `dimClassOf` search branch exempts `WAITING_HUMAN`

## Phase 5 — Verification and artifacts

- [x] T015 `cd web && npm run typecheck` clean
- [x] T016 `cd web && npx vitest run` green
- [x] T017 `cd web && npm run build` passes
- [x] T018 `go run ./scripts/check-go-quality.go` passes
- [x] T019 Write `/.sofa/artifacts/summary.md`
