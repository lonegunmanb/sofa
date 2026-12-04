# Tasks: `merge.strategy` options

All tasks are ordered RED → GREEN. `[x]` means completed and verified.

## Phase 1 — Schema (Story 2)

- [x] T001 RED: `internal/merge/spec/schema_test.go` — table test proving
      `strategy = "rebase" | "merge" | "squash"` and omitted (default `"rebase"`) plan
      successfully, and `"fast-forward"` fails with
      `strategy must be one of "rebase", "merge", or "squash"`.
- [x] T002 GREEN: `internal/merge/spec/schema.go` — whitelist the three values, keep the
      `"rebase"` default, emit the exact error text.

## Phase 2 — Git adapter (Story 1, Story 3)

- [x] T003 RED: `internal/git/cli_integration_test.go` — `TestCLIAdapterIntegrateCandidateIntegration`
      covering rebase (linear HEAD), merge (2 parents), merge conflict (clean worktree),
      squash (3 commits → 1 single-parent commit with full content), squash conflict
      (clean worktree).
- [x] T004 GREEN: `internal/git/adapter.go` — `MergeStrategy`, `StrategyRebase/Merge/Squash`,
      `NormalizeMergeStrategy`, and `IntegrateCandidate` on `Adapter`.
- [x] T005 GREEN: `internal/git/cli.go` — implement `IntegrateCandidate` for
      rebase/merge/squash, conflict collection and cleanup, deterministic squash commit;
      `RebaseCandidate` delegates with `StrategyRebase`.
- [x] T006 GREEN: test fakes in `internal/action/runtime`, `internal/checkpoint`,
      `internal/actor/run`, `internal/worker/daemon`, `internal/worker/runner` implement
      `IntegrateCandidate` (delegating to their existing behavior).

## Phase 3 — Runner + daemon (Story 4)

- [x] T007 RED: `internal/worker/runner/runner_test.go` — fake records the integration
      strategy; assert passthrough for all three values, empty → `"rebase"`, and
      `MergeStatusReworkSource` for conflicts under every strategy.
- [x] T008 GREEN: `internal/worker/runner/types.go` + `merge_primitive.go` — add
      `Strategy`, normalize, dispatch `IntegrateCandidate`, keep ledger/gatekeeper/push.
- [x] T009 GREEN: `internal/worker/daemon/daemon.go` — add `Strategy` to
      `RunMergeCandidateRequest` and forward it to the runner request.

## Phase 4 — Actors (Story 4)

- [x] T010 RED: `internal/actor/merge/merge_test.go` — strategy persists on the ticket and
      is forwarded on dispatch; empty normalizes to `"rebase"`.
- [x] T011 GREEN: `internal/actor/merge/types.go` + `actor.go` — ticket/req field, normalize
      on enqueue and dispatch.
- [x] T012 RED/GREEN: `internal/actor/run/run_test.go` + `run_actor.go` — declare
      `strategy = "merge"` / `"squash"` on the streaming-candidates fixture, assert the
      enqueued requests carry them, and pass the normalized `mat.Strategy`.

## Phase 5 — Coverage + docs

- [x] T013 RED/GREEN: `internal/applyeval/eval_test.go` — `EvalMergeBase` returns every
      strategy and defaults empty → `"rebase"`.
- [x] T014 RED/GREEN: `internal/planner/export_test.go` — exported plan config carries
      `strategy` for all three values and the omitted default.
- [x] T015 GREEN: `docs/hcl-contract.md` — document the three strategies, defaults,
      conflict handling, and unchanged Gatekeeper/lease push.

## Phase 6 — QC round 1 repairs (RED → GREEN)

- [x] T017 RED/GREEN: `internal/worker/daemon/daemon_test.go` + `daemon.go` — normalize the
      strategy while building `runner.MergeCandidateRequest`, so an omitted daemon payload
      forwards `"rebase"` instead of `""`.
- [x] T018 RED/GREEN: `internal/git/cli_integration_test.go` + `cli.go` — classify conflicts by
      unmerged index paths only; clean-index failures abort for cleanup then propagate the
      original Git error (regression: clean merge whose commit finalization fails via
      `pre-merge-commit` hook); surface `diff --diff-filter=U` collector errors.
- [x] T019 RED/GREEN: already-contained candidate under `"merge"` is an explicit documented no-op
      (`RebasedSHA = TargetSHA`, single-parent HEAD) with a real-Git regression subtest.
- [x] T020 GREEN: extract the shared `deterministicCommitEnv` helper used by both
      `SquashCommitsSinceBase` and `integrateSquash` (deterministic identity + dates).
- [x] T021 RED/GREEN: real squash no-op subtest (`RebasedSHA == TargetSHA == HEAD`, single parent,
      no new commit) plus determinism subtest (identical SHA on replay, pinned identity/dates).
- [x] T022 RED/GREEN: `internal/worker/runner/runner_test.go` — gatekeeper coverage per strategy:
      gatekeeper observes the integrated worktree before any push, success pushes the integrated
      SHA against the observed target lease, rejection returns `rework_source` and never pushes.
- [x] T023 RED/GREEN: `internal/applyeval/eval_test.go` — legacy-shaped merge node without a
      `strategy` attribute resolves to `"rebase"` inside `EvalMergeBase`.
- [x] T024 GREEN: `integrateRebase` calls `assertCleanWorktree` after `git rebase --abort`; the
      rebase conflict subtest asserts an empty `git status --porcelain`.

## Phase 7 — Gates

- [x] T016 `gofmt -l .` empty; `go vet ./...`; `go test ./... -count=1`;
      `go test -tags=integration ./internal/git/ -run 'Integrate|RebaseCandidate' -count=1`.
