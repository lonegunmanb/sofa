# Tasks — Slice 048c

**Feature**: `specs/048c-applyeval-three-segment-addressing/`
**Discipline**: Red → Green → Refactor. Every test task precedes its implementation task.
**Scope**: `internal/applyeval/context.go` + `internal/applyeval/eval_test.go` only.

## Phase 1 — Spec artifacts

- [x] T001 Author `spec.md` (grammar, shapes, backward compatibility, ordered kinds, per-type typing)
- [x] T002 Author `plan.md` (current state, design, risks, constitution check)
- [x] T003 Author `data-model.md` (`nodeAddress`, insertion maps, published shapes)
- [x] T004 Author `contracts/eval-address.md` (BNF, golden isomorphism invariant, test mapping)
- [x] T005 Author `tasks.md`

## Phase 2 — Red: failing tests first

- [x] T006 Write `TestParseNodeAddressThreeSegments` (`action.tool.list_files` → type `tool`, name `list_files`, no key; observed through `BuildEvalContext`) and run → fail (flat `tool.list_files` key).
- [x] T007 Write `TestParseNodeAddressThreeSegmentsForEachKey` (`action.tool.list_files[a]`) and run → fail.
- [x] T008 Write `TestParseNodeAddressTwoSegmentUnchanged` (`sandbox.dev`, `worker.build[0]`) and run → currently passes (regression lock; documented as such).
- [x] T009 Write `TestBuildEvalContextNestsActionByTypeAndName` (`action.github_pr.upsert_pr`, nested object, unknown `pr_number`, not flat) and run → fail (`vars["action"]` absent).
- [x] T010 Write `TestBuildEvalContextActionForEachIndexed` (`action.tool.scan[a]` / `[b]`) and run → fail.
- [x] T011 Write `TestBuildEvalContextTwoSegmentKindsStillFlat` and run → currently passes (regression lock).
- [x] T012 Write `TestBuildEvalContextActionKindEmpty` and run → fail (`vars["action"]` missing).
- [x] T013 Write `TestActionValueShapeMatchesGoldenValues` and run → fail.
- [x] T014 Capture red evidence: `go test ./internal/applyeval/... -count=1 -run 'Action|ThreeSegment|TwoSegment'` fails for the intended absent-`action`/flat-key reasons.

## Phase 3 — Green: implementation

- [x] T015 Replace `parseNodeAddress` with the `nodeAddress` struct + validity bool per `contracts/eval-address.md` §1.
- [x] T016 Widen `byKind` to kind → typeLabel → name and `indexedByKind` to kind → typeLabel → name → key; update `insertBlockValue`.
- [x] T017 Rewrite `mergeKindValues` to fold `""` labels directly and non-empty labels as nested objects, preserving name-level indexed override and `cty.EmptyObjectVal` behavior.
- [x] T018 Update `injectParentInheritedSingletons` to insert at type label `""`.
- [x] T019 Update `nodeSimpleName` to return the last name segment for three-segment addresses with unchanged fallback precedence.
- [x] T020 Add `case "action":` and `buildActionValue` (config-only, per-type unknown leaves), mark completed, append `action` to the ordered kind list.

## Phase 4 — Verification

- [x] T021 `gofmt -l .` prints nothing
- [x] T022 `go vet ./...` clean
- [x] T023 `go test ./... -count=1` green
- [x] T024 `go test ./internal/applyeval/... -count=1 -v` green (all new + existing tests)
- [x] T025 Write `/.sofa/artifacts/summary.md`

## Phase 5 — QC gate remediation

- [x] T026 Investigate `go_quality` failure `internal/server` `TestWebSocket_GlobalAndRunFilteredPubSubFanOut`
      (`context deadline exceeded` on a 5s deadline). Reproduced as a load-sensitive flake: passes
      in isolation and in 3/3 repeated runs; `applyeval` does not participate in the WebSocket pub/sub
      path. Re-ran `go run ./scripts/check-go-quality.go` twice → exit 0. No code change required;
      `internal/server` is outside this slice's ownership.
