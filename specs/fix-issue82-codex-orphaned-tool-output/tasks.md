# Tasks: Recover Orphaned Codex Tool Calls After Mid-Turn Interjection

**Input**: Design documents from `specs/fix-issue82-codex-orphaned-tool-output/`

## Phase 1: Foundational

- [x] T001 Confirm existing `CorruptedHistory` status/message rules, `GateController` reservation maps,
  `sessionRecovery` reset budget, and Codex `classifyMessage`/`turn/interrupt` seams against
  `data-model.md`.

## Phase 2: User Story 1 - Mid-tool interjections never poison in-flight Codex history (Priority: P1)

**Goal**: Drain and record mid-flight interjections without injecting unsafe hook context, and
deliver them at a safe turn boundary or recovery prompt.

**Independent Test**: Reserve one non-host tool, drain an interjection from another pre-tool hook,
observe empty `AdditionalContext` plus one interjection event, and observe the text in the next
prompt or fresh-session recovery prompt.

- [x] T002 [US1] Add failing `nib/session` gate tests for deferring `PreToolUse` `AdditionalContext`
  while another non-host tool is in flight, preserving legacy single-tool/mixed-provenance output.
- [x] T003 [US1] Add a failing `nib/session` runner test proving deferred interjections are merged
  into the next turn prompt and pending mid-turn interjections survive fresh-session recovery.
- [x] T004 [US1] Add failing Codex server tests proving an interrupted in-flight tool turn settles
  before the next turn and a stale `turn/completed` cannot terminate the active turn.
- [x] T005 [US1] Implement mid-turn interjection buffering, concurrency-safe deferral, next-prompt
  merging, and recovery-prompt preservation in `nib/session/gates.go`, `runner.go`, and `recovery.go`.
- [x] T006 [US1] Implement interrupted-turn settlement and active turn-ID filtering in
  `plugins/sofa-harness-codex/internal/server/server.go`.

## Phase 3: User Story 2 - Orphaned tool-output errors recover through a fresh session (Priority: P1)

**Goal**: Classify and recover `No tool output found for tool call` with a fresh session preserving
workspace, checkpoint context, pending prompt, and pending interjections.

**Independent Test**: Reproduce an interrupted tool turn followed by the orphan error and verify a
fresh session is opened, context is preserved, the pending prompt is retried, and the phase succeeds.

- [x] T007 [US2] Add failing Codex classification tests for plain, JSON-enveloped, function-call, and
  digit-bearing orphan messages, including RPC error codes.
- [x] T008 [US2] Add a failing Codex server regression reproducing an interrupted in-flight tool turn
  followed by `No tool output found for tool call`, verifying recoverable 400 `INTERNAL` and
  bounded fresh-thread/session recovery (including clean failure past the bound).
- [x] T009 [US2] Add failing `nib/session` allowlist and recovery tests for the orphaned-tool-call
  message, including turn-zero recovery and preservation of workspace/system prompt/checkpoint
  diary/pending interjection/pending prompt.
- [x] T010 [US2] Implement orphaned-tool-output classification (HTTP 400 `INTERNAL`) before generic
  numeric/auth/transient checks in `plugins/sofa-harness-codex/internal/server/errors.go`.
- [x] T011 [US2] Add the orphaned-tool-output allowlist patterns and turn-zero orphan rule in
  `nib/session/recovery.go`.

## Phase 4: User Story 3 - Permanent failures stay permanent and recovery is bounded (Priority: P1)

**Goal**: Preserve permanent error classifications and enforce the two-reset bound cleanly.

**Independent Test**: Auth/config errors cause zero resets; three consecutive orphan errors cause
exactly two resets and surface the original error.

- [x] T012 [US3] Add failing tests asserting auth/authorization/quota/context-limit/config failures
  never reset in `nib/session` and keep permanent categories in Codex classification.
- [x] T013 [US3] Add failing tests asserting persistent orphan errors stop at two resets (three opens,
  two warnings, all sessions closed) in both `nib/session` and the Codex bounded recovery regression.
- [x] T014 [US3] Verify the reset budget and permanent-error gates with the production changes from
  T010/T011 and fix any gaps.

## Phase 5: Polish & Verification

- [x] T015 Run `gofmt`, targeted Red/Green tests, `go test ./nib/session ./internal/session -count=1`,
  and plugin `go test ./... -count=1 && go vet ./... && golangci-lint -c ../../.golangci.yml run ./...`.
- [x] T016 Run `go run ./cmd/hookspurity ./nib/... ./internal/...` and
  `go run ./scripts/check-go-quality.go`; resolve all findings.
- [x] T017 Review the final diff, update completed task boxes, and write `/.sofa/artifacts/summary.md`.

## Dependencies & Execution Order

- T001 precedes all implementation tests.
- T002–T004 are independent and should be observed failing before T005–T006.
- T007–T009 are independent and should be observed failing before T010–T011.
- T012–T013 depend on the recovery/classification tests and verify the bounds.
- Phase 5 depends on all previous phases.

## Parallel Opportunities

- Gate/recovery tests in `nib/session` and server/classification tests in the Codex plugin exercise
  disjoint modules and can be developed in parallel.

## Implementation Strategy

Deliver prevention first (deferral plus interrupted-turn settlement), then classification and
fresh-session recovery, and finish by pinning permanent-error preservation and the bounded retry
limit.
