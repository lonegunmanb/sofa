# Tasks: `container_nesting` Sidecar Proxy / Env Configuration (Issue #81)

**Feature Directory**: `specs/fix-issue81-sidecar-proxy/`

## Phase 1 — Red: Tier 1 tests first

- [x] T001 `internal/sandbox/spec/schema_test.go`: HCL decode + validation tests for
      `container_nesting.env` / `env_refs`, invalid keys/values/refs, overlap rejection, omitted
      compatibility, and deep-clone isolation.
- [x] T002 `internal/planner/export_test.go`: update round-trip exact type/value assertions for
      `env` / `env_refs`; assert absent nesting typed null keeps the stable map attributes.
- [x] T003 `internal/actor/config/plan_refs_issue81_test.go`: `ExtractPlanEnvRefs` and
      `ExtractNodeEnvRefs` collect sandbox nesting secret names for worker + merge nodes, never
      destination keys, and ConfigActor resolution marks them secret.
- [x] T004 `internal/actor/run/container_nesting_decode_test.go`: decode `env`/`env_refs` and
      tolerate legacy nesting objects without those attributes.
- [x] T005 `internal/sandbox/runtime/podman_test.go`: UDS Podman Sidecar args include
      `--http-proxy=false` plus deterministic `-e KEY=VALUE` from literal and resolved env;
      isolated args forward env; primary container args exclude nesting env.
- [x] T006 `internal/worker/runner/container_nesting_env_test.go`: runner materializes resolved
      `env_refs` into `NodeContainerSpec.NestingEnv` and node/merge `GatekeeperRunSpec.NestingEnv`,
      and fails without leaking values on a missing ref.
- [x] T007 `internal/legacy/worker/daemon/daemon_test.go`: `container_nesting` env maps survive the
      request JSON wire form.

## Phase 2 — Green: implementation

- [x] T008 `nib/sandbox/spec/schema_pure.go`: add maps, validation, and clone isolation.
- [x] T009 `internal/sandbox/spec/schema_block.go`: decode `env`/`env_refs`; preserve `Value()`.
- [x] T010 `internal/planner/export.go`: serialize typed `env`/`env_refs` maps and shared nesting
      type.
- [x] T011 `internal/actor/run/run_actor.go`: decode maps tolerantly in
      `decodeSandboxFromPlanConfig`.
- [x] T012 `internal/actor/config/plan_refs.go`: sandbox nesting ref extraction + worker/merge
      sandbox reference resolution.
- [x] T013 `nib/sandbox/runtime/{spec.go,sidecar.go,podman.go}`: sidecar-only `NestingEnv`,
      deterministic `-e` forwarding on UDS + isolated paths, primary exclusion.
- [x] T014 `internal/worker/runner/**`: materialization helper, node container and gatekeeper
      propagation, merge `LookupEnv` forwarding.
- [x] T015 `internal/legacy/node/sofahooks/config_summary.go`: clone nesting maps in summaries.

## Phase 3 — Docs, refactor & verify

- [x] T016 `docs/hcl-contract.md`: document `container_nesting.env` / `env_refs` syntax, validation,
      plan/secret behavior, sidecar forwarding, and `--http-proxy=false` retention.
- [x] T017 `gofmt` changed files; run focused tests, `go run ./cmd/hookspurity ./nib/... ./internal/...`,
      and `go run ./scripts/check-go-quality.go`.
- [x] T018 Write `/.sofa/artifacts/summary.md` and complete work.

## Verification evidence

- Focused package tests passed: `internal/sandbox/spec`, `internal/planner`, `internal/actor/config`,
  `internal/actor/run`, `internal/sandbox/runtime`, `internal/worker/runner`,
  `internal/legacy/worker/daemon`.
- `go run ./cmd/hookspurity ./nib/... ./internal/...` passed.
- `go run ./scripts/check-go-quality.go` passed (0 issues; full `go test ./... -count=1 -p 1` green).
