# Tasks — Issue #62 Codex Tool Observability

## Phase 1 — Spec-First

- [x] T001 Author `spec.md` with user stories, requirements, and acceptance
      scenarios.
- [x] T002 Author `plan.md` with the constitution check, technical approach, and
      test strategy.
- [x] T003 Author this `tasks.md` before production edits.

## Phase 2 — Red

- [x] T004 Add failing tests for command start rendering across string, array,
      and object shapes with cwd.
- [x] T005 Add failing tests for `outputDelta` to `TOOL_SHELL_OUTPUT` and
      secret scrubbing.
- [x] T006 Add failing tests for completion exit code, failure reporting, and
      no-duplicate aggregate fallback.
- [x] T007 Add failing tests for file-change summaries and MCP argument
      summaries.
- [x] T008 Run the new tests and confirm they fail for the expected missing
      behavior.

## Phase 3 — Green

- [x] T009 Extend `appserver.ThreadItem` and output-delta notification structs.
- [x] T010 Add the local secret scrubber and session secret registration.
- [x] T011 Implement command normalization, readable rendering, and
      `arguments_json` population.
- [x] T012 Implement file-change parsing/summary and MCP argument summary.
- [x] T013 Implement live output delta forwarding.
- [x] T014 Implement completion exit-code/failure reporting and aggregate
      fallback without duplicates.
- [x] T015 Re-run the focused tests until green.

## Phase 4 — Verify and Handoff

- [x] T016 Verify the runtime/daemon `LogEvent` projection and document that no
      host change is required.
- [x] T017 Run `(cd plugins/sofa-harness-codex && go test -race -count=1 ./...)`.
- [x] T018 Run `go run ./scripts/check-go-quality.go`.
- [x] T019 Tick every task and write the concise change summary to
      `/.sofa/artifacts/summary.md`.
