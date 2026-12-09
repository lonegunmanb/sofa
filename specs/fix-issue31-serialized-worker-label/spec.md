# Feature Specification: `serialized_worker` card shows 串行实例 (Issue #31)

**Feature Directory**: `specs/fix-issue31-serialized-worker-label/`

**Issue**: GitHub Issue #31 — "bug(webui): show 串行实例 instead of 并行实例 on serialized_worker DAG card"

## Problem

`web/src/components/DagCanvas.vue` renders the collapsed DAG card summary line from
`summaryLineOf()`. When a node has `dynamic_keys`, the summary is hard-coded to
`并行实例: <n>` regardless of the node kind. A `serialized_worker` node is executed one instance at
a time (serial) by the scheduler, so labelling it "并行实例" (parallel instances) is factually wrong
and misleads operators triaging a run. `dynamic_worker` nodes really are parallel and must keep the
existing label.

## Scope

In scope (two files plus this spec directory):

- `web/src/components/DagCanvas.vue` — branch on `kind` inside the `dynamic_keys` summary.
- `web/src/components/DagCanvas.spec.ts` — one regression test covering both kinds.

Out of scope: every other file. No Go change, no API/type change, no other component, no new
dependency. `.git/` and `.sofa/` are never touched (the host owns checkpoints).

## Requirements

- **FR-1** When `n.kind === 'serialized_worker'` and `n.dynamic_keys?.length` is non-zero, the
  collapsed card summary must read `串行实例: <count>`.
- **FR-2** When `n.kind === 'dynamic_worker'` (or any other kind) and `n.dynamic_keys?.length` is
  non-zero, the summary must keep reading `并行实例: <count>`.
- **FR-3** Keep the `muted` tone and all other summary precedence (`error_message` > `after_steps` >
  `work_branch` > instance count > deps > id) unchanged.
- **FR-4** No regression in the 1,400+ existing `DagCanvas` assertions.

## Success Criteria

- A Vitest regression test mounts one `serialized_worker` and one `dynamic_worker`, both with
  `dynamic_keys`, and asserts `串行实例:` / `并行实例:` respectively on `[data-testid="dag-node-summary"]`.
- `npm run typecheck`, `npx vitest run`, and `npm run build` pass in `web/`.
