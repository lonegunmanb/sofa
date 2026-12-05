# Feature Specification: 060e — WebUI `DecisionCardItem` "Other (Custom answer)" + answered-state read-only summary

**Feature Branch**: `060e-webui-decision-card-custom-answer`
**Depends on**: Stage 5 (`055`) — physically orthogonal to `060b`/`060c`/`060d`
**Blueprint**: `docs/stage6/060e-webui-decision-card-custom-answer.md`

## 1. User stories

### US1 — Custom answer for non-trap decision cards (P0)

As an operator facing a `request_decision` / `pause_for_human` card with declared options, I can
pick `Other (Custom answer)` as the final radio option and submit free-form text. The platform
then forwards a pure custom answer (`selected_option` absent, `answer_text` present) which the
existing `NodeActor.SubmitDecision` branch already injects as
`Human response (<question>): <answer_text>`.

- The custom option uses the sentinel `__sofa_custom__` and
  `data-testid="decision-option-custom-${card.card_id}"` with label testid
  `decision-option-custom-label-${card.card_id}`.
- Existing default pre-selection (recommended option, else first option) is preserved.
- Submitting while the custom option is selected with blank text is blocked and the hint
  `Please enter your custom answer before submitting.`
  (`data-testid="custom-answer-required-${card.card_id}"`) is shown.
- Selecting a declared option keeps the current payload semantics
  (`selected_option` + optional `answer_text`).

### US2 — Trap determinism red line (P0)

As the host `after` chain owner I need `trap_human` / `trap_pr_closed` routing by declared
`trap_options[].id` to stay byte-for-byte unchanged: the custom option and the custom-required
hint MUST NEVER render for a trap card, and the existing `require_feedback` validation MUST keep
blocking submission.

### US3 — Answered / invalidated read-only summary (P0)

As an operator reviewing a card that another human already answered I see a read-only summary
instead of a submit form:

- `ANSWERED` with a non-empty `selected_option`: show the declared option label/ID plus any
  `answer_text` (`data-testid="decision-answered-summary-${card.card_id}"`).
- `ANSWERED` with empty `selected_option` and non-empty `answer_text`: show an explicit
  `Custom answer` badge plus the text (same testid).
- `INVALIDATED` with a non-empty `invalidated_reason`: show that reason
  (`data-testid="decision-invalidated-summary-${card.card_id}"`).
- Artifact preview / link rendering stays untouched.

## 2. Invariants

1. `CUSTOM_OPTION_ID === '__sofa_custom__'` never leaks into a trap payload; trap cards never
   render the custom option or custom hint. Custom mode is a UI-only flag (`customSelected`),
   NOT equality on the selection string, so a declared option whose id literally equals
   `__sofa_custom__` stays a routable declared choice (blueprint §3.1).
2. `canSubmit` is `false` whenever the custom option is selected and `answerText.trim()` is empty.
3. A custom submission emits `selected_option: undefined` and `answer_text: answerText.trim()`,
   preserving `run_id` / `node_addr`.
4. A declared-option submission keeps the existing payload shape, including the untrimmed
   `answer_text` used by trap feedback, and preserves the user's surrounding whitespace.
5. `RespondDecisionPayload` stays compatible (`selected_option?: string`); the emit signature is
   unchanged.
6. No backend, API client (`web/src/api/*`), view, drawer, or other slice file changes.

## 3. Acceptance scenarios

1. `request_decision` with `options: ['Option A', 'Option B']`, `recommended: 'Option A'`:
   default selects `Option A`; switching to the custom option disables submit and shows the
   required hint; entering `Neither A nor B; use streaming parser` enables submit; the emitted
   payload has `selected_option === undefined` and the exact trimmed text.
2. `trap_human` with `approve` / `reject` `trap_options`: the custom option is absent and the
   existing `require_feedback` validation still blocks an empty reason.
3. `ANSWERED` cards render the summary and no submit form; both the declared-option and pure
   custom-answer shapes render correctly; `INVALIDATED` renders its reason.
4. A card declaring a literal `__sofa_custom__` option: the declared radio and the custom radio
   are independently selectable, the declared choice submits `selected_option:
   '__sofa_custom__'`, and the custom choice still requires (and trims) free-form text.
5. Whitespace invariants: whitespace-only custom text keeps submit disabled and emits nothing;
   padded custom text is trimmed; padded declared-option notes are preserved verbatim.

## 4. Out of scope

- Backend `NodeActor` / Go changes (already natively supports pure custom answers).
- `web/src/api/types.ts`, `web/src/api/client.ts`, `DecisionsView.vue`,
  `NodeInspectorDrawer.vue`, `NodeInlinePanel.vue`, and any other Stage 6 slice.
- Multi-question `answers` map rendering (`081a`).
