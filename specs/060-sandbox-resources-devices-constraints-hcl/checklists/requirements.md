# Requirements Checklist: `sandbox` scheduling HCL

**Feature Directory**: `specs/060-sandbox-resources-devices-constraints-hcl/`

## Functional Requirements

- [x] FR-1 `sandbox` accepts `0..N` top-level `constraint {}` blocks.
- [x] FR-2 `sandbox` accepts `0..N` top-level `affinity {}` blocks.
- [x] FR-3 OUTER `sandbox.resources` accepts `0..N` labeled `device "<name>" {}` blocks.
- [x] FR-4 `device` blocks contain optional `count` plus nested `constraint {}` / `affinity {}`.
- [x] FR-5 `container_nesting.resources` rejects any `device` block.
- [x] FR-6 `runtime = "host"` accepts `resources`, `constraint`, `affinity`.
- [x] FR-7 `runtime = "host"` still rejects `image`, `mount {}`, non-`"host"` `network`,
      and `container_nesting {}`.
- [x] FR-8 `ConstraintSpec.Operator` defaults to `"="` when omitted or empty.
- [x] FR-9 `DeviceSpec.Count` defaults to `1` when omitted; explicit `0` is preserved and
      rejected.
- [x] FR-10 Node attributes restricted to the frozen allowlist + `meta.<key>`.
- [x] FR-11 Device attributes restricted to `vendor`, `type`, `model`, `memory`, `is_mig`.
- [x] FR-12 `attribute` containing `${` is rejected with a bare-name hint.
- [x] FR-13 Operators delegate to `wontonsched.Constraint.Validate` (regexp/version
      compiled at plan time).
- [x] FR-14 `is_set`/`is_not_set` reject non-empty values; all other operators require one.
- [x] FR-15 Affinity weight is non-zero and within `[-100, 100]`.
- [x] FR-16 Device count is `>= 1`.
- [x] FR-17 Device name matches `gpu` / `<vendor>/gpu` / `<vendor>/gpu/<model>`.
- [x] FR-18 `runtime = "kirk"` + any device is rejected explicitly.
- [x] FR-19 `.sofaplan` export/load preserves constraints, affinities and outer devices
      1:1.
- [x] FR-20 Nested `container_nesting.resources` export shape stays `{cpus, memory}`.
- [x] FR-21 Legacy plans without the new attributes decode without error.
- [x] FR-22 `sandbox.<name>.Value()` keeps exactly six attributes.

## Non-Functional Requirements

- [x] NFR-1 Block→spec conversion is one shared helper set used by `ExecuteDuringPlan` and
      `SandboxConfig()`.
- [x] NFR-2 `golden` remains the only HCL decoder; no manual attribute/block extraction.
- [x] NFR-3 `golden` native `dynamic` expansion works for `constraint` and `device`.
- [x] NFR-4 Specs remain free of `wontonsched` types.
- [x] NFR-5 Deep copies isolate every nested slice.
- [x] NFR-6 Error ordering preserved (`image` before `mount`, container ordering intact).
- [x] NFR-7 Declaration order preserved in specs and plan.
- [x] NFR-8 No new module dependency, no `go.mod`/`go.sum` change.
- [x] NFR-9 No file outside the declared write set changes.

## TDD & Verification

- [x] TDD-1 RED test tasks precede every implementation task in `tasks.md`.
- [x] TDD-2 Each RED failure reason recorded verbatim.
- [x] TDD-3 `gofmt -l .` empty.
- [x] TDD-4 `go vet ./...` passes.
- [x] TDD-5 Targeted packages pass.
- [x] TDD-6 Full `go test ./... -count=1` passes.
- [x] TDD-7 `docs/hcl-contract.md` and `tasks.md` complete; tasks ticked.
