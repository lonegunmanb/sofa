# Tasks — Slice 051a

Strict TDD: every failing-test task precedes the implementation tasks it drives.
Path prefixes: `spec` = `internal/trap/spec`, `plan` = `internal/plan`.

## Phase A — Red (tests first)

- [x] A1 Write `spec/schema_test.go` harness: `trapTestConfig`, `initTrapConfig` (returns `(cfg, error)`),
      `MustTrapConfig`, `trapValueOf`, `requireValueKeys`, `trapPlannedBlock`, `Register()` of both
      `trapspec` and `actionspec`.
- [x] A2 Write registry tests: `TestTrapRegistryIsOrderedAndIdempotent`, `TestTrapBlockRequiresTwoLabels`,
      `TestTrapUnknownTypeRejected`.
- [x] A3 Write surface tests: `TestTrapForbidsEnabledAttribute`, `TestTrapForbidsNestedConfigBlock`,
      `TestTrapAllowsMetaArgumentsAndBlocks`.
- [x] A4 Write `human` tests: options/pass_on decode, required option, required pass_on,
      pass_on/rework overlap, option validation, prompt seeing `caller`+`action`, artifacts/bind_sha,
      published outcome shape.
- [x] A5 Write `timer` tests: duration decode + published `completed_at`, forbidden pass_on/option/rework.
- [x] A6 Write shared tests: `TestTrapTimeoutMustBePositiveDuration`,
      `TestTrapReworkDefaultsAndTargets`, `TestTrapReworkRejectsInvalidTarget`, `TestTrapReworkValidatesOn`.
- [x] A7 Write `probe` test: `TestTrapProbeValidatesFieldsAndDefaults`.
- [x] A8 Write `github_pr` tests: enum validation, published contract shape.
- [x] A9 Add `plan` tests: `TestPlanAcceptsTrapNodeKindAndRoundTrips`, extend
      `TestDisplayStripsInternalExprFieldsByKindWithoutDroppingUserAttrs` with `trap.human.review`
      (`TestDisplayStripsTrapInternalExprFields`).
- [x] A10 Run `go test ./internal/trap/spec/... ./internal/plan/...` and record the failing output below.
- [x] A11 Add `TestTrapNestedBlockIdentifierDiagnostics` (dynamic-expanded nested blocks carry no labels,
      so the identifier-argument fallback and its diagnostics need their own proof).
- [x] A13 (QC-001) Add probe and github_pr `pass_on`/`rework.on` overlap regression tests:
      `TestTrapProbeRejectsPassOnReworkOverlap`, `TestTrapGitHubPRRejectsPassOnReworkOverlap`.
- [x] A12 Add `TestTrapAttributeAndNestedBlockDiagnostics` so every value-level diagnostic frozen in
      `contracts/trap-block.md` (prompt / bind_sha / artifacts / option label + unknown argument +
      `id` argument / rework `name` argument + unknown argument + nested block / tool / input /
      env_refs / sandbox / source / checks_fail_fast) has a `require.ErrorContains` assertion.

## Phase B — Green (in order)

- [x] B1 `spec/registry.go` — constants, `Entry`, idempotent ordered `Register()`, `Lookup`, `Types`.
- [x] B2 `spec/schema.go` — `TrapConfig`, `ReworkConfig`, `TrapOption`, defaults, `Clone`, `Value`,
      `OptionIDs`, shared allowlists/decoders/validators, `evalContextWithCaller`.
- [x] B3 `spec/human.go` — `HumanTrap`.
- [x] B4 `spec/timer.go` — `TimerTrap`.
- [x] B5 `spec/probe.go` — `ProbeTrap`.
- [x] B6 `spec/github_pr.go` — `GitHubPRTrap`.
- [x] B7 `plan/model.go` — add `"trap"` to `validNodeKinds`.
- [x] B8 `plan/display.go` — strip the six trap `*_expr` keys.
- [x] B9 Run the focused test command until green; record output.
- [x] B10 (QC-001) Hoist the `rework.on`/`pass_on` disjointness check out of the `TypeHuman` branch so it
      runs for every type that declares both attributes, before the type-specific enum checks.

## Phase C — Refactor

- [x] C1 De-duplicate decode helpers (`nestedBlockIdentifier`, shared duration / list / env-ref decoders),
      keep the exported surface frozen, keep tests green.
