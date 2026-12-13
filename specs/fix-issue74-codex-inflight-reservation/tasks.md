# Tasks: Recover Stale Codex Tool Reservations

**Input**: Design documents from `specs/fix-issue74-codex-inflight-reservation/`

## Phase 1: Foundational

- [x] T001 Confirm the `Approved Tool Lifecycle.tool-call ID` and terminal-state rules from
  `data-model.md` are represented by existing runtime and Codex data structures; no schema change
  required.

## Phase 2: User Story 1 - Completed Codex tools release their reservation (Priority: P1)

**Goal**: Completion events release matching same-turn gate reservations.

**Independent Test**: A pre-approved call followed only by a completion event leaves zero active
tools and permits a handoff.

- [x] T002 [US1] Add a failing runtime bridge regression in `nib/harness/runtime/bridge_test.go`
  that emits `tool_execution_complete` without a post hook and observes terminal hook recovery.
- [x] T003 [US1] Reconcile `EventToolExecutionComplete` idempotently in
  `nib/harness/runtime/client.go` before forwarding the event.
- [x] T004 [US1] Verify the `Gate Reservation` identified-reservation transition from
  `data-model.md` through `internal/session/issue74_inflight_test.go`.

## Phase 3: User Story 2 - Interrupted Codex tools are paired (Priority: P1)

**Goal**: Every approved Codex call receives a terminal failure if normal hooks disappear.

**Independent Test**: A call allowed by the host but left outstanding at turn completion emits one
failed post-use frame and no frame is emitted for denied calls.

- [x] T005 [P] [US2] Add a failing failure-hook bridge test in
  `plugins/sofa-harness-codex/internal/bridge/bridge_test.go`.
- [x] T006 [P] [US2] Add a failing turn-end fallback test in
  `plugins/sofa-harness-codex/internal/server/server_test.go`.
- [x] T007 [US2] Track approved Codex call IDs and terminal observations in
  `plugins/sofa-harness-codex/internal/server/server.go`.
- [x] T008 [US2] Handle the defensive `PostToolUseFailure` payload in
  `plugins/sofa-harness-codex/internal/bridge/hook.go` (config declaration was dropped because the
  bundled Codex 0.174.0 binary does not implement that hook).
- [x] T009 [US2] Synthesize failed post-use notifications for unresolved approved calls before
  returning a turn result in `plugins/sofa-harness-codex/internal/server/server.go`.

## Phase 4: User Story 3 - Stale-state recovery is explainable (Priority: P2)

**Goal**: The blocked model receives actionable same-session recovery guidance.

**Independent Test**: A stale reservation causes the handoff rejection to mention ending the current
turn without tools.

- [x] T010 [US3] Add a failing stale-handoff rejection assertion in
  `internal/session/issue74_inflight_test.go`.
- [x] T011 [US3] Extend the concurrency handoff rejection in `nib/session/gates.go`.

## Phase 5: Polish & Verification

- [x] T012 Run `gofmt`, targeted Red/Green tests, and package tests listed in
  `specs/fix-issue74-codex-inflight-reservation/quickstart.md`.
- [x] T013 Run `go vet ./...`, `go run scripts/check-go-quality.go`, secret scanning, and
  `codeql_checker`; resolve all related findings.
- [x] T014 Review the final diff and update completed task boxes in this file.

## Dependencies & Execution Order

- Phase 2 and Phase 3 tests can be developed in parallel after T001.
- T003 must precede T004.
- T007–T009 depend on T005 and T006.
- Phase 4 is independent after the existing rejection path is identified.
- Phase 5 depends on all user stories.

## Parallel Opportunities

- T002, T005, T006, and T010 exercise separate modules and can be authored in parallel.
- Runtime event recovery and Codex lifecycle accounting are independently testable.

## Implementation Strategy

Deliver User Story 1 first to protect all harnesses from missing post hooks, then complete Codex
pairing for User Story 2, and finish with the User Story 3 fallback guidance.
