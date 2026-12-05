# Tasks — `080a-decision-protocol-tags-context-and-snapshot`

**Legend**

- **RED** — the test task. It MUST be written and executed first and MUST fail for the reason quoted in
  the `RED failure` column before any production code for that behaviour exists.
- **GREEN** — the implementation task that makes the RED test pass with no other test weakened.
- **REFACTOR** — optional cleanup performed with the suite already green.

Recorded RED evidence from the first run of `go test ./internal/session/ -run TestRequestDecision`
after the tests were authored and before `diary.go` was touched:

```
internal/session/gates_test.go:55:15: undefined: session.DecisionCategorySecurity
internal/session/gates_test.go:120:26: outcome.DecisionRequest.Category undefined
    (type *session.DecisionRequest has no field or method Category)
internal/session/gates_test.go:180:18: undefined: session.MaxDecisionWidgetHTMLBytes
internal/session/gates_test.go:210:22: undefined: session.DecisionQuestion
```

## Phase 1 — Specification (spec-first, before any production code)

- [x] **T001** Author `spec.md` (scenarios, FRs, acceptance criteria, non-goals).
- [x] **T002** Author `plan.md` (technical context, constitution check, allowlist, complexity tracking).
- [x] **T003** Author `research.md` (validation order, host-only enforcement, redaction matrix, blob
  key/SHA design, snapshot provenance table).
- [x] **T004** Author `data-model.md` (types, wire tables, limits/constants).
- [x] **T005** Author `contracts/decision_protocol.md` (exact tool schema, rejection messages, card JSON,
  fenced wake-up example).
- [x] **T006** Author `quickstart.md` (targeted test commands).

## Phase 2 — Session protocol (RED → GREEN)

- [x] **T007 [RED]** Create `internal/session/gates_test.go` with `TestRequestDecisionRequiresContext`,
  `TestRequestDecisionCategoryAndTagsValidation`, `TestRequestDecisionRejectsOversizedWidget`,
  `TestRequestDecisionQuestionValidation`, `TestRequestDecisionSchemaAdvertisesProtocolFields`.
  → RED failure: `undefined: session.DecisionCategorySecurity`,
  `outcome.DecisionRequest.Category undefined`, `undefined: session.MaxDecisionWidgetHTMLBytes`,
  `undefined: session.DecisionQuestion`.
- [x] **T008 [GREEN]** `internal/session/diary.go`: quota constants, `DecisionCategory` + constants,
  `DecisionModelCategories`, tag/question-ID regexes, `DecisionQuestion`, extended `DecisionRequest`,
  `NormalizeDecisionTags`, `(*DecisionRequest).NormalizeAndValidate`, helpers, `Scrub`.
  → all Phase 2 tests pass.
- [x] **T009 [RED]** `TestRequestDecisionSchemaAdvertisesProtocolFields` asserts the new schema keys and
  `required: [question, context, category]` while `release-gate` is absent from `enum`.
- [x] **T010 [GREEN]** `internal/session/protocol_tools.go`: handler calls
  `NormalizeAndValidate(true, false)`; `requestDecisionSchemaJSON` extended.
- [x] **T011 [RED]** Update fixtures that build a decision payload without `context`:
  `internal/session/board_conversation_test.go`, `internal/worker/runner/runner_test.go` (2 sites),
  plus the build-tagged Tier 2 fixtures `host_sofa_gate_integration_test.go` and
  `node_integration_test.go`.
- [x] **T012 [GREEN]** Required `context` now enforced at the handler, so those fixtures pass again with
  unchanged test intent.
- [x] **T013 [REFACTOR]** Split validation helpers (`checkDecisionContext`, `checkDecisionTextBytes`,
  `validateDecisionOptions`, `validateDecisionOptionHints`, `validateQuestions`) with the suite green.

## Phase 3 — Daemon redaction (RED → GREEN)

- [x] **T014 [RED]** `internal/worker/daemon/daemon_test.go`:
  `TestScrubDecisionRequestRedactsEveryField` asserts every free-text surface (question, context,
  recommended, recommended_reason, widget_html, options, option-hint keys *and* values, and all
  `questions[]` fields) contains `redact.Placeholder` and that the original request is unmodified.
  → RED before `Scrub` existed (`dr.Scrub undefined`).
- [x] **T015 [GREEN]** `internal/worker/daemon/daemon.go`: `scrubDecisionRequest` becomes
  `scrubbed := dr.Scrub(r.Scrub); return &scrubbed` behind the nil guard.

