# Feature Specification: Preserve `writable_paths` nil-vs-empty through plan → apply (Issue #47)

**Feature Directory**: `specs/fix-issue47-writable-paths-nil-roundtrip/`

**Issue**: GitHub Issue #47 — `bug(planner,applyeval): omitted writable_paths (nil) degrades to empty [] (read-only /workspace:ro) across plan->apply`

## Problem

`writable_paths` is a tri-state attribute:

- omitted (`nil`) — the whole workspace is writable (`/workspace:rw` plus a read-only `.git` mount);
- explicit `writable_paths = []` — the workspace is read-only (`/workspace:ro`);
- non-empty — only the listed paths (plus their parents) are writable.

Planning (`internal/planner/export.go`) encoded `cfg.WritablePaths` with `stringListVal`, which maps
both `nil` and `[]` to an empty list. Apply evaluation (`internal/applyeval/eval.go`) then decoded
that empty list with `readStringSliceAttr`, producing a non-nil empty slice. A workflow that never
declared `writable_paths` therefore silently became read-only after `plan` → `apply`, and every
Agent write failed. The same degradation existed in the `diverge` reverse-render/`self` snapshot
paths (`internal/diverge/merge_eval.go`, `internal/diverge/export_hcl.go`).

## Scope

In scope:

- `internal/planner/export.go` — encode `writable_paths` with `optionalStringListVal`.
- `internal/applyeval/eval.go` — decode `writable_paths` with the nil-preserving optional decoder on
  the static plan path and on the deferred/dynamic evaluation path.
- `internal/diverge/merge_eval.go` — nil-preserving `writable_paths` in the `self` snapshot.
- `internal/diverge/export_hcl.go` — nil-preserving reverse-render for dynamic shard HCL.
- Tier 1 round-trip tests: `plan` → `applyeval` → `sandboxruntime.ComputeWorkspaceMounts`, plus
  `diverge` unit tests.

Out of scope:

- No changes to `internal/sandbox/runtime/**`, `internal/harness/runtime/**`,
  `internal/worker/runner/**`, or `internal/session/**` (owned by parallel workers #45/#46).
- No HCL schema change and no change to suspended Stage 7 Track A (`082`–`093`).
- No change to any other tri-state attribute.

## Requirements

- **FR-1** `optionalStringListVal(nil)` encodes `cty.NullVal(cty.List(cty.String))`; an explicit
  empty slice encodes `cty.ListValEmpty(cty.String)`.
- **FR-2** Apply evaluation decodes `null` back to `nil` and an empty list back to a non-nil empty
  `[]string{}`, on both the static and deferred worker config paths.
- **FR-3** `diverge` preserves the same tri-state in its `self.writable_paths` snapshot and in its
  dynamic-shard HCL reverse render (`null` when the planned config is `nil` and the attribute was
  present, list/`[]` otherwise).
- **FR-4** `ComputeWorkspaceMounts(workspace, false, decoded)` yields `/workspace:rw` (+ `.git:ro`)
  for omitted `writable_paths` and `/workspace:ro` for explicit `[]`.

## Acceptance

- Round-trip Tier 1 tests pass for `worker` and `dynamic_worker` plans, before and after
  `.sofaplan` archive save/load.
- `go run ./scripts/check-go-quality.go` passes.
