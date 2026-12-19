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
`attemptScope.scopeBranch` / `scopeBranchWrite` unconditionally. The baseline `scopeBranch` already
exempted durable `sofa/base/**` anchors via `isDurableBaseAnchor`, but it still treated any other
managed `sofa/...` branch with four or more path segments as attempt-scoped and appended
`/g<gen>-a<att>` at segment index 4. The promoted upstream work ref
`sofa/work/<run>/<node>` has exactly four segments, so the input/upstream ref supplied through
`BasedSource`/`UpstreamRef` was rewritten to `sofa/work/<run>/<node>/g1-a1`, which does not exist on
the remote and aborts the fetch.

The same node-unaware rewriting affected every explicit input/restore ref routed through the
attempt-scoped Git adapter, especially refs that shared the active node's run/node namespace or
historical attempts: an own-namespace candidate passed as `UpstreamRef`, a historical unscoped
checkpoint in `PreviousBaselineCheckpoints` (fetch, `BuildMigrationStart` source, and previous-epoch
workspace), and a merge node's own-namespace historical `BasedSource`. Rewriting those inputs broke
workspace startup, silently dropped previous-epoch migration input, and could fail merge
initialization before integration.

## Requirements

### R1 — Ownership-aware attempt scoping and verbatim explicit inputs

- Explicit input/restore refs are consumed verbatim, even when they share the active run/node
  namespace or refer to another attempt:
  - `ResolveBranchSHA` and `PrepareWorkspace` preserve their branch argument exactly;
  - `BuildMigrationStart.SourceBranch` is preserved exactly;
  - promoted upstream worker branches `sofa/work/<run>/<other-node>`, durable anti-GC anchors
    `sofa/base/<run>/<node>`, upstream candidate/checkpoint refs, and non-`sofa` refs such as
    `main` or tags are never suffixed.
- Only the executing node's own output/read-back refs are attempt-scoped with `/g<gen>-a<att>`:
  - candidate branches `sofa/candidate/<run>/<node>/...`
  - checkpoint branches `sofa/ckpt/<run>/<node>/...`
- Attempt-scoped reads of the node's own refs keep the existing behavior: an already scoped ref
  (`/g<gen>-a<att>/...`) is preserved verbatim; an unscoped own ref gains the active segment.
- Attempt-scoped writes of the node's own refs keep the cross-attempt stale-write fence: writing a
  ref owned by another generation/attempt fails with the existing error message.
- `RebaseCandidate` only reads its target and candidate refs locally; both stay on the read path
  with no stale write fence (publication still fences via `PushCommit`), so a historical target
  attempt passed by `IntegrateCandidateAt` is accepted unchanged.
- Writes to non-owned/upstream refs are not rewritten; no production write path targets an upstream
  ref through the attempt-scoped adapter.

### R2 — Audit of all executors and actor paths

- Audit `internal/worker/runner/sofa_worker_executor.go`: explicit input/restore paths
  (`BasedSource`, `UpstreamRef`, `PreviousEpochReference`, previous-baseline checkpoint fetch,
  migration `SourceBranch`, `PrepareWorkspace`) preserve refs verbatim; own candidate/checkpoint
  read/write paths stay scoped and write-fenced.
- Audit `internal/worker/runner/sofa_merge_executor.go` and `merge_primitive.go`: merge target and
  digest reporting for the merge node's own candidate branch stay scoped; `BasedSource` and
  `CandidateBranch` inputs from upstream workers are never suffixed. `IntegrateCandidateAt` calls
  wrapper methods in its fallback, so a reused candidate still traverses the scoping helper.
- Audit `internal/worker/runner/sofa_action_executor.go` and `sofa_trap_poller.go`:
  `SofaActionExecutor` consumes raw `ExecutionEnv.GitAdapter`; `SofaTrapPoller` does not use
  `env.GitAdapter` directly — `newProbeRunner` uses the engines supplied by `ExecutionEnv`. No
  upstream ref suffixing exists there. The ownership-aware adapter additionally guarantees
  action/trap-style upstream refs remain verbatim if wrapped in the future.
- Audit `internal/actor/run/**`: `AttemptScopedBranch` is only applied to the current node's own
  candidate branch at terminal receipt adoption (`nib_terminal_ack.go`); `BasedSource` and other
  upstream refs are forwarded verbatim. No actor change is required.

