# Implementation Plan — Issue #108

## Constitution Check

- **Spec-First**: this directory defines the slice before production changes.
- **TDD**: ownership-scoping unit tests and executor-entry (`Execute`) regression tests covering
  explicit input refs, migration, merge, and read-only rebase are added first and confirmed red.
- **Pure core / real dependencies**: ownership logic is pure Go; executor payload-to-publication
  behavior is verified against a real bare local Git repository in `t.TempDir()` with
  `git.NewCLIAdapter` under `//go:build integration`.
- **Runtime enforcement**: cross-attempt writes remain rejected by code, not prompts.
- **Surgical scope**: only `internal/worker/runner/**` and this spec directory are modified;
  `internal/actor/run/**` is audited with no changes required.

## Old-Path Parity Table

| Old flag / caller / field | Current behavior | New destination |
| --- | --- | --- |
| `attemptScope.scopeBranch` (pure helper) | Baseline already exempts `sofa/base/**` via `isDurableBaseAnchor`; still suffixes managed refs such as promoted `sofa/work` inputs when called with no ownership context | Kept unchanged for `AttemptScopedBranch` (actor current-node candidate call) and legacy empty-ownership fallback |
| `attemptScopedGitAdapter.ResolveBranchSHA` | Previously always called `scopeBranch(branch)`; rewrote promoted `sofa/work/<run>/<other>` and any explicit input sharing the active run/node namespace | Consumes explicit branch inputs verbatim (`strings.TrimSpace`); callers pass `BasedSource`, `UpstreamRef`, and previous checkpoint refs without suffixing |
| `attemptScopedGitAdapter.PrepareWorkspace` | Previously always scoped `fetchBranch`; broke promoted upstream work startup and historical previous-epoch restore | Fetches explicit source/restore refs verbatim (`strings.TrimSpace`) for workspace startup and previous-epoch restoration |
| `attemptScopedGitAdapter.BranchContainsSHA` | Always scoped `remoteBranch`; probed wrong refs for own read-back and upstream refs | Ownership-aware read scope (`scopeOwnedBranch`): own candidate/ckpt unscoped gets active segment, already scoped preserved; upstream/other-node/base verbatim |
| `attemptScopedGitAdapter.CommitAllAndPush` / `PushCommit` / `DeleteRemoteBranch` | Always called `scopeBranchWrite`; suffixed own unscoped refs and rejected stale own scoped refs | Ownership-aware write scope (`scopeOwnedBranchWrite`): own candidate/ckpt get `/g<gen>-a<att>` with stale-attempt rejection; non-owned refs pass verbatim |
| `attemptScopedGitAdapter.RebaseCandidate` | Baseline read-scoped both args; intermediate change applied stale write fence to target (QC-002 regression) | Both target and candidate stay on the read path (`scopeOwnedBranch`); historical target attempts (e.g. `.../g1-a1/e1` while active `g2-a2`) pass unchanged; publication remains fenced at `PushCommit` |
| `attemptScopedGitAdapter.IntegrateCandidate` / `IntegrateCandidateAt` | Generic scoping of target/candidate; fallback re-scoped raw `candidateBranch` inside `BranchContainsSHA` | Target uses ownership-aware write scope, candidate uses ownership-aware read scope. `IntegrateCandidateAt` resolves candidate once; its fallback calls wrapper `BranchContainsSHA` and `IntegrateCandidate`, so the reused candidate still traverses the scoping helper |
| `attemptScopedGitAdapter.BuildMigrationStart` / `EnsureMigrationCommit` | Always scoped `SourceBranch` / `fetchBranch` | `BuildMigrationStart.SourceBranch` preserved verbatim (`strings.TrimSpace`); `EnsureMigrationCommit` uses ownership-aware read scope |
| `SofaWorkerExecutor.resolveGitAdapter` | Wraps base adapter with `scope` only | Adds `runID` (`payload.RunID`) and `nodeAddr` (`payload.NodeAddr`) ownership context to the wrapper |
| `SofaMergeTaskExecutor.mergeGitAdapter` | Wraps base adapter with `scope` only | Adds `runID` (`payload.RunID`) and `nodeAddr` (`payload.MergeNodeAddr`) ownership context |
| `mergeDigestFor` `TargetBranch` / `CandidateBranch` | Calls `scope.scopeBranch` on both; would suffix unscoped upstream candidate ref | Uses `scopeOwnedBranch` for merge node: own target candidate scoped; upstream `payload.CandidateBranch` verbatim (already-scoped upstream preserved) |
| `scopedMergeTargetBranch` | `scopeBranchWrite(git.CandidateBranchName(run, mergeNode, epoch))` | Uses `scopeOwnedBranchWrite(req.RunID, req.MergeNodeAddr, ...)` (same own-output candidate ref, still scoped and fenced) |
| `SofaWorkerExecutor` outcome digest/event `scopeBranchIfManaged` | `scope.scopeBranch(outcome.WorkBranch)` (own candidate) | Renamed/rewired to `scopeBranchIfOwned(scope, payload.RunID, payload.NodeAddr, outcome.WorkBranch)` using `scopeOwnedBranch`; own candidate stays scoped, any upstream ref is preserved |
| Legacy merge executor test payloads (`sofa_executors_test.go`) | Passed unscoped foreign `worker.integration` candidate and relied on merge attempt re-scoping it | Updated to carry production-shaped already attempt-scoped upstream `CandidateBranch` (as written by `nib_terminal_ack.go:488`), while merge target still scopes to the merge attempt per lease |
| `SofaActionExecutor` / `SofaTrapPoller` Git usage | `SofaActionExecutor` consumes raw `ExecutionEnv.GitAdapter`; `SofaTrapPoller` does not use `env.GitAdapter` directly — `newProbeRunner` uses the engines supplied by `ExecutionEnv`, and neither path has `/g` rewriting | Audited, no code change; covered structurally by ownership-aware adapter isolation |
| `attemptScopedControlPlane` branch records | Previously generic `scopeBranch`/`scopeBranchWrite` on checkpoint/work/migration branch records | Own candidate/checkpoint/migration branch records use ownership-aware read/write helpers (`scopeOwnedBranch`/`scopeOwnedBranchWrite`) |
| `internal/actor/run/nib_terminal_ack.go` `AttemptScopedBranch` | Scopes only current node's `CandidateBranchName`; `BasedSource` forwarded verbatim | Unchanged (already correct); existing issue-106 bare-repo test asserts upstream `BasedSource` is exact `sofa/work/...` |
| `internal/actor/run` GitOps / work promotion | Use raw `GitAdapter` and exact `sofa/work` / `sofa/base` names | Audited, no change required |

