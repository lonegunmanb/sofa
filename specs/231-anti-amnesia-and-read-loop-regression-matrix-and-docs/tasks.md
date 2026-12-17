# Slice 231 — Tasks

## Phase 1 — Spec-First Artifacts
- [x] T001 Create `spec.md`, `plan.md`, and `tasks.md` under `specs/231-anti-amnesia-and-read-loop-regression-matrix-and-docs/`

## Phase 2 — Regression Matrix (Red -> Green -> Refactor)
- [x] T002 Create `internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go` with shared test harness helpers (real temp Git repo, scripted session/opener, host runner wiring, daemon log harness)
- [x] T003 Implement scenario 1: rotating read-only circuit breaker, 25–34 budget warnings, call-36 denial, append-only prompt prefix
- [x] T004 Implement scenario 2: post-commit stall detection plus zero false kills for docs-only/artifacts-only tasks
- [x] T005 Implement scenario 3: backdoor fast-deny without probation loss, verifier refill once per snapshot, probation exhaustion, unauthorized/empty write refill checks
- [x] T006 Implement scenario 4: same-turn silent compaction reinjection once with modified-file invalidation
- [x] T007 Implement scenario 5: 80% watermark handoff, 10 KiB coordinates intact, old session close, fresh session prompt with git diff stat, `LiveSessionRegistry` new session ID
- [x] T008 Implement scenario 6: 40,000 reasoning deltas (>20 MiB) followed by tool events and `sofa_complete_work`; archived JSONL contains all tool/assistant events
- [x] T009 Implement scenario 7: empty-worktree handoff diary-only success with zero no-change checkpoints; draining `sofa_complete_work` short-circuit without a second session
- [x] T010 Implement scenario 8: concurrent four-tool pending-advisory single consumption and stale-generation late high-water sample ignored
- [x] T011 Implement scenario 9: subagent 180K -> 12K mixed usage never triggers false compaction reinjection
- [x] T012 Implement scenario 10: BLIND two-strike controlled preemption with zero retries and deduplicated next-turn deny feedback
- [x] T013 Run `go test ./internal/worker/runner/... -count=1` and ensure all new scenarios pass

## Phase 3 — Documentation
- [x] T014 Update `docs/hcl-contract.md` with `context_window`, `auto_compact_token_limit`, and `read_only_call_cap` contracts for `worker`/`dynamic_worker`/`serialized_worker`/`qc`
- [x] T015 Update `AGENTS.md` Section 1 with the Stage 12b `docs/stage12b/` source-of-truth index

## Phase 4 — Verification & Summary
- [x] T016 Run `go run ./cmd/hookspurity ./nib/... ./internal/... ./cmd/... ./pkg/...`
- [x] T017 Run `go run ./scripts/check-go-quality.go`
- [x] T018 Run `go test ./nib/... ./internal/session/... ./internal/worker/... ./internal/legacy/worker/daemon/... -count=1`
- [x] T019 Run all four plugin test suites (`codex`, `copilot` Go; `claude`, `agy` Python)
- [x] T020 Write `specs/231-anti-amnesia-and-read-loop-regression-matrix-and-docs/summary.md`
- [x] T021 Write `/.sofa/artifacts/summary.md`
- [x] T022 Resolve QC-001..QC-006 by verifying countdown values and prompt history (scenario 1), independent untracked-doc and artifact-only controls (scenario 2), production `onEvent` compaction delivery with explicit high-water reset and inferred-drop dedup (scenario 4), four-section handoff prompt diff-stat ordering (scenario 5), archived JSONL frame contents (scenario 6), and WorkerRunner -> Gatekeeper review during draining (scenario 7B)
