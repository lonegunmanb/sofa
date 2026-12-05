# Implementation Plan: Decision Card Self-Contained Brief, Ticketed Sandbox Widget & Multi-Question Forms

**Feature**: `specs/081a-webui-decision-card-brief-widget-and-forms`
**Branch**: `081a-webui-decision-card-brief-widget-and-forms`
**Blueprint**: `docs/stage6/081a-webui-decision-card-brief-widget-and-forms.md`

## Technical Context

- **Language/Runtime**: TypeScript + Vue 3 `<script setup>` SFC under `web/`, Vitest + Vue Test Utils.
- **Backend contract (already shipped by 080a/080b, read but not modified)**:
  - `GET /api/v1/decisions/{id}?run=<run_id>&node=<node_addr>` → `decisionCardView`.
  - `POST /api/v1/runs/{run_id}/decisions/{card_id}/widget-ticket?node_addr=<addr>` →
    `{ticket, expires_at}`.
  - `GET /api/v1/runs/{run_id}/decisions/{card_id}/widget?ticket=<ticket>` → untrusted HTML with
    `ArtifactPreviewCSP` and `Referrer-Policy: no-referrer`.
  - `GET /api/v1/decisions?run_id=&status=&namespace=&category=&tag=&priority=&exclude_widgets=`.
- **Files touched (exactly four + this spec directory)**:
  - `web/src/api/types.ts`
  - `web/src/api/client.ts`
  - `web/src/components/DecisionCardItem.vue`
  - `web/src/components/DecisionCardItem.spec.ts`
- **No new dependencies**. No router/view changes. No Go changes.

## Design Decisions

1. **Additive typing.** Every new `DecisionCard` field is optional so existing fixtures/consumers keep
   compiling; the wire names are copied from `internal/actor/node/types.go` and
   `internal/server/handlers.go`.
2. **Two rendering paths inside one component.** `questions.length > 0` selects the structured form;
   otherwise the frozen 060e template is rendered unchanged (same `data-testid`s and payloads).
3. **Widget lifecycle.** `shouldMountIframe = hasWidget && expanded && visible !== false`; a monotonic
   `ticketReqSeq` discards stale mints; collapsing clears `widgetSrc`, which `v-if`-unmounts the
   iframe. A single `window` `message` listener is bound on mount and removed on unmount, and every
   message is validated against `event.source === iframe.contentWindow`.
4. **Throttle.** `applyWidgetHeight` clamps to `[140, 560]`, drops deltas `< 4 px`, and drops any
   message arriving `< 150 ms` after the previous apply (checked with `Date.now()`).
5. **Fallback.** A failed/empty ticket uses `widget_html` as a `srcdoc` iframe with the same
   `sandbox="allow-scripts"` / `referrerpolicy="no-referrer"` plus an injected
   `Content-Security-Policy: default-src 'none'; connect-src 'none'` meta; otherwise a neutral
   unavailable message. `v-html` is never used.

## Constitution Check

| Principle | Verdict | Evidence |
| --- | --- | --- |
| I. Spec-First | PASS | `spec.md`, this plan, `research.md`, `data-model.md`, `contracts/`, `tasks.md` authored before code. |
| II. Strict TDD | PASS | `DecisionCardItem.spec.ts` RED cases precede implementation; RED output recorded in `tasks.md`. |
| III. Pure Core & Boundaries | PASS | UI-only change; all backend I/O stays behind the existing `client.ts` fetch helpers. |
| IV. Runtime Enforcement Over Prompt Trust | PASS | Iframe sandbox/CSP, origin+source guards, clamping and throttling are enforced in code, never prompts. |
| V. Untrusted HTML Sandboxing | PASS | `sandbox="allow-scripts"` only, `referrerpolicy="no-referrer"`, no `v-html`, no `allow-same-origin`. |
| VI. Research-First & Surgical Sizing | PASS | Real handler/type signatures read before typing; scope locked to four files. |

## File Allowlist

Production: `web/src/api/types.ts`, `web/src/api/client.ts`,
`web/src/components/DecisionCardItem.vue`.
Tests: `web/src/components/DecisionCardItem.spec.ts`.
Generated (last step only): `internal/webui/dist/**` via `go run ./scripts/build-webui.go`.

## Verification Commands

```
npm --prefix web ci
npm --prefix web test -- --run src/components/DecisionCardItem.spec.ts
npm --prefix web test -- --run
npm --prefix web run typecheck
go run ./scripts/build-webui.go
go test ./internal/webui/... ./cmd/... -count=1
gofmt -l .
go vet ./...
go test ./... -count=1
```
