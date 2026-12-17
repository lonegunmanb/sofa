# Slice 231 — Summary

## What Changed

- Added `internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go` (`package runner_test`) with a 10-scenario end-to-end regression matrix binding `WorkerRunner`, `GitWorkspaceProbe` (real temporary Git repositories), `nib/session` gates, `LiveSessionRegistry`, `SofaNodeExecutor`, and the daemon `nodeLogPipeline`.
- Every scenario is an independent `TestAntiAmnesia...` function of at most 65 lines, with shared real-Git, session/opener, host-runner, and daemon-stub helpers kept file-private.
- Updated `docs/hcl-contract.md` with the Stage 12b `context_window`, `auto_compact_token_limit`, and `read_only_call_cap` contracts for `worker`, `dynamic_worker`, `serialized_worker` elements, and `qc` (positive-integer validation, omitted/null -> 0 runtime default, `auto_compact_token_limit <= context_window`, heterogeneous-model QC non-inheritance, read-only role quota exemption, and rejection of `read_only_call_cap` in `qc`).
- Updated `AGENTS.md` Section 1 `Sources of Truth` with the Stage 12b (`219`–`231`) blueprint and design-document index.
- No production Go code, `.golangci.yml`, Actors, TLA+ models, or `nib/session` production files were modified.

## Regression Matrix Coverage

1. `TestAntiAmnesiaScenario01RotatingReadCircuitBreakerAppendOnly` — real host `WorkerRunner` + `GitWorkspaceProbe`, rotating `sed`/`rg`/`sed`/`git status` reads; exact remaining countdowns `10/35` through `1/35` on calls 25–34, call 36 hard-denied at `0/35`, the task prompt matched against an independent constant, and the recorded prompt history verified unchanged after warnings and denial.
2. `TestAntiAmnesiaScenario02PostCommitStallAndZeroFalseKills` — `.md` edit + checkpoint advancing commit, cap 35 with call 36 denied, verifier refill, 60 no-change calls raise the post-commit stall warning; separate fresh-gate controls prove untracked `specs/demo/spec.md` and artifact-only `artifactsDir/summary.md` edits each independently refill the drained quota, reset `calls_since_last_mutation`, avoid stall warnings, fabricate no Git commits, and never preempt (artifact-only leaves Git clean).
3. `TestAntiAmnesiaScenario03BackdoorProbationVerifierAndWrites` — `cd pkg && sed` backdoor denied without spending probation; first verifier refills +15 once per snapshot; second verifier at same snapshot refills 0; two probation passes exhaust EXEC; unauthorized/empty writes do not refill; legal workspace mutation refills to 35.
4. `TestAntiAmnesiaScenario04CompactionRaceAndModifiedFileInvalidation` — runs through `session.RunWorkPhase` so the production `onEvent` emitter performs compaction detection and reinjection; the explicit `CompactionCompleted` path resets high-water before the `35K` sample and the inferred-drop path deduplicates the late receipt. Real tool hooks observe exactly one physical fact snapshot with modified `a.go` under `[MODIFIED SINCE LAST READ]` and unchanged `b.go` marked already read.
5. `TestAntiAmnesiaScenario05WatermarkHandoffLiveSessionRegistry` — `128000/115200` window reaches 93K in one turn, read becomes checkpoint-gated, and the fresh session prompt is checked section-by-section: exact original goal, full 10 KiB coordinate diary, `git diff --stat` containing `internal/app.go |` before `Recent Commits`, and a non-empty clean workspace-status section; old session aborts/closes and `LiveSessionRegistry.Resolve("work")` reports the new session ID.
6. `TestAntiAmnesiaScenario06ReasoningFloodLogArchive` — daemon + `SofaNodeExecutor` emits 40,000 x 600-byte `assistant_reasoning_delta` events (>20 MiB), triggers the 4 MiB reasoning sub-quota marker, and archives all `tool_execution_start`, `tool_shell_output`, `tool_execution_complete`, and `assistant_message` frames with their call ID, tool name, text, and session attribution intact.
7. `TestAntiAmnesiaScenario07EmptyWorktreeHandoffAndDrainingComplete` — diary-only checkpoint during 80% draining on a clean worktree succeeds with `ConsecutiveNoChangeCheckpoints == 0` and rotates; `sofa_complete_work` during draining passes a checkpoint-gated read, completes through `WorkerRunner`, reaches an observable Gatekeeper review, and opens exactly one work session.
8. `TestAntiAmnesiaScenario08ConcurrentAdvisoryAndStaleGeneration` — four concurrent `PreToolUse` writes consume the buffered advisory exactly once; after `AdvanceGeneration()` a stale `gen=1`, `FillRatio=0.91` sample is ignored and handoff draining stays false.
9. `TestAntiAmnesiaScenario09SubagentMixedUsageNoFalseCompaction` — interleaved subagent `180K -> 12K` pressure/usage samples never trigger a false silent-compaction reinjection; a genuine main-session drop still triggers it.
10. `TestAntiAmnesiaScenario10BlindDenyTwoStrikePreemption` — `DENY_FEEDBACK_MODE_BLIND` at zero tokens preempts after two blind denies, keeps the same session open (no model-error retry), and delivers the deduplicated `[HARNESS GATE FEEDBACK]` deny reason once on the next turn.

