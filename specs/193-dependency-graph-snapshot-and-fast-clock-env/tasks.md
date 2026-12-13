# Tasks — Slice 193

## Phase 1 — Characterization and scope

- [x] T001 Read `docs/stage13/README.md` (all 12 iron rules), `docs/stage13/nib-standalone-scheduler-decoupling-design.md` and `docs/stage13/193-dependency-graph-snapshot-and-fast-clock-env.md` verbatim.
- [x] T002 Record the forbidden areas: no production default changes, no package moves, no Actor/scheduler edits, no `nib/actor/gen/**` hand edits, no test backdoors.
- [x] T003 Baseline-inspect `nib/actor/registry` (`DefaultHeartbeatInterval` 5s, `DefaultSuspectTimeout` 15s, `DefaultProbeInterval` 3s, `DefaultDeadThreshold` 3) and `nib/actorrt` (`protocol.DefaultOutboxRetryPeriod` 5s).

## Phase 2 — Spec-First artifacts

- [x] T004 Write `spec.md` with goals, non-goals, user stories, requirements and success criteria.
- [x] T005 Write `plan.md` with the file map, design decisions, verification and risks.
- [x] T006 Write `tasks.md` in TDD order and tick every task after implementation.

## Phase 3 — Dependency graph snapshot (test first)

- [x] T007 Add `tests/arch/nib_deps_snapshot_test.go` running `go list -json -deps ./nib/... ./internal/...` from the module root with a bounded context.
- [x] T008 Implement deterministic snapshot construction: sorted filtered direct imports plus transitive tracked targets per `nib` package, memoised once per test binary.
- [x] T009 Commit the generated baseline `tests/arch/testdata/nib_dependency_snapshot.json` (50 nib + 43 internal packages).
- [x] T010 Assert the graph-level `[NIB001]` rule: no `nib` package directly or transitively reaches `sofa/internal`.
- [x] T011 Assert the tracked coupling is actually recorded for `hcl`, `go_cty`, `golden`, `nib_plan`, `nib_actor_config` and empty for `sofa_internal`.

## Phase 4 — Registry fast clock

- [x] T012 Add failing tests for unset defaults, fast values (`400ms`/`1200ms`/`400ms`/`2`), malformed/zero/negative/out-of-range fallback and explicit-option precedence.
- [x] T013 Add `nib/actor/registry/fastclock.go`: exported `NIB_REGISTRY_*` names, `[50ms, 10m]` interval bounds, `[1, 100]` threshold bounds, `LivenessDefaultsFromEnv`.
- [x] T014 Replace the four inline default blocks in `NewProcessRegistryActor` with per-field `resolveLivenessOptions`, keeping every production constant untouched.

## Phase 5 — Actor runtime outbox retry base

- [x] T015 Add failing tests for `NIB_OUTBOX_RETRY_BASE` default, `200ms` override, malformed/zero/negative/out-of-range fallback and explicit `AckRetryPeriod` precedence.
- [x] T016 Add `nib/actorrt/fastclock.go` with `[10ms, 5m]` bounds and `OutboxRetryBaseFromEnv`.
- [x] T017 Wire `ackRetryPeriod` to fall through to the env resolver only after the explicit config check.

## Phase 6 — Verification

- [x] T018 `go test ./nib/actor/registry/... ./nib/actorrt/... ./tests/arch/... -count=1` green.
- [x] T019 `go run ./cmd/nibboundary ./nib/...` reports zero warnings.
- [x] T020 `go run ./scripts/check-go-quality.go` exits 0.
- [x] T021 Write `/.sofa/artifacts/summary.md` with implementation and verification evidence.