## Phase 4 — Node actor (RED → GREEN)

- [x] **T016 [RED]** `internal/actor/node/node_test.go`: `capturingBlobStore` fake plus
  `TestReportNodeOutcomeOffloadsWidgetToBlobStore` (blob key `runs/<run>/decisions/<card>/widget.html`,
  SHA-256 match, `HasWidget=true`, empty inline `WidgetHTML`, state round-trip, nil-store fallback).
  → RED: `outcome.DecisionRequest.Category undefined` / missing card fields.
- [x] **T017 [RED]** `TestDecisionContextSnapshotExcludesPromptSecrets` — marker secrets in
  `Dispatch.Prompt`/`SystemPrompt`/`QCPrompt`/`ResolvedEnv`; snapshot provenance and byte truncation
  asserted; no marker anywhere in the marshalled card.
- [x] **T018 [RED]** `TestRaiseTrapDecisionSetsReleaseGateCategory`.
- [x] **T019 [RED]** `TestSubmitDecisionValidatesMultiQuestionAnswers` — unknown question ID, oversized
  note, undeclared option, two selections on a single-select question, all-empty answers rejected; a
  valid mixed answer succeeds and `formatDecisionInterjection` emits exactly one
  `<human_decision_response card_id="…">` fence with every question/answer in order.
- [x] **T020 [GREEN]** `internal/actor/node/types.go`: `DecisionAnswer`, `DecisionContextSnapshot`,
  additive `DecisionCard` fields, `SubmitDecisionReq.Answers`.
- [x] **T021 [GREEN]** `internal/actor/node/actor.go`: pre-lock widget offload
  (`prepareDecisionWidget`), snapshot builder (`buildDecisionSnapshotLocked`), trap
  `release-gate` category, `buildDecisionCard` new fields, deep `cloneDecisionCard`, structured
  answer validation (`validateDecisionAnswers`), `formatMultiQuestionInterjection`.
- [x] **T022 [REFACTOR]** Shared UTF-8-safe truncation helpers (`truncateDecisionText`,
  `truncateDecisionItems`) and a single deep clone path for `Tags`/`OptionHints`/`Questions`/`Answers`/
  `Snapshot`.

## Phase 5 — QC negotiation round 1 repairs

- [x] **T028 [RED]** `TestSubmitDecisionRejectsOversizedAnswerText` — legacy single-question path.
  RED failure observed: `Expected error with "node: invalid human decision submission" in chain but
  got nil.` for the 16 KiB + 1 byte answer, i.e. the declared `MaxDecisionAnswerTextBytes` quota was
  never enforced.
- [x] **T029 [GREEN]** `SubmitDecision` rejects a trimmed `answer_text` longer than
  `session.MaxDecisionAnswerTextBytes` **before** the trap/request-decision switch, returning a
  wrapped `ErrInvalidDecision` that names `answer_text` and the limit. Regression coverage asserts the
  rejected card stays `PENDING`, keeps an empty `AnswerText`, and queues no interjection.
- [x] **T030 [RED]** `TestReportNodeOutcomeSkipsWidgetUploadForRejectedReports` — aborted and
  stale-epoch subtests. RED failure observed:
  `Should be empty, but was [runs/run-widget-aborted/decisions/<card>/widget.html]` and
  `Should be empty, but was [runs/run-widget-stale/decisions/<card>/widget.html]`, i.e. rejected
  reports wrote durable blobs before the epoch/abort fence.
- [x] **T031 [GREEN]** `prepareDecisionWidget` consults the new read-only
  `decisionWidgetAcceptable` fence (abort + current epoch + current lease) before any
  `blob.Store.Put`, and the stale-epoch/stale-lease/aborted reject paths call
  `discardDecisionWidget` to delete a blob written in the residual fence-to-lock race. Blob I/O stays
  outside `a.mu`; a fenced-out report falls back to inline `widget_html`.

## Phase 6 — Verification

- [x] **T023** Targeted suite: `go test ./internal/session/... ./internal/worker/... ./internal/actor/node/... -count=1` → all `ok`.
- [x] **T024** `gofmt -l .` → no output.
- [x] **T025** `go vet ./...` → no output.
- [x] **T026** `go test ./... -count=1` → 55 packages `ok`, exit 0.
- [x] **T027** Gate output recorded in `plan.md`; contract schema regenerated from the delivered
  `requestDecisionSchemaJSON` so it matches byte-for-byte.
