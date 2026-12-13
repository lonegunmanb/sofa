# Implementation Plan — Slice 193

## Approach

| File | Responsibility |
| :--- | :--- |
| `tests/arch/nib_deps_snapshot_test.go` | `go list -deps` graph capture, deterministic snapshot compare, `[NIB001]` graph assertion, tracked-coupling completeness |
| `tests/arch/testdata/nib_dependency_snapshot.json` | Committed Stage A baseline (50 nib + 43 internal packages) |
| `nib/actor/registry/fastclock.go` | Exported `NIB_REGISTRY_*` names + `LivenessDefaultsFromEnv` + bounded parsing |
| `nib/actor/registry/actor.go` | `resolveLivenessOptions` replaces the four inline default blocks |
| `nib/actor/registry/fastclock_test.go` | Defaults, fast values, bounds, explicit-option precedence |
| `nib/actorrt/fastclock.go` | Exported `NIB_OUTBOX_RETRY_BASE` + `OutboxRetryBaseFromEnv` |
| `nib/actorrt/runtime.go` | `ackRetryPeriod` env fallback after the explicit config check |
| `nib/actorrt/fastclock_internal_test.go` | Resolver bounds + explicit `AckRetryPeriod` precedence |

## Key Design Decisions

1. **Snapshot, not a live assertion of exact lists.** The graph is compared structurally with
   `cmp.Diff`; regeneration is explicit (`-update`). This keeps Stage C honest about every coupling
   change while avoiding a hand-maintained package list.
2. **Filter first-party + tracked externals only.** Stdlib and unrelated third-party packages would
   add noise without supporting the unwind decision.
3. **Transitive targets, not just direct imports.** A package that reaches `golden` through
   `nib/plan` must be counted, otherwise Stage C's ordering would silently miss it.
4. **`[NIB001]` check is redundant with `nibboundary` on purpose.** The arch test states the rule at
   the graph level and keeps working even if the linter target list regresses.
5. **Per-field resolution.** `Options` stays authoritative (tests/embedders); environment only
   replaces zero values, preserving every existing caller's behaviour.
6. **Fail closed to production defaults.** Invalid values never clamp into an unexpected small
   window: zero/negative/out-of-range all return the `4737adb` constant.

## Verification

- `go test ./nib/actor/registry/... ./nib/actorrt/... ./tests/arch/... -count=1`
- `go run ./scripts/check-go-quality.go`
- `go run ./cmd/nibboundary ./nib/...`
- `golangci-lint run ./nib/...` (when the binary is available)

## Risks & Mitigations

- **Snapshot churn in later slices.** Every intended dependency move must regenerate the snapshot;
  the failure message names the exact command. This is the intended audit trail, not a defect.
- **Nested `go list` inside `go test`.** Runs once per test binary with a 10-minute context bound and
  no network requirement beyond the already-downloaded module graph.
- **Environment leakage between tests.** Every test sets all five variables explicitly (including
  empty strings) via `t.Setenv`, so the host environment cannot skew defaults.
