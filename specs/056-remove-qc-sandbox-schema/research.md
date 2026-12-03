# Research: `qc.sandbox` Touchpoint Inventory

## Method

Searched the repository for `QC.Sandbox`, `qc.Sandbox`, `SandboxOverridden`,
`resolveQCSandbox`, `QCSandbox`, `sandbox qc_audit`, and `sandbox = sandbox.qc_audit`, then
read every hit. No guessing: each row below was verified in source.

## Production touchpoints (change)

| Location | Current behavior | Slice action |
| --- | --- | --- |
| `internal/worker/spec/qc.go` | `qcAllowedAttrs` contains `"sandbox"`; `QCConfig.Sandbox cty.Value`; `optionalBlockReference(block, ctx, "sandbox", "sandbox", "qc")` | Remove all three |
| `internal/worker/spec/json_codec.go` | `QCConfig` Marshal/Unmarshal expose `Sandbox` wire field | Remove wire field and both cty encode/decode calls |
| `internal/worker/spec/session_settings.go` | `SandboxOverridden bool`; `qc.Sandbox` override branch | Remove field/branch; `Sandbox` always `BlockAddress(worker.Sandbox)` |
| `internal/planner/export.go` | `qcS := cfg.QC.Sandbox` fallback + `"sandbox"` key in the `qc` object | Delete fallback and key |
| `internal/applyeval/eval.go` | `Sandbox: defaultNullObject(attrOrNil(val, "sandbox"))` | Delete; never read legacy key |
| `internal/worker/runner/worker_runner.go` | `qcSandbox` resolved from `req.Worker.QC.Sandbox`; `qcIsHost` may differ; `resolvePhasePlatforms` supports mixed phases | `qcSandbox := workSandbox`, `qcIsHost := workIsHost`; collapse platform/launcher plumbing |

## Production touchpoints (verified unchanged)

| Location | Finding |
| --- | --- |
| `internal/actor/config/plan_refs.go` | `collectWorkerRefs` walks only the qc `harness` and `model_provider` object attributes (lines ~347-359) plus `qc.tool_ids` (~578). There is **no** qc sandbox scanning. No change. |
| `internal/server/handlers.go` | `planHasHostSandbox` scans only nodes whose `Kind == "sandbox"` (line ~407). There is **no** qc-specific host-sandbox scanning. No change. |
| `internal/worker/spec/object_decode.go` / `object_source.go` | `writeQCBlock` renders every member except `gatekeepers`/`retry` as an **attribute** of a synthesized `qc` block; list elements therefore fail through `validateNestedBlockSchema` once `"sandbox"` leaves `qcAllowedAttrs`. No bespoke check needed. |
| `internal/worker/spec/deferred.go` | No QC sandbox-specific logic. |

## Test touchpoints (rewrite/remove)

| Location | Current fixture | Action |
| --- | --- | --- |
| `internal/worker/spec/worker_test.go` | `TestQCSandboxAndProfileOverrides` asserts QC sandbox null/override | Replace with rejection + positive coverage |
| `internal/worker/spec/session_settings_test.go` | `QCConfig.Sandbox` and `SandboxOverridden` assertions | Remove field, assert worker inheritance |
| `internal/planner/export_test.go` | `sandbox "sec_audit"` fixture and `qc.sandbox` assertions | Remove fixture/key; add rejection test |
| `internal/planner/worker_test.go` | `TestWorkerQCIndependentSandboxAndProfileDAG` | Worker ancestors only; QC sandbox fails plan |
| `internal/applyeval/eval_test.go` | `discoverCfg.QC.Sandbox` / `authCfg.QC.Sandbox` | Assert no sandbox and surviving overrides |
| `internal/worker/runner/qc_settings_parity_test.go` | `qc.Sandbox = baseSandboxRef("qc")` | Assert worker sandbox parity |
| `internal/actor/node/session_summary_test.go` | QC `Sandbox: refVal("sandbox", "qc")` | Assert `sandbox.work` |
| `internal/worker/runner/host_qc_test.go` | QC host sandbox fixtures; mixed-phase platform test | Make worker sandbox `host`; replace mixed-phase test with same-platform test |
| `internal/worker/runner/{nesting_workspace_test.go,nesting_workspace_integration_test.go,qc_negotiation_test.go,runner_integration_test.go,runner_log_metadata_test.go,runner_test.go}` | `QCConfig.Sandbox` fixtures | Drop field |
| `examples/examples_test.go`, `internal/planner/self_host_example_test.go` | `sandbox.qc_audit` node and QC sandbox assertions | Remove node; assert inheritance from `sandbox.go_dev` |

## Decision

The single source of truth for QC/Gatekeeper sandbox is `worker.sandbox`. Removing the key
from `qcAllowedAttrs` is sufficient for both HCL block and list-element object forms
because list elements are re-rendered through the synthesized `qc` block.
