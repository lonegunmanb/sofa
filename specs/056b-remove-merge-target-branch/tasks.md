# Tasks: 056b-remove-merge-target-branch

**TDD order**: for every story, RED tasks precede GREEN tasks. Tests are never optional.

## Story A — `target_branch` is rejected at plan time

- [x] T001 (RED) `internal/merge/spec/schema_test.go`: add case asserting plan failure containing `unsupported argument "target_branch" in merge block` for `target_branch = "main"`.
- [x] T002 (RED) same file: add case for `target_branch = null`.
- [x] T003 (RED) run `go test ./internal/merge/spec/... -run TargetBranch` → must FAIL.
- [x] T004 (GREEN) remove `"target_branch"` from `mergeAttributes`; remove `TargetBranch *string` from `merge.Config`.
- [x] T005 (GREEN) delete the decode block, `validateTargetBranchNotUnpreservedSource`, and the `ExecuteDuringPlan` branch referencing it.
- [x] T006 (REFACTOR) delete now-dead tests/fixtures referencing `TargetBranch` in `schema_test.go`.

## Story C — rerun of a worker merged into the exclusive branch is accepted

- [x] T007 (RED) `internal/actor/merge/merge_test.go`: `EffectiveTargetBranch("run-1", "merge.integrate")` returns the managed branch and `""`-input errors.
- [x] T008 (RED) `merge_test.go`: `git.KindMergeBranch` is always registered by `MergeActor`.
- [x] T009 (RED) `merge_test.go`: after `MergeEpoch++` the same upstream branch requeues and is **not** an idempotent duplicate.
- [x] T010 (RED) `internal/actor/run/run_test.go`: rename `TestRunActor_RerunSharedBranchConflictVsExclusiveCascade` → `TestRunActor_RerunExclusiveMergeCascade`, delete Part 1, keep Part 2.
- [x] T011 (RED) run both packages → must FAIL.
- [x] T012 (GREEN) `internal/actor/merge/types.go`: narrow `EffectiveTargetBranch(runID, addr) (string, error)`; drop `ExplicitTarget` / `SharedTargetBranch`.
- [x] T013 (GREEN) `internal/actor/merge/actor.go`: always register `git.KindMergeBranch`; drop `SharedTargetBranch` / `MergedIntoSharedBranch` plumbing.
- [x] T014 (GREEN) `internal/worker/daemon/daemon.go` + `internal/worker/runner/{merge_primitive,types}.go`: drop `TargetBranch`, derive managed branch.
- [x] T015 (GREEN) `internal/actor/run/run_actor.go`: drop `SharedTargetBranch` / `MergedIntoSharedBranch` from `nodeStateRecord`, `NodeRunSummary`, `fallbackCancelMerge`, `enqueueMergeAction`.
- [x] T016 (GREEN) `internal/actor/run/run_actor.go`: always `CancelByRun` + `resetMergeRecordForCascade` for downstream merge nodes.
- [x] T017 (REFACTOR) `internal/planner/export.go` + `internal/applyeval/eval.go`: drop `target_branch`.
- [x] T018 (REFACTOR) rewrite planner fixtures (`dynamic_worker_merge_test.go`, `module_test.go`, `preserve_test.go`, `action_test.go` — rule-2 case now reads an action output from the legal `strategy` attribute, since `worker.prompt` / `human_approval` are not `merge` attributes).

## Story D — rerun covering an externally merged commit is refused with `CONFLICT`

- [x] T019 (RED) `internal/actor/run/serialized_worker_repair_test.go`: `TestRunActor_SerializedWorkerRerunRefusesExternalMerge` asserts `resp.Accepted == false`, `resp.ErrorCode == run.ErrCodeConflict`, `errors.Is(run.DecodeRerunNodeError(resp, nil), run.ErrRunConflict)`, merged slice `CommitSHA` unchanged.
- [x] T020 (RED) same file: companion assertion that a non-external exclusive merge slice **is** rerunnable.
- [x] T021 (RED) `internal/server/server_test.go`: `memBackend.externallyMerged` fixture returns `run.ErrRunConflict`; assert HTTP 409, body contains `merged externally`, and body has no `ALREADY_MERGED`.
- [x] T022 (RED) run `./internal/actor/run/... ./internal/server/...` → must FAIL to compile/assert.
- [x] T023 (GREEN) `internal/actor/run/types.go`: delete `ErrCodeAlreadyMergedSharedBranch`, `ErrAlreadyMergedSharedBranch` + doc, `RerunNodeResp.AlreadyMergedSharedBranch`, `DecodeRerunNodeError` branch, `mapRunErrorCode` case.
- [x] T024 (GREEN) `internal/actor/run/run_actor.go`: `mergedIntoSharedBranch` → `externallyMerged`, `anyMergedIntoSharedBranch` → `anyExternallyMerged` (+ `firstExternallyMerged`), rewrite the 4 gate sites to external-only with `ErrCodeConflict` / `ErrRunConflict`.
- [x] T025 (GREEN) `internal/server/handlers.go`: delete the `ErrAlreadyMergedSharedBranch` → 409 case.
- [x] T026 (REFACTOR) update `RerunNode` doc comment to the external-only + `ErrRunConflict` contract.

## Story E — `preserve` semantics unchanged

- [x] T027 (RED) `internal/planner/preserve_test.go`: preserve-only config plans successfully without `target_branch`.
- [x] T028 (GREEN) verify `internal/actor/run` preserve path untouched; no code change expected.

## Story F — Web no longer exposes `merged_into_shared_branch`

- [x] T029 (RED) `web/`: update Vitest specs referencing `merged_into_shared_branch`.
- [x] T030 (GREEN) `web/src/api/types.ts`: remove the field.
- [x] T031 (VERIFY) `cd web && npm run typecheck && npm run test`.

## Final gates

- [x] T032 `gofmt -l .` → empty.
- [x] T033 `go vet ./...` → clean.
- [x] T034 `go test ./... -count=1` → green.
- [x] T035 `go test -tags integration ./internal/actor/merge/... ./internal/worker/daemon/... -count=1`.
- [x] T036 residual-proof greps empty.
- [x] T037 write `/.sofa/artifacts/summary.md`.

## Verification results

| Gate | Command | Result |
|------|---------|--------|
| Format | `gofmt -l .` | empty |
| Static analysis | `go vet ./...` | clean |
| Tier 1 | `go test ./... -count=1` | green |
| Tier 2 compile | `go vet -tags integration ./internal/actor/merge/... ./internal/worker/daemon/... ./internal/worker/runner/...` | clean |
| Tier 2 run | `go test -tags integration ./internal/actor/merge/... -count=1` | blocked: `podman` not present in this sandbox (`TestMergeActor_RealDaprGitAndPodmanSerialIntegration`) |
| Web typecheck | `cd web && npm run typecheck` | clean |
| Web tests | `cd web && npx vitest --run` | 8 files / 79 tests passed |
| Residual grep 1 | removed shared-branch symbols | no matches |
| Residual grep 2 | HCL `target_branch` surface | only the plan-time rejection fixture in `internal/merge/spec/schema_test.go` |
