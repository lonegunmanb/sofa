# Plan: Issue #130

## Old-Path Parity Table
| Existing path | Existing behavior | New behavior | Caller |
|---|---|---|---|
| `revise_triage { model_provider = ... }` | spec non-nil, Enabled default true | spec non-nil (presence = enabled) | `decodeQCReviseTriage` (`qc.go`) |
| `revise_triage { enabled = false }` | disabled spec | rejected unknown arg `enabled` | `validateNestedBlockSchema` (`qc.go`) |
| no `revise_triage` | nil spec; Effective Enabled=true/Configured=false | nil spec; Effective Enabled=false/Configured=false | `EffectiveReviseTriageSettings` |
| `dynamic "revise_triage"` for_each=[] | golden expands to 0 blocks | nil spec / disabled | `hasDynamicBlocks` + `ExpandDynamicBlocks` |
| dynamic for_each=[1] | expands to 1 block | enabled spec | `decodeQCNestedSettings` |
| dynamic for_each=[1,2] | expands to 2 blocks | error `qc supports at most one revise_triage block` | `decodeQCNestedSettings` |
| plan export | includes `enabled` key | omits `enabled` key | `encodeQCReviseTriage` (`planner/export.go:950`) |
| applyeval plan decode | reads `enabled` (default true) | ignores/absence, presence => spec | `decodeQCReviseTriageFromPlanValMode` (`applyeval/eval.go:1781`) |
| diverge export HCL | writes `enabled = ...` | omits `enabled` | `writeShardReviseTriage` (`diverge/export_hcl.go:673`) |
| diverge self value | includes `enabled` | omits `enabled` | `reviseTriageSelfValue` (`diverge/merge_eval.go:1255`) |
| deferred template | writes `enabled = true` default | omits `enabled` | `writeDeferredQC` (`deferred.go:158`) |
| nib provider addresses | checks `ReviseTriage.Enabled` | `ReviseTriage != nil && ModelProviderSet` | `effectiveNibProviderAddresses` (`nib_task_bridge.go:463`) |
| runner provider refs | checks `rt.Enabled` | `rt != nil` | `activeProviderRefs` (`plan_provider_rehydrate.go:207`) |
| runner gate config | checks `settings.Enabled` | derived from block presence (set in Effective) | `resolveReviseTriageGateConfig` (`revise_triage_phase.go:39`) |

## QC Rework Old-Path Parity Table (Round 1)
| Existing path | Existing behavior | New behavior | Caller |
|---|---|---|---|
| `dynamic "revise_triage"` with unknown upstream `for_each` | Golden `ExpandDynamicBlocks` calls `ElementIterator` on unknown collection and panics during Plan | Guard unknown `for_each` before Golden expansion; skip eager expansion and carry dynamic declaration into deferred expression; evaluate/expand at Apply (other dynamic targets fail with a controlled Plan diagnostic) | `WorkerBlock.Decode` -> `prepareDynamicExpansion` (`schema.go:390`, `dynamic_qc.go`) |
| deferred triage leaf mixing iterator + upstream value | `serializeAttrExpr` writes raw child tokens; Apply replay lacks iterator binding -> unknown variable diagnostic | Deferred dynamic expression binds the declared iterator object (`key`/`value`) at Apply evaluation | `writeDeferredQC` -> `writeDeferredReviseTriage` (`deferred.go:160,176`) |
| planned triage with deferred `model_provider` | Apply rejects `decodeQCReviseTriageFromPlanVal` before deferred replay ("must be a known object") | Allow unknown fields in planned snapshot when deferred replay provides them; validate concrete values after replay | `decodeWorkerConfigFromPlanVal` -> `decodeQCFromPlanValMode` (`eval.go:1119`, post-replay `eval.go:1349`) |
| diverge default merge with dynamic blocks | Grouped by raw syntactic type `"dynamic"`; dynamic gatekeeper dropped; literal vs dynamic triage left duplicated | Group QC override blocks by target block type (label for dynamic, type for literal), preserving unrelated targets and matching literal/dynamic forms | `mergeOriginalBlocks` -> `blockTypeKey`/`containsDynamicBlock` (`merge_eval.go:491,541`) |
| non-triage `dynamic` block with known collection shape but unknown child value | Golden safely expands known map/list/tuple shape using known keys/consumed fields | Preflight only treats unknown/null outer collections as unsafe; known outer collections continue through Golden expansion (unknown child fields preserved), avoiding the `IsWhollyKnown` compatibility regression | `scanDynamicBlock` (`dynamic_qc.go:83`) |
| `dynamic "revise_triage"` with known set containing unknown members | `LengthInt` counts unknown set elements as distinct placeholders, so a set that may deduplicate to one element at Apply is rejected during Plan as >1 blocks | Detect uncertain set cardinality (`IsSetType && !Length().IsKnown()`) and defer to the dynamic triage list path; enforce 0/1/>1 cardinality on the resolved set at Apply | `scanDynamicBlock` -> `triageSetCardinalityUncertain` (`dynamic_qc.go:111,126`) |
| `dynamic "revise_triage"` with known-cardinality singleton set containing an unknown member | `!IsWhollyKnown()` deferred the block even though cardinality is already known, bypassing Plan field validation and allowing deferred Apply to default numeric `timeout` / truncate fractional `max_output_tokens` | Singleton set with unknown member expands eagerly through Golden and Plan validates strict field types/bounds; deferred Apply replay mirrors strict string / finite-whole-integer / range validation instead of lossy defaults or truncation | `scanDynamicBlock` (`dynamic_qc.go:106`) + `applyQCReviseTriageFields` (`eval.go:1855`) |
| `dynamic "revise_triage"` with a sensitivity-marked set (e.g. element contains a `sensitive = true` variable alongside an upstream unknown) | QC-007 routed known-cardinality marked singletons back through Golden, whose `ExpandDynamicBlocks` calls `CanIterateElements` on the marked collection and rejects it with `incorrect type for for_each, must be a collection` | Defer any top-level marked triage collection at `scanDynamicBlock` before the eager singleton path, preserving the original `for_each` expression tokens (and thus `var.<sensitive>` references and marks) in the deferred template; unmarked iterable singletons still expand eagerly and deferred Apply replay enforces strict field validation | `scanDynamicBlock` (`dynamic_qc.go:113`) -> `deferDynamicReviseTriage` (`dynamic_qc.go:132`) |

## Files to Modify
- internal/worker/spec/qc.go
- internal/worker/spec/session_settings.go
- internal/worker/spec/deferred.go
- internal/worker/spec/dynamic_qc.go (new)
- internal/planner/export.go
- internal/applyeval/eval.go
- internal/diverge/export_hcl.go, merge_eval.go
- internal/actor/run/nib_task_bridge.go
- internal/worker/runner/revise_triage_phase.go, plan_provider_rehydrate.go
- tests listed in spec.md
- internal/worker/spec/dynamic_qc_test.go, internal/applyeval/revise_triage_dynamic_qc_test.go, internal/diverge/revise_triage_merge_test.go
- docs/hcl-contract.md, docs/stage13/221-*.md

## Verification
- `go test -race -count=1 ./internal/worker/... ./internal/planner/... ./internal/applyeval/... ./internal/diverge/... ./internal/actor/run/...`
- `golangci-lint run` on touched packages.
