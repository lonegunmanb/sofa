# Tasks — Slice 047 (`dynamic_worker` → `workers = list(object)`)

Legend: **RED** = write the failing test first, run it, capture the failure.
**GREEN** = implement until the test passes. Every RED precedes its GREEN.

## Phase 1 — Spec artifacts (done first, before any production code)

- [x] T001 `specs/047-dynamic-worker-list-schema-and-runtime/spec.md`
- [x] T002 `plan.md` with constitution check table (I–VI)
- [x] T003 `data-model.md`
- [x] T004 `contracts/hcl-workers-object.md`, `contracts/sofaplan-dynamic-worker-schema.md`
- [x] T005 `tasks.md` (this file)

## Phase 2 — Core decoding (`internal/worker/spec`)

- [ ] T010 **RED** `dynamic_test.go`: static list `[{name="slice-2"},{name="slice-10"}]` decodes 2 items in index order.
- [ ] T011 **RED** `dynamic_test.go`: `[for s in local.slices : {...}]` with unknown input yields no error, `WorkersExpr` recorded, `Items` empty.
- [ ] T012 **RED** `dynamic_test.go`: singleton inheritance for `sandbox`/`harness`/`model_provider`; explicit `model_provider = null` opts out.
- [ ] T013 **RED** `dynamic_test.go`: 0 and ≥2 module sandboxes/harnesses/providers produce the exact ambiguity/required errors.
- [ ] T014 **RED** `dynamic_test.go`: `dynamic "worker" {}`, `serial`, `for_each`, `iterator`, `content`, `content_template`, unknown attribute, unknown nested block → exact messages.
- [ ] T015 **RED** `dynamic_test.go`: empty `name`, duplicate `name`, non-object element, `workers = null`, `workers = {}`.
- [ ] T016 **RED** `dynamic_test.go`: object-form `artifacts`/`imports`/`qc`/`fallbacks`/`retry`/`tool_uses` decode identically to block form, including unknown-key rejection.
- [ ] T017 **RED** `dynamic_test.go`: `${artifact("summary").path}` inside `prompt` and `qc.criteria` resolves per element.
- [ ] T018 **GREEN** `object_source.go` + `object_decode.go` + `dynamic.go` rewrite.

## Phase 3 — Plan normalization (`internal/plan`)

- [ ] T020 **RED** `plan_test.go`: `skill_directories` (and `qc.skill_directories`) normalized inside every `workers` element; missing/escaping dirs keep the same error texts.
- [ ] T021 **RED** `plan_test.go`: display view drops `workers_expr` for `dynamic_worker`.
- [ ] T022 **GREEN** `display.go`, `skills.go`.

## Phase 4 — Planner (`internal/planner`)

- [ ] T030 **RED** `export_test.go`: `.sofaplan` round-trip keeps `workers` (index order) and `workers_expr`; old keys are gone.
- [ ] T031 **RED** `dynamic_worker_merge_test.go`: module-default implicit edges + fallback ancestry for list objects.
- [ ] T032 **GREEN** `export.go`, `defaults.go`, `worker_fallback.go`, `config.go`.
- [ ] T033 **RED→GREEN** migrate every planner fixture from `dynamic "worker"` to `workers = [...]`.

## Phase 5 — Apply evaluation (`internal/applyeval`)

- [ ] T040 **RED** `eval_test.go`: ordered list `["2-second","10-tenth"]` with `parallelism = 1` dispatches `2-second` first.
- [ ] T041 **RED** `eval_test.go`: empty `[]` yields zero items and no error.
- [ ] T042 **RED** `eval_test.go`: unknown-expression apply evaluation decodes items from `workers_expr`.
- [ ] T043 **GREEN** `EvalDynamicWorkerList`, `buildDynamicWorkerValue`, `dynamicWorkerItemType`.
- [ ] T044 **RED→GREEN** migrate every `eval_test.go` fixture.

## Phase 6 — Actor wiring

- [ ] T050 **RED** `actor/config/config_test.go`: refs collected from `workers` elements (harness/sandbox/tool/MCP).
- [ ] T051 **RED** `actor/run/run_actor_test.go`: dispatch strictly in index order; empty list ⇒ 0 instances ⇒ `SUCCEEDED`; cold-restart rehydration preserves order.
- [ ] T052 **GREEN** `plan_refs.go`, `run_actor.go`, `types.go`; remove `serial` from dispatch limits.
- [ ] T053 **RED→GREEN** migrate `run_test.go`, `dynamic_parallelism_internal_test.go`.

## Phase 7 — Example, docs, migration proof

- [ ] T060 **RED** `examples/examples_test.go`: `copilot-agy-self-host` plans with zero errors and 1 dynamic instance.
- [ ] T061 **GREEN** migrate `examples/copilot-agy-self-host/main.sofa.hcl`.
- [ ] T062 `AGENTS.md` §5: remove the `006` `dynamic "worker"` exception sentence.
- [ ] T063 `docs/hcl-contract.md` §4: rewrite for `workers = list(object)`.
- [ ] T064 grep proof: no `dynamic "worker"`, `serial =`, `for_each`/`iterator`/`content {` inside `dynamic_worker` outside frozen `docs/stage*` and historical `specs/0xx`.

## Phase 8 — Verification

- [ ] T070 `gofmt -l .` (record actual output; state the line-ending verdict if CRLF is listed)
- [ ] T071 `go vet ./...`
- [ ] T072 `go test ./... -count=1`
- [ ] T073 targeted `-v` runs: `./internal/worker/spec/`, `./internal/plan/`, `./internal/planner/`, `./internal/actor/config/`, `./internal/applyeval/`, `./internal/actor/run/`, `./examples/`
- [ ] T074 `go build ./...`
- [ ] T075 write `.sofa/artifacts/summary.md`
