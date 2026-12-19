# Issue #108 — Upstream `sofa/work` Refs Must Not Receive Attempt-Scoping Suffixes

**Feature Directory**: `specs/fix-issue108-upstream-work-ref-scoping/`
**Status**: Implemented

## Problem

A chained nib-backed worker (`worker.s215c`, `upstream = worker.enable_gocritic`) failed immediately after its upstream succeeded:

```text
node worker.s215c failed: git fetch: exit status 128
(fatal: couldn't find remote ref refs/heads/sofa/work/run-36dcbc28-333f-4bfb-ad9d-19e0d3d16457/worker_enable_gocritic_34d091ef/g1-a1)
```

`attemptScopedGitAdapter` wrapped every Git operation in `SofaWorkerExecutor` and called
`attemptScope.scopeBranch` / `scopeBranchWrite` unconditionally. `scopeBranch` treats every
`sofa/...` branch with four or more path segments as attempt-scoped and appends `/g<gen>-a<att>`
at segment index 4. The promoted upstream work ref `sofa/work/<run>/<node>` has exactly four
segments, so the input/upstream ref supplied through `BasedSource`/`UpstreamRef` was rewritten to
`sofa/work/<run>/<node>/g1-a1`, which does not exist on the remote and aborts the fetch.

The same node-unaware rewriting can affect any read of another node's `sofa/candidate/...` branch,
legacy unscoped checkpoint/candidate refs, or merge input refs (`MergeCandidate` candidate branch,
previous-epoch/migration source branches) whenever they are routed through the attempt-scoped Git
adapter.

## Requirements

### R1 — Ownership-aware attempt scoping

- Only the executing node's own output refs are attempt-scoped with `/g<gen>-a<att>`:
  - candidate branches `sofa/candidate/<run>/<node>/...`
  - checkpoint branches `sofa/ckpt/<run>/<node>/...`
- Input/upstream refs are NEVER suffixed with `/g<gen>-a<att>`, even when they are managed
  `sofa/...` refs:
  - promoted upstream worker branches `sofa/work/<run>/<other-node>`
  - durable anti-GC anchors `sofa/base/<run>/<node>`
  - upstream candidate/checkpoint refs belonging to another node or another attempt
  - non-`sofa` refs such as `main` or tags
- Attempt-scoped reads of the node's own refs keep the existing behavior: an already scoped ref
  (`/g<gen>-a<att>/...`) is preserved verbatim; an unscoped own ref gains the active segment.
- Attempt-scoped writes of the node's own refs keep the cross-attempt stale-write fence: writing a
  ref owned by another generation/attempt fails with the existing error message.
- Writes to non-owned/upstream refs are not rewritten; no production write path targets an upstream
  ref through the attempt-scoped adapter.

### R2 — Audit of all executors and actor paths

- Audit `internal/worker/runner/sofa_worker_executor.go`: read paths for `BasedSource`,
  `UpstreamRef`, `PreviousEpochReference`, migration `SourceBranch`, and `PrepareWorkspace` must
  preserve upstream refs; own candidate/checkpoint read/write paths stay scoped.
- Audit `internal/worker/runner/sofa_merge_executor.go` and `merge_primitive.go`: merge target and
  digest reporting for the merge node's own candidate branch stay scoped; `BasedSource` and
  `CandidateBranch` inputs from upstream workers are never suffixed.
- Audit `internal/worker/runner/sofa_action_executor.go` and `sofa_trap_poller.go`: they consume
  `ExecutionEnv.GitAdapter` from the worker daemon, which is the raw `git.CLIAdapter` (not wrapped
  by `attemptScopedGitAdapter`). No upstream ref suffixing exists there. The ownership-aware adapter
  additionally guarantees action/trap-style upstream refs remain verbatim if wrapped in the future.
- Audit `internal/actor/run/**`: `AttemptScopedBranch` is only applied to the current node's own
  candidate branch at terminal receipt adoption (`nib_terminal_ack.go`); `BasedSource` and other
  upstream refs are forwarded verbatim. No actor change is required.

### R3 — Red-first real bare-Git regression coverage

- Reproduce the exact chained `worker.a -> worker.b` failure against a real bare Git repository in
  `t.TempDir()`:
  - `worker.a` has promoted `refs/heads/sofa/work/<run>/<worker-a-node>` (no `/g1-a1` suffix).
  - `worker.b` runs with `generation=1, attempt=1`, resolves/prepares that upstream ref cleanly,
    and publishes its own candidate/checkpoint under `/g1-a1`.
  - `worker.b` reruns with `generation=2, attempt=2`, resolves/prepares the same upstream ref
    cleanly, and publishes its own candidate/checkpoint under `/g2-a2` while the upstream ref stays
    unchanged.
- Add merge-path bare-Git coverage proving a merge node consumes an upstream promoted `sofa/work`
  base and upstream attempt-scoped candidate without appending its own `/g` segment to inputs, while
  its own target/digest branch is scoped.
- Add ownership unit tests covering cross-node isolation, `sofa/base` exemption, own refs, already
  scoped refs, stale-attempt write rejection, and legacy behavior when no ownership context is set.

### R4 — Isolation and backward compatibility

- Changes are strictly scoped to `internal/worker/runner/**`,
  `internal/actor/run/**` (only if required), and this spec directory.
- Existing `AttemptScopedBranch` public helper semantics for current-node refs remain unchanged.
- Existing CLI flags, task payload fields, outcome JSON fields, and `sofa/base` / `sofa/work`
  promotion semantics remain unchanged.

## Acceptance Scenarios

1. Chained worker fetch (real bare Git): `worker.b` at `g1-a1` and rerun `g2-a2` fetches
   `sofa/work/<run>/<worker.a>` exactly, with no `/g` suffix, and publishes own candidate/checkpoint
   under `/g<gen>-a<att>`.
2. Ownership isolation negative cases: another node's `sofa/work`, `sofa/candidate`, `sofa/ckpt`,
   and `sofa/base` refs are read verbatim; own stale-attempt writes are rejected.
3. Merge input parity (real bare Git): merge node consumes upstream promoted work branch and upstream
   candidate branch verbatim; merge target and digest are scoped to the merge node's attempt.
4. Compatibility: existing attempt-scope, issue-106 promotion, merge executor, and runner tests pass
   with `-race`.

## Out of Scope

- `nib/**`, `internal/git/**`, runtime adapter implementations, promotion logic changes.
- Action/trap daemon refactor (audited only; no scoping wrapper exists on those paths).
- Unrelated scheduler, UI, or Stage 7/8/9 features.
