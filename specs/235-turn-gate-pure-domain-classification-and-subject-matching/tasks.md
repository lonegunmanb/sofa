# Slice 235 Tasks

All tasks are TDD-ordered. Marked complete after verification.

- [x] T001 Write spec/plan/tasks with Old-Path Parity Table before production edits.
- [x] T002 Add failing tests for category merge precedence and fail-closed unknown tools (`policy_test.go`).
- [x] T003 Add failing tests for graded `ReadOnlyExecMode` three modes, MCP whitelist, WRITE hard deny, subagent bucket, and pause gate (`policy_test.go`).
- [x] T004 Add failing tests for shell string/`[]string` unwrapping, path/patch/changes normalization, web_search/MCP subjects, and canonical JSON hashing (`correlate_test.go`).
- [x] T005 Add failing tests for Tier-1 `tool_call_id` short-circuit with truncated/empty args, Tier-2 dual `ModifiedArgumentsJson` binding, unique empty-subject `STREAM_START` fallback, and zero stealing for concurrent differing calls (`correlate_test.go`).
- [x] T006 Add failing tests for four-condition orphan reclaim including `ExpectsStreamStart=false` immunity and same-step immunity, plus dual-channel escalation quota rollback (`policy_test.go`).
- [x] T007 Add failing tests for bounded META exemption, advisory single consumption, `!SupportsPostToolContext` preservation, and generic handoff guidance (`policy_test.go`).
- [x] T008 Implement `types.go` pure value types/enums and slice-clone helpers.
- [x] T009 Implement `manifest.go` category merge, manifest lookup, barrier policy, read-only/subagent/pause/META policies.
- [x] T010 Implement `subject.go` canonical family, shell unwrapping, path/patch/changes extraction, web/MCP subjects, JSON SHA-256.
- [x] T011 Implement `correlate.go` Tier-1/Tier-2/unique-fallback/no-steal correlation and modified-argument dual binding.
- [x] T012 Implement `policy.go` orphan reclaim, quota rollback, META bounded exemption, advisory consumption/preservation, handoff guidance.
- [x] T013 Verify `go test -race -count=1 ./nib/session/gen/turngate/domain/...` and `golangci-lint run ./nib/session/gen/turngate/domain/...`.
- [x] T014 Verify `go run ./cmd/hookspurity ./nib/session/gen/turngate/domain/...` and `go run ./cmd/nibboundary ./nib/...`.
- [x] T015 Write `/.sofa/artifacts/summary.md` with Production Wiring and Rerun & Compat Tests and tick all tasks `[x]`.
