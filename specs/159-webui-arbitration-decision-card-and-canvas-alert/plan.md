# Plan — Slice 159: Web UI arbitration decision card and canvas alert

## Approach

1. **Types first** — extend `web/src/api/types.ts` with `ArbitratorEvidence`,
   `ArbitratorOpinion`, `ArbitrationDecisionContext`, add `'arbitration'` to
   `DecisionCardKind`, and add `arbitration?: ArbitrationDecisionContext` to `DecisionCard`.
   Field names mirror the Go JSON tags in `internal/actor/node/types.go` and
   `internal/session/arbitration.go` 1:1.
2. **Card rendering** — add an `isArbitration` computed and an arbitration template branch
   inside the `PENDING` block of `DecisionCardItem.vue`; the generic option list / custom
   answer switch is gated off for arbitration (`showCustomOption` / `useCustomAnswer`).
3. **Submission** — a dedicated `submitArbitration(option)` emits the existing
   `RespondDecisionPayload` shape (`run_id`, `node_addr`, `selected_option`, `answer_text`),
   so the parent components and `POST /api/v1/decisions/{id}/respond` stay untouched.
4. **Canvas** — `dimClassOf` search branch returns `is-hot-live` for `WAITING_HUMAN` only.
5. **Board chat gating** — derive a `boardDisabledReason` in `NodeInlinePanel.vue` and
   extend `NodeInspectorDrawer.vue`'s `boardPostDisabledReason` with a pending arbitration
   card check.
6. **Tests** — Vitest specs added before implementation (Red), then implementation (Green).

## Files

| Action | Path |
| --- | --- |
| Modify | `web/src/api/types.ts` |
| Modify | `web/src/components/DecisionCardItem.vue` |
| Modify | `web/src/components/NodeInlinePanel.vue` |
| Modify | `web/src/components/NodeInspectorDrawer.vue` |
| Modify | `web/src/components/DagCanvas.vue` |
| Modify | `web/src/components/DecisionCardItem.spec.ts` |
| Modify | `web/src/components/DagCanvas.spec.ts` |

## Test IDs introduced

- `arbitration-card-<card_id>`
- `arbitration-status-<card_id>`
- `arbitration-qc-summary-<card_id>`
- `arbitration-verdict-<card_id>-expert1|expert2`
- `arbitration-evidence-<card_id>-expert1|expert2`
- `arbitration-action-<card_id>-approve_e2|adopt_expert1|adopt_expert2|clarify_and_rework`
- `arbitration-answer-<card_id>`
- `arbitration-submit-clarify-<card_id>`
- `arbitration-answer-required-<card_id>`

## Verification

- `cd web && npm run typecheck`
- `cd web && npx vitest run src/components/DecisionCardItem.spec.ts src/components/DagCanvas.spec.ts`
- `cd web && npx vitest run`
- `cd web && npm run build`
- `go run ./scripts/check-go-quality.go` (no Go changes, still part of the quality gate)