### R3 — Red-first executor and real bare-Git regression coverage

- Default-tier unit tests cover pure ownership rules and `Execute`-entry regressions with a strict
  recorded Git fixture reproducing explicit input refs that share the active run/node namespace or
  refer to historical attempts:
  - own-namespace candidate passed as `UpstreamRef` with empty `BasedSource`/`BaseSHA`;
  - historical unscoped checkpoint in `PreviousBaselineCheckpoints` (checkpoint fetch after base
    fetch, `BuildMigrationStart` source verbatim, materialized previous-epoch workspace);
  - merge own-namespace historical `BasedSource` plus a foreign candidate;
  - `RebaseCandidate` historical target (`.../g1-a1/e1` while active `g2-a2`) stays read-only and
    returns the inner adapter's result.
- `//go:build integration` real bare-Git tests execute encoded nib payloads through
  `SofaWorkerExecutor.Execute` / `SofaMergeTaskExecutor.Execute` using real `git.CLIAdapter`:
  - `worker.a` has promoted `refs/heads/sofa/work/<run>/<worker-a-node>` (no `/g1-a1` suffix).
  - `worker.b` executes at `generation=1, attempt=1` and `generation=2, attempt=2`, covering
    `Worker.UpstreamRef` with empty `BasedSource` and the dispatched `BasedSource` form; it reads the
    upstream file, writes an allowed change, calls `sofa_complete_work`, publishes its own
    candidate/checkpoint under `/g1-a1` and `/g2-a2`, and leaves the promoted upstream ref tip and
    name unchanged.
  - The merge executor consumes an upstream promoted `sofa/work` base and a different attempt's
    upstream candidate without appending its own `/g` segment to inputs, while its own target,
    checkpoint, and digest branch are scoped.
- Add ownership unit tests covering cross-node isolation, `sofa/base` exemption, own refs, already
  scoped refs, stale-attempt write rejection, and legacy behavior when no ownership context is set.

### R4 — Isolation and backward compatibility

- Changes are strictly scoped to `internal/worker/runner/**`,
  `internal/actor/run/**` (only if required), and this spec directory.
- Existing `AttemptScopedBranch` public helper semantics for current-node refs remain unchanged.
- Existing CLI flags, task payload fields, outcome JSON fields, and `sofa/base` / `sofa/work`
  promotion semantics remain unchanged.

## Acceptance Scenarios

1. Chained worker fetch (real bare Git via `Execute`): `worker.b` at `g1-a1` and rerun `g2-a2`
   fetches `sofa/work/<run>/<worker.a>` exactly, with no `/g` suffix, and publishes own
   candidate/checkpoint under `/g<gen>-a<att>` while the upstream ref tip stays unchanged.
2. Ownership isolation negative cases: another node's `sofa/work`, `sofa/candidate`, `sofa/ckpt`,
   and `sofa/base` refs are read verbatim; own stale-attempt writes are rejected.
3. Merge input parity (real bare Git via `Execute`): merge node consumes upstream promoted work
   branch and upstream candidate branch verbatim; merge target/checkpoint/digest are scoped to the
   merge node's attempt and source refs are unchanged.
4. Explicit input isolation (via `Execute`): an own-namespace candidate passed as `UpstreamRef`, a
   historical unscoped checkpoint in `PreviousBaselineCheckpoints` (fetch, `BuildMigrationStart`
   source, and nonempty materialized previous-epoch workspace), and a merge node's own-namespace
   historical `BasedSource` are all resolved/fetched verbatim while active-attempt outputs stay
   scoped.
5. Read-only rebase compatibility: `RebaseCandidate` accepts a historical target attempt
   (`.../g1-a1/e1` while active `g2-a2`) and forwards both refs unchanged to the inner adapter.
6. Compatibility: existing attempt-scope, issue-106 promotion, merge executor, and runner tests pass
   with `-race`.

## Out of Scope

- `nib/**`, `internal/git/**`, runtime adapter implementations, promotion logic changes.
- Action/trap daemon refactor (audited only; no scoping wrapper exists on those paths).
- Unrelated scheduler, UI, or Stage 7/8/9 features.