## Technical Approach

1. **Ownership predicate on `attemptScope`**
   - Add `scopeOwnedBranch(runID, nodeAddr, branch)` and `scopeOwnedBranchWrite(runID, nodeAddr, branch)`.
   - When `runID` or `nodeAddr` is empty (legacy direct adapter construction), fall back to the
     existing `scopeBranch` / `scopeBranchWrite` behavior.
   - Compute the node's own output prefixes using the authoritative branch naming helpers:
     `git.CandidateBranchName(runID, nodeAddr, 0)` and `git.CheckpointBranchName(runID, nodeAddr, 0)`
     with the `/e0` epoch suffix trimmed. Only own output/read-back branches matching those prefixes
     are scoped; explicit input/restore refs (`ResolveBranchSHA`, `PrepareWorkspace`,
     `BuildMigrationStart.SourceBranch`) are forwarded verbatim even when they share the active
     run/node namespace or reference a historical attempt.
2. **Wire ownership context into adapters**
   - Extend `attemptScopedGitAdapter` with `runID` and `nodeAddr` and route all branch read/write
     calls through the ownership-aware helpers.
   - `SofaWorkerExecutor.resolveGitAdapter` passes `payload.RunID` and `payload.NodeAddr`.
   - `SofaMergeTaskExecutor.mergeGitAdapter` passes `payload.RunID` and `payload.MergeNodeAddr`.
   - `mergeDigestFor` uses runtime ownership context for its branch reporting instead of blindly
     calling `scopeBranch` on upstream input refs.
3. **Tests (red first)**
   - Add pure ownership unit tests in `internal/worker/runner` (package `runner`) for own refs,
     upstream/other-node refs, `sofa/base`, already scoped refs, stale-attempt write rejection,
     empty-context legacy fallback, and the read-only `RebaseCandidate` historical-target
     regression.
   - Add untagged `Execute`-level regression tests (package `runner_test`) with a strict recording
     Git fixture that reproduces the QC-001 cases through `SofaWorkerExecutor.Execute` /
     `SofaMergeTaskExecutor.Execute`: own-namespace candidate as `UpstreamRef`, historical unscoped
     checkpoint in `PreviousBaselineCheckpoints` (fetch, `BuildMigrationStart` source, materialized
     previous-epoch workspace), and merge own-namespace historical `BasedSource` with a foreign
     candidate.
   - Add `//go:build integration` bare-Git executor tests using real `git.NewCLIAdapter`:
     `TestIssue108_ChainedWorkerFetchesPromotedUpstreamWorkRefWithoutSuffix` executes encoded nib
     worker payloads through `SofaWorkerExecutor.Execute` for `g1-a1` and `g2-a2` (covering empty
     `BasedSource` plus dispatched `BasedSource`), and
     `TestIssue108_MergePayloadConsumesUpstreamRefsVerbatimAndScopesOwnTarget` executes a merge
     payload through `SofaMergeTaskExecutor.Execute` with upstream promoted work base and upstream
     attempt-scoped candidate.
4. **Verification**
   - Run targeted `go test -race -count=1 ./internal/worker/runner` and
     `golangci-lint run ./internal/worker/runner/...`.

## Risks / Mitigations

- **Ownership mismatch due node normalization**: use `git.CandidateBranchName`/`CheckpointBranchName`
  so prefixes match the exact canonical node key used to create work/candidate refs.
- **Previous epoch checkpoint refs**: `PrepareWorkspace` and `BuildMigrationStart` preserve the
  historical checkpoint ref verbatim while the resulting previous-epoch workspace is materialized;
  existing previous-epoch and migration tests cover behavior.
- **Backward compatibility for direct adapter construction in tests**: empty ownership context
  retains existing scoping semantics; production executors always provide ownership context.
- **Merge digest compatibility**: target branch stays scoped; upstream candidate string is reported
  verbatim so consumers resolve the real remote ref.
