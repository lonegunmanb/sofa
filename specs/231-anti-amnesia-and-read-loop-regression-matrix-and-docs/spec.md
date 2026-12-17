# Slice 231 — Anti-Amnesia and Read-Loop Regression Matrix and Docs

## Overview

Stage 12b added two orthogonal guards to the Worker execution path: (1) host-controlled
context-watermark handoff plus passive-compaction physical fact reinjection, and (2) a
workspace-fingerprint-bounded capped read-only token bucket with snapshot dedup, post-commit
stall watchdog, and blind-deny preemption. The individual slices have unit coverage; this slice
adds the cross-layer end-to-end regression matrix that binds `WorkerRunner`, `GitWorkspaceProbe`,
`nib/session`, `SofaWorkerExecutor`, and the daemon `nodeLogPipeline` together, and closes the
public contract documentation.

## Requirements

1. **Ten-scenario regression matrix** in
   `internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go` (`package runner_test`),
   organized as ten independent test functions, each at most 65 lines:
   1. Rotating read-only circuit breaker (`sed 1,100p -> rg foo -> sed 101,200p -> git status`)
      against a real temporary Git repository; warnings appear on calls 25–34, call 36 is denied,
      and previously emitted prompt prefixes remain byte-identical (append-only).
   2. Post-commit stall detection and zero false kills: a real `.md` mutation plus
      `sofa_checkpoint` advances the commit baseline, then 60 no-change calls cap the bucket at 35,
      deny call 36, and surface the `checkpoint_watchdog` Post-Commit Stall hard warning; a
      control task editing an untracked `specs/demo/spec.md` and writing only
      `artifactsDir/summary.md` suffers zero denials and zero false kills.
   3. Backdoor bypass, unauthorized/empty writes, and verifier farming:
      `cd pkg && sed -n '1,50p' a.go` is denied at zero tokens without spending a `ProbationPass`;
      the first `go test ./...` at a snapshot refills `+15`, a second identical verifier call at the
      same snapshot refills `0`; two unknown-command probation passes lock `EXEC`; writes outside
      `WritablePaths` or with zero byte change refill `0`; only a legal real file mutation refills
      to the full cap.
   4. Same-turn silent compaction race and modified-file invalidation: read `a.go` and `b.go`,
      modify `a.go`, emit `CompactionCompleted` immediately after a `180K -> 35K` sample; the
      physical snapshot is reinjected exactly once and marks `b.go` already read while placing
      `a.go` under `[MODIFIED SINCE LAST READ]`.
   5. 80% active watermark handoff with 16 KiB coordinates and Stage 11 live-session sync:
      `context_window = 128000` (effective `115200`, 80% `92160`); a single turn reaching
      `93000` enters `HANDOFF_DRAINING` and locks new read-only calls; `sofa_checkpoint` with a
      `10 KiB` diary of exact coordinates rotates the session, closes the old session, opens a
      fresh session whose first prompt contains the full diary without 4 KiB truncation plus
      `git diff --stat`, and `LiveSessionRegistry.Resolve("work")` reports the new `session_id`
      while the fresh session runs.
   6. 20 MiB+ reasoning flood log archive: a single node execution emits `40,000`
      `assistant_reasoning_delta` events (`> 20 MiB`) before tool events and
      `sofa_complete_work`; the archived JSONL contains 100% of `tool_execution_start`,
      `tool_shell_output`, `tool_execution_complete`, and `assistant_message` events with no loss.
   7. Second-order boundaries: an empty-worktree 80% handoff succeeds with a diary-only
      `sofa_checkpoint` and leaves `ConsecutiveNoChangeCheckpoints == 0`; calling
      `sofa_complete_work` during draining completes directly without opening a second empty
      session.
   8. Second-order concurrency: four concurrent `PreToolUse` writes with
      `supports_post_tool_context = false` consume the buffered advisory exactly once; after
      `AdvanceGeneration()` to `gen=2`, a late `gen=1` `FillRatio = 0.91` sample is silently
      ignored and `HandoffDraining()` stays false.
   9. Second-order mixed usage: a subagent `180K -> 12K` sample interleaved with main-session
      `180K` samples never triggers a false silent-compaction reinjection.
   10. Second-order blind deny: a `DENY_FEEDBACK_MODE_BLIND` harness denied twice at zero tokens
       is preempted at a turn boundary with zero model-error retries, and the next `StartTurn`
       prompt receives the deduplicated deny reason once.

2. **Local four-plugin compilation/test verification**
   - `sofa-harness-codex`: `go test ./... -count=1`
   - `sofa-harness-copilot`: `go test ./... -count=1`
   - `sofa-harness-claude`: `uv run pytest`
   - `sofa-harness-agy`: `uv run pytest`

3. **Contract documentation**
   - `docs/hcl-contract.md`: document optional `context_window`, `auto_compact_token_limit`, and
     `read_only_call_cap` for `worker`, `dynamic_worker`, and `serialized_worker`; document
     `context_window` and `auto_compact_token_limit` for `qc`, including positive-integer
     validation, `auto_compact_token_limit <= context_window`, null/omitted zero fallback, and
     heterogeneous-model QC non-inheritance.
   - `AGENTS.md`: register the Stage 12b `docs/stage12b/` (`219`–`231`) blueprint source-of-truth
     index under Section 1.

## Non-Goals / Constraints

- Do not modify production Go code unless a regression test uncovers a defect; if so, keep
  `funlen <= 80` and `gocognit <= 30` without abusing `//nolint`.
- Do not modify `.golangci.yml`, Actors, TLA+ models, or run TLC with `--force` /
  `SOFA_TLA_FORCE=1`.
- Never add `os/exec`, `sofa/internal`, `hcl`/`cty`/`golden`, or literal `"git"` to `nib/session`
  production files.
- Do not run `git add`/`commit`/`push`/`checkout`/`reset`/`clean`; only write workspace files.

## Acceptance Criteria

- All ten scenario tests exist in
  `internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go`, each function `<= 65`
  lines, and pass with `go test ./internal/worker/runner/... -count=1`.
- `go run ./cmd/hookspurity ./nib/... ./internal/... ./cmd/... ./pkg/...` passes.
- `go run ./scripts/check-go-quality.go` passes.
- `go test ./nib/... ./internal/session/... ./internal/worker/... ./internal/legacy/worker/daemon/... -count=1` passes.
- All four plugin suites pass.
- `docs/hcl-contract.md` and `AGENTS.md` contain the required contract and index updates.
- `specs/231-anti-amnesia-and-read-loop-regression-matrix-and-docs/{spec,plan,tasks,summary}.md`
  and `/.sofa/artifacts/summary.md` exist, with every task in `tasks.md` ticked `[x]`.
