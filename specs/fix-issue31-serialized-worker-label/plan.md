# Implementation Plan: `serialized_worker` card shows 串行实例 (Issue #31)

**Feature Directory**: `specs/fix-issue31-serialized-worker-label/`

## Technical Context

- Vue 3 `<script setup>` single-file component; `summaryLineOf(item)` is a pure function called from
  the card template (`data-testid="dag-node-summary"`).
- `NodeRunSummary.kind` is the plan-time HCL block kind (`worker`, `dynamic_worker`,
  `serialized_worker`, `merge`, …); `dynamic_keys?: string[]` is populated for fan-out nodes.
- Tests use `@vue/test-utils` + Vitest under jsdom via `mountCanvas()` and `card()` helpers already
  present in `DagCanvas.spec.ts`.

## Change

1. **Red** — add one test in the `edge state classes, arrow markers and card density (issue #17)`
   describe: mount `serialized_worker.serial` and `dynamic_worker.parallel` with the same
   `dynamic_keys`; assert the serialized summary contains `串行实例:` and does not contain
   `并行实例:`, and the dynamic summary contains `并行实例:`.
2. **Green** — in `summaryLineOf()` replace the constant label with
   `const label = n.kind === 'serialized_worker' ? '串行实例' : '并行实例'`.
3. **Refactor** — none needed; the branch is a single expression. Re-read the function to confirm
   precedence and tone are untouched.

## Validation

- `cd web && npm run typecheck`
- `cd web && npx vitest run`
- `cd web && npm run build`
- `go run ./scripts/check-go-quality.go` (repo-level gate; no Go files changed)

## Constraints

- Surgical: only the two `web/` files and this spec directory change.
- No `git add/commit/push`; the sofa host owns Git.
