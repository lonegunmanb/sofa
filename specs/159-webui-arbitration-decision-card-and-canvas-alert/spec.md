# Spec — Slice 159: Web UI arbitration decision card and canvas alert

**Blueprint**: `docs/stage10/159-webui-arbitration-decision-card-and-canvas-alert.md`
**Parent design**: `docs/stage10/qc-duo-review-arbitration-design.md` §7
**Prerequisite**: slice `157` (`NodeActor` exposes `kind: "arbitration"` plus the `arbitration` context)

## User stories

### US1 — Three-party divergence summary

An operator facing a `duo_review` split sees, inside the same decision card surface:
the original QC rejection (`qc_summary` + `failed_criteria`), and both `expert1` / `expert2`
opinions side by side with verdict badge, failed criteria, `file:line` evidence,
`remediation_plan`, and `summary`. A status label distinguishes a split verdict
(`verdict_conflict` / `criteria_mismatch`) from a 2:1 QC-override confirmation.

**Acceptance**
- `kind: 'arbitration'` cards render through `DecisionCardItem.vue` in every mount point
  (`NodeInlinePanel.vue`, `NodeInspectorDrawer.vue`, `DecisionsView.vue`) without new props.
- `qc_summary`, `failed_criteria`, both expert opinions and their evidence render.
- `is_override_confirm: true` renders the override-confirmation label.

### US2 — One-click ruling actions

**Acceptance**
- Split cards expose four actions: `approve_e2`, `adopt_expert1`, `adopt_expert2`,
  `clarify_and_rework`.
- Override-confirmation cards expose only `approve_e2` and `clarify_and_rework`.
- Every action reuses `POST /api/v1/decisions/{id}/respond` through the existing `respond`
  emit with `{ selected_option, answer_text }`; no `feedback` field is invented.
- `clarify_and_rework` expands a required textarea: submit stays disabled while blank,
  shows a hint, and submits `answer_text` verbatim once filled.
- The free-text "Other (Custom answer)" switch (`useCustomAnswer`) is never offered for
  `arbitration` cards.

### US3 — Board chat disabled while an arbitration card is pending

While a `PENDING` `arbitration` card exists for the node, the bottom board chat input in
`NodeInlinePanel.vue` and `NodeInspectorDrawer.vue` is disabled with an explicit reason,
matching the `trap_human` / `trap_pr_closed` behaviour, so an operator cannot post a free
message that the backend answers with 409.

### US4 — Canvas `WAITING_HUMAN` always at 100% brightness

In `DagCanvas.vue`, a search-state (`normalizedQuery` non-empty) node with status
`WAITING_HUMAN` is exempted from search dimming and keeps `is-hot-live`, while `RUNNING` /
`FAILED` nodes stay `is-dimmed-search` so existing behaviour is preserved.

## Out of scope

- Zero Go backend or HTTP API changes; zero new Actors.
- No change to the rendering of `request_decision`, `pause_for_human`, `trap_human`,
  `trap_pr_closed` cards.