## QC Repair Round

QC-001 through QC-006 are addressed in the same test file without production-code changes:

- QC-001: Scenario 1 now asserts the exact `10/35`..`1/35` remaining values, the `0/35` denial, the independently defined task prompt, and unchanged recorded prompt history after warnings and denial.
- QC-002: Scenario 2 now runs separate fresh-gate untracked-document and artifact-only controls that drain the read quota, prove each edit alone refills it, verify the mutation counter reset, avoid synthetic Git commits, and detect stall warnings/preemption.
- QC-003: Scenario 4 drives the production `newWorkSessionEmitter` via `session.RunWorkPhase` and scripted `onEvent`, checking explicit-receipt high-water reset before the low sample and inferred-drop late-receipt dedup through real tool hooks.
- QC-004: Scenario 5 verifies all four handoff prompt sections and confirms `internal/app.go |` appears inside `DiffStat` before `Recent Commits`, alongside the full diary and original goal.
- QC-005: Scenario 7B runs through `WorkerRunner`, verifies the draining read gate, and observes the Gatekeeper phase with exactly one work session opened.
- QC-006: Scenario 6 decodes the archived JSONL tool and assistant frames and asserts the scripted call ID, tool name, shell output, completion text, final answer, and session attribution.

## Verification Evidence

| Command | Result |
| --- | --- |
| `go test ./internal/worker/runner/ -run 'TestAntiAmnesia' -count=1` | `ok` (1.013s, all 10 scenarios) |
| `gofmt -l internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go` | no output |
| `go vet ./internal/worker/runner/...` | exit 0 |
| `go run ./cmd/hookspurity ./nib/... ./internal/... ./cmd/... ./pkg/...` | exit 0 |
| `go run ./scripts/check-go-quality.go` | exit 0 (all packages ok, incl. `internal/worker/runner`) |
| `go test ./nib/... ./internal/session/... ./internal/worker/... ./internal/legacy/worker/daemon/... -count=1` | all packages `ok` |
| `(cd plugins/sofa-harness-codex && go test ./... -count=1)` | all packages `ok` |
| `(cd plugins/sofa-harness-copilot && go test ./... -count=1)` | all packages `ok` |
| `(cd plugins/sofa-harness-claude && uv run pytest)` | 129 passed |
| `(cd plugins/sofa-harness-agy && uv run pytest)` | 41 passed |

## Constraints Respected

- No formal Actor or TLA+ model changes; no `--force` / `SOFA_TLA_FORCE=1`.
- No relaxation of `.golangci.yml`; no `//nolint` additions.
- `nib/session` production files untouched (zero Git / `os/exec` / `sofa/internal` / HCL imports).
- No `git add`/`commit`/`push`/`checkout`/`reset`/`clean` executed in `/workspace`; test Git operations run only in test temporary directories.
