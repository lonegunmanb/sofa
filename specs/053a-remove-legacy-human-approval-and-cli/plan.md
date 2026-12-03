# Implementation plan — Slice 053a

## Constitution Check

| Principle | Compliance |
| :--- | :--- |
| I. Spec-First Delivery | This `spec.md` → `plan.md` → `data-model.md` → `contracts/` → `tasks.md` set is authored before any production edit. |
| II. Strict TDD | Every group in `tasks.md` lists RED tests before GREEN implementation; failures were observed for the expected reason (`unsupported argument` absent, `undefined:` symbols, stale flags accepted). |
| III. Pure Core & Real-Dependency Boundaries | Removal-only changes; schema/plan/apply tests stay in Tier 1 with no containers or network. |
| IV. Runtime Enforcement Over Prompt Trust | Publication remains gated deterministically by gatekeeper + QC + epoch fencing; no prompt-based gate is added. |
| V. Single-Node & Distributed Parity | `LocalNodeControlPlane` and `RemoteNodeControlPlane` lose the same three legacy methods, keeping parity. |
| VI. Research-First & Surgical Sizing | This slice is removal + CLI rendering only; no new dependency, no `golden` re-implementation, no WebUI work (053b). |

**No new dependencies.** `go.mod` / `go.sum` are untouched.

**No `golden` re-implementation.** `human_approval` is removed from the existing whitelist
maps consumed by the existing `golden` decoders; no new validation layer is introduced.

## File-by-file delta map

### Group A — HCL decode / plan

| File | Delta |
| :--- | :--- |
| `internal/worker/spec/schema.go` | Drop `human_approval` from `workerAttributes`; drop `Config.HumanApproval`; delete the `optionalKnownString` decode/default block. |
| `internal/worker/spec/fallback.go` | Drop `human_returned_upstream` from `allowedFallbackTriggers`. |
| `internal/merge/spec/schema.go` | Drop `human_approval` from `mergeAttributes`, `Config.HumanApproval`, the `"optional"` default and the decode block. |
| `internal/planner/export.go` | Drop the `human_approval` key from the worker and merge exported config objects. |
| `internal/applyeval/eval.go` | Drop `MaterializedMerge.HumanApproval`, the merge read/default, and the worker decode read. Legacy archives keep loading because unknown attributes are ignored. |
| `internal/worker/spec/object_decode.go` | **No production change** — object members are re-synthesized into an HCL body validated by the shared worker decoder; verified by test. |

### Group B — runner / node actor / REST

| File | Delta |
| :--- | :--- |
| `internal/worker/runner/types.go` | Remove `ApprovalTarget`, `ApprovalRecord`, `PendingPublication`, `NodeOutcome.PendingApproval`, the three `NodeControlPlane` methods, persisted/loaded fields, local fields, `SetApproval`/`ClearApproval`, clone helpers. |
| `internal/worker/runner/worker_runner.go` | Delete the `PendingPublication` recovery short-circuit; rename `handleApprovalAndPublish` → `publishWorkBranch` and strip the approval gate + `human_returned_upstream` fallback. |
| `internal/actor/node/types.go` | Remove `DecisionKindHumanApproval`, card approval fields, submit approval fields, `NodeState` pending/approval fields and the three req/resp pairs. Keep all trap types/fields. |
| `internal/actor/node/actor.go` | Remove persisted pending/approval fields, clone/clear/get-state wiring, approval invalidation, `DecisionKindHumanApproval` branch, the three actor methods, the `PendingApproval` card case, the clone helpers and the stub methods. |
| `internal/actor/node/control_plane_client.go` | Remove the three remote control-plane methods. |
| `internal/server/handlers.go` | Remove `NodeDetailResponse.PendingPublication/Approval` + assignments; strip legacy approval fields from `handleRespondDecision` parsing and `SubmitDecisionReq`. |

### Group C — CLI

| File | Delta |
| :--- | :--- |
| `internal/cli/apply_cmd.go` | Rewrite `printDecisionHint` per card kind (trap human / trap PR closed / generic). No stdin prompt. |
| `internal/cli/ops_cmd.go` | Remove five legacy flags; validate resolvable trap cards; render richer `decisions list`. |

### Group D — examples + docs

| File | Delta |
| :--- | :--- |
| `examples/copilot-agy-self-host/{main.sofa.hcl,variables.sofa.hcl}` | Remove all `human_approval` sites and both variables. |
| `examples/copilot-self-host/{main.sofa.hcl,variables.sofa.hcl}` | Same. |
| `examples/examples_test.go` | Remove the CLI-flag variable and both `HumanApproval` assertions. |
| `docs/hcl-contract.md` | Remove worker/merge samples + `human_returned_upstream`; add the removal note. |
| `docs/architecture-contract.md` | Update the NodeActor row and the publication-gate paragraph. |
| `README.md`, `readme-en.md` | Remove `human_approval` from HCL samples and variable blocks; adjust the adjacent sentence. |

## TDD order

1. Group A RED: schema/fallback/object/export/applyeval tests.
2. Group A GREEN: whitelist + field removal (makes RED pass and deletes old positive rows).
3. Group B RED: migrate node/runner tests to trap semantics + publication-without-gate.
4. Group B GREEN: runner/node/server removal.
5. Group C RED: CLI hint/respond contract tests.
6. Group C GREEN: CLI rewrite.
7. Group D: examples/docs (validated by `examples_test.go` + residue greps).
8. Gates: `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`, residue greps.

## Rollback story

Each group is independently revertible: reverting Group A restores the whitelist decode;
reverting Group B restores the approval runtime; reverting Group C restores the CLI flags.
Archived `.sofaplan` compatibility is preserved because Group A only *stops reading* the
attribute, so a rollback never has to migrate archives in either direction.