- [x] C2 Confirm `internal/plan/codec.go` still needs no change (no node-kind gate) and keep the
      round-trip test as the proof.

## Phase D — Gates

- [x] D1 `gofmt -l .` → empty.
- [x] D2 `go vet ./...` → clean.
- [x] D3 `go test ./... -count=1` → all green, no skipped tests added.
- [x] D4 Focused verbose run → new tests pass.
- [x] D5 Spec artifacts consistent with shipped code; `/.sofa/artifacts/summary.md` written.

## Red Evidence (Phase A)

`go test ./internal/trap/spec/... ./internal/plan/...` before any production code:

```
# github.com/lonegunmanb/sofa/internal/trap/spec
internal/trap/spec/schema_test.go:12:2: undefined: TrapConfig
internal/trap/spec/schema_test.go:15:2: undefined: Register
internal/trap/spec/schema_test.go:16:2: undefined: TypeHuman
internal/trap/spec/schema_test.go:17:2: undefined: TypeTimer
internal/trap/spec/schema_test.go:18:2: undefined: TypeProbe
internal/trap/spec/schema_test.go:19:2: undefined: TypeGitHubPR
FAIL	github.com/lonegunmanb/sofa/internal/trap/spec [build failed]
```

and for the plan package:

```
--- FAIL: TestPlanAcceptsTrapNodeKindAndRoundTrips
    node "trap.human.review" has unsupported node kind "trap"
--- FAIL: TestDisplayStripsInternalExprFieldsByKindWithoutDroppingUserAttrs
--- FAIL: TestDisplayStripsTrapInternalExprFields
FAIL	github.com/lonegunmanb/sofa/internal/plan
```

Both failure modes are the expected ones: the package did not exist yet and `internal/plan` had no
`trap` node kind, so no test failed for an unrelated reason.

## Phase B/C observations

- `internal/plan/codec.go` has **no** node-kind allowlist (`Kind` is opaque and round-trips as-is), so
  `trap` needed no codec change. `TestPlanAcceptsTrapNodeKindAndRoundTrips` is the proof; no dead
  gating was invented.
- Golden rewrites `dynamic` nested blocks by copying the `content` body and dropping its labels, so an
  expanded `option` / `rework` block cannot carry its label. `nestedBlockIdentifier` therefore accepts an
  `id` / `name` argument **only** when no label is present; declaring both is rejected (R-10).
- QC-001 repair: `validateReworkOutcomes` now rejects any `rework.on` entry that also appears in
  `pass_on` for every type that declares both attributes (`human`, `probe`, `github_pr`), matching
  FR-9 and the slice brief §5; the type-specific enum checks still run afterwards.
- Every diagnostic template frozen in `contracts/trap-block.md` is cross-checked automatically against
  `schema_test.go`: each one has at least one matching `require.ErrorContains` expectation.
- The human `prompt` is evaluated in `evalContextWithCaller`, which flattens the whole parent context
  chain and binds `caller`, so `${caller.*}` and `${action.*}` both resolve
  (`TestTrapHumanPromptSeesCallerAndActionOutputs`).

## Verification Log

| # | Command | Result |
|---|---------|--------|
| 1 | `go test ./internal/trap/spec/... ./internal/plan/...` (Red, pre-implementation) | FAIL as quoted in *Red Evidence* |
| 2 | `go vet ./internal/trap/spec/ ./internal/plan/` | clean (exit 0) |
| 3 | `go test ./internal/trap/spec/... ./internal/plan/... -count=1` | `ok internal/trap/spec`, `ok internal/plan` |
| 4 | `go test ./internal/trap/spec/... ./internal/plan/... -run 'Trap\|Plan\|Display' -count=1 -v` | 30 trap tests + 6 plan tests PASS, 0 FAIL, 0 SKIP |
| 5 | `gofmt -l .` | empty output |
| 6 | `go vet ./...` | clean, no diagnostics |
| 7 | `go test ./... -count=1` | all packages `ok`, no failures, no skipped tests added |
| 8 | `go test ./internal/trap/spec/... -run 'TestTrapHumanRejectsPassOnReworkOverlap\|TestTrapProbeRejectsPassOnReworkOverlap\|TestTrapGitHubPRRejectsPassOnReworkOverlap' -v` (QC-001) | 3/3 PASS |

`go vet` and `go test` were always run with `-count=1`, so no cached results are involved.
