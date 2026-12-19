# Implementation Plan — Issue #108

## Constitution Check

- **Spec-First**: this directory defines the slice before production changes.
- **TDD**: ownership-scoping unit tests and real bare-Git chained worker/merge regression tests are
  added first and confirmed red against current behavior.
- **Pure core / real dependencies**: scoping logic is pure Go; end-to-end fetch/publish behavior is
  verified against a real bare local Git repository in `t.TempDir()` with `git.NewCLIAdapter`.
- **Runtime enforcement**: cross-attempt writes remain rejected by code, not prompts.
- **Surgical scope**: only `internal/worker/runner/**` and this spec directory are modified;
  `internal/actor/run/**` is audited with no changes required.

## Old-Path Parity Table

| Old flag / caller / field | Current behavior | New destination |
| --- | --- | --- |
| `attemptScope.scopeBranch` (pure helper) | Suffixes every managed `sofa/...` branch except `sofa/base/` | Kept unchanged for `AttemptScopedBranch` (actor current-node candidate call) and direct known-own/legacy callers |
| `attemptScopedGitAdapter.ResolveBranchSHA` | Always calls `scopeBranch(branch)`; rewrites upstream `sofa/work/<run>/<other>` to `.../g<gen>-a<att>` | Uses ownership-aware read scope: own candidate/ckpt scoped; upstream/other-node/base/non-managed refs verbatim |
| `attemptScopedGitAdapter.PrepareWorkspace` | Always scopes `fetchBranch`; fails fetching promoted upstream work ref | Ownership-aware read scope; exact upstream `sofa/work/...` / `sofa/base/...` fetched verbatim |
| `attemptScopedGitAdapter.BranchContainsSHA` | Always scopes `remoteBranch`; probes wrong upstream ref | Ownership-aware read scope; own passed scoped target preserved; upstream candidate/work/base verbatim |
| `attemptScopedGitAdapter.CommitAllAndPush` / `PushCommit` / `DeleteRemoteBranch` | Always calls `scopeBranchWrite`; suffixes own unscoped refs and rejects stale own scoped refs | Ownership-aware write scope: own candidate/ckpt get `/g<gen>-a<att>` with stale-attempt rejection; non-owned refs pass verbatim |
| `attemptScopedGitAdapter.RebaseCandidate` / `IntegrateCandidate` / `IntegrateCandidateAt` | Scopes target (write) and candidate (read) unconditionally; rewrites upstream candidate/input; `IntegrateCandidateAt` fallback re-scoped raw `candidateBranch` inside `BranchContainsSHA` | Target uses ownership-aware write scope; candidate input uses ownership-aware read scope (upstream candidate verbatim, own scoped). `IntegrateCandidateAt` resolves the scoped candidate once and reuses it for inner integrator, `BranchContainsSHA`, and `IntegrateCandidate` |
| `attemptScopedGitAdapter.BuildMigrationStart` / `EnsureMigrationCommit` | Always scopes `SourceBranch` / `fetchBranch` | Ownership-aware read scope; own previous checkpoint refs still resolve to active/preserved attempt ref, upstream refs verbatim |
| `SofaWorkerExecutor.resolveGitAdapter` | Wraps base adapter with `scope` only | Adds `runID` (`payload.RunID`) and `nodeAddr` (`payload.NodeAddr`) ownership context to the wrapper |
| `SofaMergeTaskExecutor.mergeGitAdapter` | Wraps base adapter with `scope` only | Adds `runID` (`payload.RunID`) and `nodeAddr` (`payload.MergeNodeAddr`) ownership context |
| `mergeDigestFor` `TargetBranch` / `CandidateBranch` | Calls `scope.scopeBranch` on both; would suffix unscoped upstream candidate ref | Uses `scopeOwnedBranch` for merge node: own target candidate scoped; upstream `payload.CandidateBranch` verbatim (already-scoped upstream preserved) |
| `scopedMergeTargetBranch` | `scopeBranchWrite(git.CandidateBranchName(run, mergeNode, epoch))` | Uses `scopeOwnedBranchWrite(req.RunID, req.MergeNodeAddr, ...)` (same own-output candidate ref, still scoped and fenced) |
| `SofaWorkerExecutor` outcome digest/event `scopeBranchIfManaged` | `scope.scopeBranch(outcome.WorkBranch)` (own candidate) | Renamed/rewired to `scopeBranchIfOwned(scope, payload.RunID, payload.NodeAddr, outcome.WorkBranch)` using `scopeOwnedBranch`; own candidate stays scoped, any upstream ref is preserved |
| Legacy merge executor test payloads (`sofa_executors_test.go`) | Passed unscoped foreign `worker.integration` candidate and relied on merge attempt re-scoping it | Updated to carry production-shaped already attempt-scoped upstream `CandidateBranch` (as written by `nib_terminal_ack.go:488`), while merge target still scopes to the merge attempt per lease |
| `SofaActionExecutor` / `SofaTrapPoller` Git usage | Consume `ExecutionEnv.GitAdapter` directly from daemon `d.opts.GitAdapter` (raw CLI adapter); no `/g` rewrite exists | Audited, no code change; covered structurally by ownership-aware adapter isolation |
| `internal/actor/run/nib_terminal_ack.go` `AttemptScopedBranch` | Scopes only current node's `CandidateBranchName`; `BasedSource` forwarded verbatim | Unchanged (already correct); existing issue-106 bare-repo test asserts upstream `BasedSource` is exact `sofa/work/...` |
| `internal/actor/run` GitOps / work promotion | Use raw `GitAdapter` and exact `sofa/work` / `sofa/base` names | Audited, no change required |

