# Implementation Plan: `sandbox` `constraint` / `affinity` / `resources.device` HCL

**Feature Directory**: `specs/060-sandbox-resources-devices-constraints-hcl/`

**Blueprint**: `docs/stage6/060-sandbox-resources-devices-constraints-hcl.md`

**Input**: `specs/060-sandbox-resources-devices-constraints-hcl/spec.md`

## Summary

Extend the existing `sandbox` HCL surface in `internal/sandbox/spec/schema.go` with
node-level `constraint` / `affinity` blocks and outer-resources `device "<name>"` blocks,
lift the host-runtime `resources` ban, route all spec derivation through one helper set
shared by `ExecuteDuringPlan` and `SandboxConfig()`, and extend the `.sofaplan` codec in
`internal/planner/export.go` + `internal/actor/run/run_actor.go` to carry the new
scheduling intent losslessly.

No new package, no new dependency, no `golden` re-implementation, no scheduler/registry
change, no host probing.

## Technical Context

- **Language**: Go 1.27.3 (`module github.com/lonegunmanb/sofa`).
- **Packages touched**: `internal/sandbox/spec` (domain + HCL), `internal/planner`
  (plan export), `internal/actor/run` (plan decode), `docs/`.
- **Reused**: `github.com/lonegunmanb/golden` (`RegisterBlock`, `Decode`, native
  `dynamic`), `internal/third_party/wontonsched` (`Constraint.Validate`,
  `Affinity` weights), `hashicorp/hcl/v2/gohcl` nested labeled-block support.
- **Testing**: Tier 1 only — table-driven unit tests, no processes, no network, no
  containers.
- **Untouched**: `internal/third_party/wontonsched/`, `internal/actor/config`,
  `internal/actor/node`, `internal/actor/merge`, `internal/worker/daemon`,
  `internal/redact`, `internal/action`, `specs/068-*`, `internal/actor/run/after_chain.go`,
  `web/`, `go.mod`, `go.sum`.

## File Plan

| File | Change |
| --- | --- |
| `internal/sandbox/spec/schema.go` | spec types, HCL block structs, shared derivation helpers, validation, clone helpers, host resources lift |
| `internal/sandbox/spec/schema_test.go` | Story A RED→GREEN: decode, defaults, host, rejection table, deep copy, `Value()` shape |
| `internal/planner/export.go` | distinct cty types, constraint/affinity/device encoders, nested-vs-outer resources |
| `internal/planner/export_test.go` | Story C: `.sofaplan` round-trip for container + host |
| `internal/planner/sandbox_test.go` | host resources accepted, deep copy, `dynamic "constraint"` expansion, `dynamic "device"` rejection |
| `internal/actor/run/run_actor.go` | decode scheduling fields with legacy tolerance |
| `internal/actor/run/container_nesting_decode_test.go` | plan-shaped + legacy decode tests |
| `docs/hcl-contract.md` | sandbox section: new blocks, host matrix, allowlists, nested ban, frozen `Value()` |

## Implementation Order (TDD)

1. **Story A RED** — write `schema_test.go` additions and `planner/sandbox_test.go` host +
   deep-copy cases; run them and record the compile/assert failure.
2. **Story B GREEN** — implement `schema.go`; run Story A + existing sandbox tests.
3. **Story C RED** — write `planner/export_test.go` round-trip cases,
   `planner/sandbox_test.go` dynamic cases, and `run/container_nesting_decode_test.go`
   decode cases; run and record failures.
4. **Story C GREEN** — implement `export.go`, `run_actor.go`, `docs/hcl-contract.md`.
5. **REFACTOR** — remove duplication between encoders, keep tests green.

Obsolete assertion: the host case expecting
`sandbox with runtime "host" must not declare resources` is replaced by host acceptance and
`sandbox must have at most one resources block`.

## Constitution Check

| Principle | Verdict | Evidence |
|-----------|---------|----------|
| **I. Spec-First Delivery** | PASS | All eight artifacts under `specs/060-*` are written before any production Go change. |
| **II. Strict TDD** | PASS | `tasks.md` lists RED tasks before each implementation task with verbatim failure output; no production edit precedes its failing test. |
| **III. Pure Core & Real-Dependency Boundaries** | PASS | Domain/HCL validation is pure; plan codec is pure `cty`; no `os/exec`, container runtime, Dapr or network coupling. All tests Tier 1. |
| **IV. Runtime Enforcement Over Prompt Trust** | PASS | Allowlists, operator compilation, weight/count/name checks and nested-device bans are deterministic Go validation, not prompt text. |
| **V. Single-Node & Distributed Parity** | PASS | One `SandboxConfig.Validate` and one plan codec serve CLI standalone and Dapr distributed workers; legacy plan tolerance keeps both modes readable. |
| **VI. Research-First & Surgical Sizing** | PASS | `research.md` records `gohcl` nested-label support, `wontonsched` reuse, local device grammar and cty type isolation. Scope is one HCL block family plus its plan codec. |

**Complexity Tracking**: no violations, no exceptions requested.

## Verification Gates

```bash
gofmt -l .                                                              # empty
go vet ./...                                                            # exit 0
go test ./internal/sandbox/spec ./internal/planner ./internal/actor/run -count=1
go test ./... -count=1                                                  # full Tier 1
```

Plus: every task in `tasks.md` ticked; no file outside the write set changed.

## Risk Register

| Risk | Mitigation |
|------|-----------|
| Operator/count defaults drift between plan and unplanned paths | one shared block→spec helper set (`data-model.md` §7) |
| Nested resources accidentally gain `devices` | separate nested cty type passed to `encodeContainerNesting`; test asserts `{cpus,memory}` |
| Legacy `.sofaplan` fails to load | `getCtyAttr` guards, absent count→1, absent operator→`=` |
| Host resources re-enable breaks a test | obsolete host rejection replaced per blueprint §3; error ordering kept |
| Device double-spec duplication with `wontonsched` | local grammar check + `wontonsched` operator validation only |
| Validation divergence between HCL and struct paths | both call `SandboxConfig.Validate` |
