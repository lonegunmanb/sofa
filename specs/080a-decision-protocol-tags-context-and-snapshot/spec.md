# Feature Specification: Decision Protocol Categories, Tags, Required Context, Widget Offload & Snapshot

**Feature Branch**: `080a-decision-protocol-tags-context-and-snapshot`
**Slice**: Stage 6 Batch 13 (3 of 3)
**Status**: Implemented
**Blueprint**: `docs/stage6/080a-decision-protocol-tags-context-and-snapshot.md` (wins over this spec on conflict)

## Problem

`sofa_request_decision` today accepts only `question`, `context` (optional), `options`, and
`recommended`. Agents therefore ship isolated questions with no machine-triageable domain, no
searchable tags, no trigger facts, and no recommended rationale. The whole `widget_html` payload
(max 256 KiB) is persisted directly inside the Dapr Actor JSON state, and every new field would
bypass the `068` known-secret scrubber. Operators answering a card cannot return structured
multi-question answers, and the re-injected wake-up text is not fenced, so a card answer can be
confused with free-form chat.

## User Scenarios

1. **Agent asks a triageable question.** The agent calls `sofa_request_decision` with a controlled
   `category`, up to three normalized `tags`, a real `context` explaining the triggering fact, and
   an optional `recommended_reason`. The call is rejected when `context` is missing or under eight
   non-whitespace runes, when `category` is unknown, when the host-only `release-gate` category is
   forged, when more than three tags are supplied, or when any size/count quota is exceeded.
2. **Operator answers a multi-question card.** A card may declare up to ten questions, each with
   options, per-option hints, and multi-select semantics. The operator submits
   `answers: {question_id: {selected_options, text}}`. Unknown question ids, options that are not
   declared, more than one selection on a single-select question, oversized notes, and fully empty
   answers are rejected without answering the card.
3. **Secrets never leak.** Every free-text decision field — question, context, recommended,
   recommended reason, widget HTML, options, option-hint keys and values, tags, and every nested
   question field — is scrubbed by the worker daemon before the outcome leaves the container.
4. **Widget HTML lives in the blob store.** A card carrying widget HTML stores the bytes once under
   `runs/{run_id}/decisions/{card_id}/widget.html` with a verified SHA-256; the persisted Actor
   state keeps only `has_widget`, `widget_blob_key`, and `widget_sha256`.
5. **The card carries objective context.** The node snapshots `node_kind`, `work_branch`,
   `commit_sha`, the newest complete checkpoint `seq` with at most three `completed` and two
   `test_evidence` entries, and the newest human board message — and never a prompt, system prompt,
   QC prompt, resolved env, or secret value.
6. **The wake-up is unambiguous.** The answered multi-question card is re-injected as exactly one
   `<human_decision_response card_id="...">` fence containing every question in declaration order.

## Functional Requirements

- **FR-1** `internal/session` exports quota constants: widget 256 KiB, question 512 B, context
  8 KiB, minimum context 8 non-whitespace runes, recommended/recommended reason 1 KiB, option 256 B,
  option hint 512 B, 16 options, 10 questions, 3 tags, answer text 16 KiB, per-question note 4 KiB.
- **FR-2** `DecisionCategory` is a controlled enum: model-settable `security`, `architecture`,
  `schema-api`, `env-compat`, `product-ux`; host-only `release-gate`.
- **FR-3** `DecisionRequest.NormalizeAndValidate(requireContext, forTrap bool) error` mutates a
  caller-owned copy: defaults a blank category to `architecture`, rejects `release-gate` unless
  `forTrap`, normalizes tags, enforces the context rule and every quota, option uniqueness,
  option-hint key membership, question-id grammar/uniqueness, and `MultiSelect` semantics.
- **FR-4** The value-receiver `DecisionRequest.Validate() error` delegates to
  `NormalizeAndValidate(false, false)` so every existing caller still compiles.
- **FR-5** `DecisionRequest.Scrub(fn func(string) string) DecisionRequest` deep-copies and scrubs
  every free-text field including nested question options and option-hint keys and values.
- **FR-6** `sofa_request_decision` requires `question`, `context`, and `category`; its schema exposes
  the new fields and enumerates only the five model-settable categories.
- **FR-7** `internal/actor/node.DecisionCard` additively carries `category`, `tags`,
  `recommended_reason`, `option_hints`, `questions`, `answers`, `has_widget`, `widget_blob_key`,
  `widget_sha256`, `snapshot`, and a `widget_html` fallback.
- **FR-8** `ReportNodeOutcome` performs widget blob I/O before acquiring the actor mutex, but only
  after a read-only fence proves the report is not an abort and matches the current epoch/lease, so a
  rejected report never writes a blob; the persisted card keeps `widget_html` empty whenever the blob
  write succeeded, and a report rejected after the write deletes the object.
- **FR-9** `DecisionContextSnapshot` is derived only from `persistedNodeState` (checkpoints,
  work-branch ledger, dispatch base SHA, board conversation), never from prompts or secrets.
- **FR-10** `RaiseTrapDecision` marks the card `release-gate`.
- **FR-11** `SubmitDecision` validates structured answers for single/multi-select questions, enforces
  the 16 KiB `MaxDecisionAnswerTextBytes` quota on the legacy top-level `answer_text` before either the
  trap or the request-decision branch persists it, and keeps the legacy single-question path for cards
  without questions.
- **FR-12** `formatDecisionInterjection` emits one fenced `<human_decision_response>` block for
  multi-question cards and retains the legacy text otherwise.

## Acceptance Criteria

1. `go test ./internal/session/... ./internal/worker/... ./internal/actor/node/... -count=1` passes,
   including the new RED-first tests listed in `tasks.md`.
2. `gofmt -l .` prints nothing; `go vet ./...` is clean; `go test ./... -count=1` is green.
3. The marshalled decision card for a card built from a dispatch whose prompt/system/QC prompt and
   sensitive values hold marker secrets contains none of those markers.
4. The persisted card created with a widget and a blob store has `has_widget=true`, a
   `runs/<run>/decisions/<card>/widget.html` key, a matching SHA-256, and an empty `widget_html`.
5. An answered two-question card produces exactly one `<human_decision_response card_id="...">`
   fence containing both questions and both answers in declaration order.
6. A legacy answer of exactly 16 KiB is accepted and one byte more is rejected with the card left
   `PENDING` and no interjection queued.
7. An aborted or stale-epoch report carrying widget HTML leaves the injected blob store empty and
   creates no decision card.

## Non-Goals

- No dashboard, REST/WebSocket, or `web/` changes (slices `080b`, `081a`, `081b`).
- No control-plane blast-radius / priority computation (slice `080b`).
- No decision code under `internal/tool/` or `internal/actor/run/`.
- No changes to trap decision semantics (`trap "human"` answers stay epoch-neutral).
