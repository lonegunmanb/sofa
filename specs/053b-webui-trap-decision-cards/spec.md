# Feature Specification — 053b WebUI trap decision cards & after-step progress

## Purpose

Stage 5 `053` §3.2 delivers the dashboard half of the `human_approval` removal. Slice `053a`
already removed the legacy backend, CLI, and examples. The Vue 3 dashboard still renders the
removed `human_approval` card and cannot drive the two cards the backend actually raises:
`trap_human` (multi-option + `require_feedback`) and `trap_pr_closed` (closed PR without merge).

This slice makes the dashboard a first-class client of the trap decision API and surfaces the
`after` chain progress the RunActor already publishes through `after_steps`.

## Scope

In scope:

- `web/src/api/types.ts` — typed `trap_human` / `trap_pr_closed` card kinds, `TrapOption`,
  `trap_type` / `trap_name` / `trap_options`, the trimmed respond payload, and the published
  `after_steps` records (both the REST view and the richer run summary record).
- `web/src/components/DecisionCardItem.vue` — trap option rendering, required-feedback gating,
  closed-PR context with explicit rework/abort actions, artifact previews reused unchanged.
- `web/src/components/NodeInspectorDrawer.vue` — selected node `after_steps` panel.
- `web/src/views/DecisionsView.vue` — heading copy no longer advertises version-bound approvals.
- `web/src/__tests__/**` — Vitest coverage; stale `human_approval` fixtures migrated.
- `internal/webui/dist/**` — rebuilt embedded assets.

Out of scope: Go backend/CLI behavior (delivered by `053a`), new REST endpoints, new
dependencies, and any change to the sandboxed preview components.

## User stories

### US1 — `trap "human"` multi-option card

As an operator, I want each `trap_options` entry rendered with its label and answer id, so the
answer I choose is exactly the option the plan declared.

**Given** a PENDING `trap_human` card with `trap_options = [{id: "approve", label: "Approve"},
{id: "rework", label: "Rework", require_feedback: true}]`
**When** the card renders
**Then** both options render as labelled choices carrying their ids
**And** submitting sends `{selected_option: "<id>", answer_text: "..."}` with no legacy
`approved` / `returned_upstream` / `return_fallback` fields.

### US2 — `require_feedback` blocks an empty answer

**Given** the selected option declares `require_feedback = true`
**When** the feedback textarea is blank
**Then** the submit button is disabled and an inline required hint is shown
**When** non-blank feedback is entered
**Then** submit is enabled and the feedback is sent as `answer_text`.

### US3 — Bound artifacts stay safely previewable

**Given** a trap card bound to HTML and text artifacts
**When** the operator opens them
**Then** HTML renders only through `ArtifactSandboxPreview` (no `allow-same-origin`) and text
through `ArtifactTextPreview`; no new preview path is introduced.

### US4 — Closed PR intervention

**Given** a PENDING `trap_pr_closed` card whose question carries the PR number/link
**When** the card renders
**Then** the closed PR context is prominent, the link is rendered as an external link
**And** two explicit actions exist: continue rework (`continue_rework`) and abort run
(`abort_run`), each submitting its `selected_option` with an optional note.

### US5 — After-step progress in the inspector

**Given** the selected node publishes `after_steps`
**When** the inspector renders
**Then** the steps appear in plan order with address, kind, status badge, and the current
polling/wait summary: armed timer deadline (with remaining time), poll cadence and in-flight
state, awaiting-human card id, last observed upstream state, and errors.

## Acceptance

- `npm --prefix web run typecheck` passes.
- `npm --prefix web test -- --run` passes, including the new trap-card suite.
- `go run ./scripts/build-webui.go` regenerates `internal/webui/dist` so the served dashboard
  matches the source.
