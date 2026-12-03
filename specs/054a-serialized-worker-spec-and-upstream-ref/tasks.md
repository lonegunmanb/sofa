# Tasks — Slice 054a (`serialized_worker` schema & upstream reference)

Legend: **RED** = write the failing test first, run it, capture the failure.
**GREEN** = implement until the test passes. Every RED precedes its GREEN.

## Phase 1 — Spec artifacts

- [x] T001 `specs/054a-serialized-worker-spec-and-upstream-ref/spec.md`
- [x] T002 `plan.md` with Constitution Check table (I–VI) and Complexity Tracking
- [x] T003 `data-model.md`
- [x] T004 `contracts/hcl-serialized-worker.md`, `contracts/sofaplan-serialized-worker-schema.md`
- [x] T005 `tasks.md` (this file)

## Phase 2 — Core decoding (`internal/worker/spec`)

- [x] T010 **RED** `serialized_test.go`: happy path `upstream = source.repo` + 2 elements in index order; `Value()` shape (`kind`, `address`, unknown `workers`/`work_branches`/`work_branch`/`commit_sha`).
- [x] T011 **RED** `serialized_test.go`: element omitting `upstream` inherits the serialized upstream (assert per-element `UpstreamRef`/`UpstreamURL`).
- [x] T012 **RED** `serialized_test.go`: element setting `upstream` → exact `workers[%d]` error.
- [x] T013 **RED** `serialized_test.go`: `parallelism`, `serial`, unknown attribute, unknown nested block (`fallback`, `qc`), legacy `dynamic "worker"` → exact messages.
- [x] T014 **RED** `serialized_test.go`: missing `upstream`, missing `workers`, `workers = null`, `workers = {}`, non-object element, empty `name`, duplicate `name`.
- [x] T015 **RED** `serialized_test.go`: `for_each`/`depends_on` accepted; `precondition` accepted; failing precondition surfaces its message (planner-level).
- [x] T016 **RED** `serialized_test.go`: `workers = [for s in local.deferred : {...}]` with unknown input → no error, no items, `WorkersExpr` recorded.
- [x] T017 **GREEN** `serialized.go` + `object_decode.go` + `object_source.go` extension.

## Phase 3 — Upstream refs

- [x] T020 **RED** `internal/spec/upstream_ref_test.go`: `ParseUpstreamValue` accepts a `serialized_worker` object and rejects malformed ones.
- [x] T021 **GREEN** `internal/spec/upstream_ref.go`: `serialized_worker` in `upstreamProducingKinds`, enumeration wording updated.
- [x] T022 **RED** `internal/merge/spec/schema_test.go`: `upstream = serialized_worker.impl`, `sources = [serialized_worker.impl]`; malformed ref rejected.
- [x] T023 **GREEN** `internal/merge/spec/schema.go`: traversal root + source element validation.
- [x] T024 **RED** `internal/source/preserve_test.go`: `upstream = serialized_worker.impl` decodes; wording updated.
- [x] T025 **GREEN** `internal/source/schema.go`.
- [x] T026 **GREEN** `internal/worker/spec/schema.go` and `internal/planner/module.go` source-URL traversal roots.
- [x] T027 **GREEN** `internal/tool/spec/schema.go` reserved iterator name.

## Phase 4 — Plan & planner & export

- [x] T030 **RED** `internal/plan/plan_test.go`: `plan.New` accepts the kind and round-trips; display drops `workers_expr`/`upstream_expr`/`deferred_expression` but keeps `workers`.
- [x] T031 **GREEN** `internal/plan/{model,skills,display}.go`.
- [x] T032 **RED** `internal/planner/serialized_worker_test.go`: full module plans; implicit singleton edges; fallback validation behaves like `dynamic_worker`; failing precondition surfaces.
- [x] T033 **RED** `internal/planner/serialized_worker_test.go` (export cases): export + Marshal/Unmarshal keeps `workers` order and `workers_expr`/`upstream`/`upstream_expr`; new kind appears in node set.
- [x] T034 **GREEN** `internal/planner/{config,defaults,worker_fallback,export}.go`.

## Phase 5 — Actor env refs

- [x] T040 **RED** `internal/actor/config/config_test.go`: `ExtractPlanEnvRefs` / `ExtractNodeEnvRefs` collect refs from known and deferred `serialized_worker` workers.
- [x] T041 **GREEN** `internal/actor/config/plan_refs.go`.

## Phase 6 — Docs & gates

- [x] T050 `docs/hcl-contract.md` §4b + enumerations (§2.2.3, §3.5, §5).
- [x] T051 `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`, `go build ./...`.
- [x] T052 Confirm no `serialized_worker` edits in `internal/applyeval` / `internal/actor/run`.
