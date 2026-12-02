# Tasks — Slice 048d

Legend: `[ ]` pending, `[x]` done. Tests precede implementation (strict TDD).

## Phase 0 — Spec

- [x] T000 Author `spec.md`, `plan.md`, `data-model.md`, `contracts/actor-refs.md`.

## Phase 1 — Red (failing tests first)

- [x] T010 `TestReferencedBlockAddressThreeSegments` (`internal/actor/config/plan_refs_internal_test.go`)
- [x] T011 `TestReferencedBlockAddressReservesTrap` (`internal/actor/config/plan_refs_internal_test.go`)
- [x] T012 `TestReferencedBlockAddressTwoSegmentUnchanged` (`internal/actor/config/plan_refs_internal_test.go`)
- [x] T013 `TestCollectReferencedBlockRefsIncludesActionEnvRefs` (`internal/actor/config/config_test.go`)
- [x] T014 `TestCollectReferencedBlockRefsFollowsToolActionResources` (`internal/actor/config/config_test.go`)
- [x] T015 `TestCollectExprBlockRefsOrderedThreeSegments` (`internal/actor/run/expr_refs_internal_test.go`)
- [x] T016 `TestRuns_HostSandboxViaToolActionRequiresDevMode` (`internal/server/server_test.go`)
- [x] T017 `TestRuns_HostSandboxViaToolActionInNestedModuleRequiresDevMode` (`internal/server/server_test.go`)
- [x] T018 `TestPreflightCollectsToolActionEnvRefs` (`internal/server/server_test.go`)
- [x] T019 Run each new test and record the expected failure (T010–T015 red before production
  edits; T016–T018 asserted against 048a behaviour).

## Phase 2 — Green (production)

- [x] T020 Add `exprBlockAddr` and use it in `collectExprBlockRefsOrdered` (`run_actor.go`).
- [x] T021 Add `action`/`trap` case to `referencedBlockAddress` (`plan_refs.go`).
- [x] T022 Route `action` in `collectNodeRefs` and `collectReferencedBlockRefs` (`plan_refs.go`).
- [x] T023 Implement `collectActionRefs` with env_refs → sandbox → tool_id → dependency fallback
  (`plan_refs.go`).
- [x] T024 Add `action` case to `extractResourceNodeRefs` (`plan_refs.go`).
- [x] T025 Confirm `planHasHostSandbox` needs no change (`handlers.go` untouched).

## Phase 3 — Verification gates

- [x] T030 Red evidence captured per new test.
- [x] T031 `gofmt -l .` → no output.
- [x] T032 `go vet ./...` → clean.
- [x] T033 `go test ./... -count=1` → green.
- [x] T034 `go test ./internal/actor/... ./internal/server/... -run 'Ref|Preflight|HostSandbox' -count=1 -v` → green.
## Red evidence (captured before production edits)

- `TestReferencedBlockAddressThreeSegments` — all subtests failed: `referencedBlockAddress` returned
  `("", false)` for `action.<type>.<name>` traversals.
- `TestReferencedBlockAddressReservesTrap` — failed: `("", false)` for `trap.tool.x`.
- `TestCollectReferencedBlockRefsIncludesActionEnvRefs` — failed: empty node/plan refs.
- `TestCollectReferencedBlockRefsFollowsToolActionResources` — failed: empty node refs.
- `TestCollectExprBlockRefsOrderedThreeSegments` — failed: got
  `[action.github_pr source.repo action.tool trap.tool]`, expected
  `[action.github_pr.upsert_pr source.repo action.tool.list_files trap.tool.x]`.
- `TestPreflightCollectsToolActionEnvRefs/action_env_refs_are_required_host_keys` — failed: HTTP 201
  instead of 422 because `SOFA_TOKEN` never reached `RequiredKeys`.
- `TestRuns_HostSandboxViaToolActionRequiresDevMode` and
  `TestRuns_HostSandboxViaToolActionInNestedModuleRequiresDevMode` already passed against 048a,
  confirming `planHasHostSandbox` needed no production change. `handlers.go` was not modified.
- `TestReferencedBlockAddressTwoSegmentUnchanged` passed before and after (regression guard).