## Technical Approach

1. **Ownership predicate on `attemptScope`**
   - Add `scopeOwnedBranch(runID, nodeAddr, branch)` and `scopeOwnedBranchWrite(runID, nodeAddr, branch)`.
   - When `runID` or `nodeAddr` is empty (legacy direct adapter construction), fall back to the
     existing `scopeBranch` / `scopeBranchWrite` behavior.
   - Compute the node's own output prefixes using the authoritative branch naming helpers:
     `git.CandidateBranchName(runID, nodeAddr, 0)` and `git.CheckpointBranchName(runID, nodeAddr, 0)`
     with the `/e0` epoch suffix trimmed. Only branches matching those own prefixes are treated as
     scoped. `sofa/work/<run>/<other>` (and own shared work) plus `sofa/base/...` remain verbatim.
2. **Wire ownership context into adapters**
   - Extend `attemptScopedGitAdapter` with `runID` and `nodeAddr` and route all branch read/write
     calls through the ownership-aware helpers.
   - `SofaWorkerExecutor.resolveGitAdapter` passes `payload.RunID` and `payload.NodeAddr`.
   - `SofaMergeTaskExecutor.mergeGitAdapter` passes `payload.RunID` and `payload.MergeNodeAddr`.
   - `mergeDigestFor` uses runtime ownership context for its branch reporting instead of blindly
     calling `scopeBranch` on upstream input refs.
3. **Tests (red first)**
   - Add ownership unit tests in `internal/worker/runner` (package `runner`) for own refs,
     upstream/other-node refs, `sofa/base`, already scoped refs, stale-attempt write rejection, and
     empty-context legacy fallback.
   - Add a real bare-Git chained worker test using `git.NewCLIAdapter` wrapped with the production
     attempt-scoped adapter: push upstream promoted `sofa/work/<run>/<worker.a>` without suffix,
     then resolve/prepare/publish as `worker.b` for `g1-a1` and rerun `g2-a2`, asserting exact
     upstream fetch success and own candidate/checkpoint refs carry `/g1-a1` and `/g2-a2`.
   - Add a real bare-Git merge test: prepare/run merge integration with upstream promoted
     `sofa/work` base and upstream attempt-scoped candidate, asserting inputs are fetched verbatim
     and merge target/digest are scoped to the merge node attempt.
4. **Verification**
   - Run targeted `go test -race -count=1 ./internal/worker/runner` and
     `golangci-lint run ./internal/worker/runner/...`.

## Risks / Mitigations

- **Ownership mismatch due node normalization**: use `git.CandidateBranchName`/`CheckpointBranchName`
  so prefixes match the exact canonical node key used to create work/candidate refs.
- **Previous epoch checkpoint refs**: own checkpoint prefixes remain scoped/preserved, while
  upstream/other-node refs are untouched; migration tests cover behavior.
- **Backward compatibility for direct adapter construction in tests**: empty ownership context
  retains existing scoping semantics; production executors always provide ownership context.
- **Merge digest compatibility**: target branch stays scoped; upstream candidate string is reported
  verbatim so consumers resolve the real remote ref.
