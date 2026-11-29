# Summary: `sandbox { container_nesting { ... } }` HCL Contract, Plan Serialization & System-Prompt Injection

**Slice**: `042-container-nesting-schema-and-prompt`
**Status**: Complete — all verification gates green.

## 1. Files Changed (all additive / in-scope)

| File | Change |
| --- | --- |
| `internal/sandbox/spec/schema.go` | `DefaultNestedPodmanImage` / `DefaultNestedDockerImage` / `DefaultNestingStartupTimeout`; `ContainerNestingSpec`; `ContainerNestingBlock`; `SandboxBlock.NestingBlocks`; `SandboxConfig.ContainerNesting`; single shared `containerNestingSpec()` derivation helper; `validateContainerNesting()` / `validateRegistryMirror()`; shared `validateResources()`; deep-copy in `cloneSandboxConfig()` via `cloneResourcesSpec()` / `cloneContainerNestingSpec()`; `json` tags `cpus`/`memory` on `ResourcesSpec`. |
| `internal/sandbox/spec/schema_test.go` | 9 new test functions (defaults, overrides, absent, `Value()` shape pin, rejection matrix incl. leading/trailing whitespace, `Validate()` matrix incl. leading/trailing whitespace, deep-copy independence, unknown-arg/block strictness, unplanned-config shared derivation, verbatim-derivation preservation). |
| `internal/planner/export.go` | `encodeSandboxConfig` now emits `container_nesting` (typed null when nil); extracted `encodeResourcesSpec()` / `encodeContainerNesting()`. Existing attribute names/types unchanged. |
| `internal/planner/export_test.go` | `TestExportPlanContainerNestingRoundTrip` (full 1:1 field + cty type assertion through HCL → plan → `plan.Marshal` → `plan.Unmarshal`) and `TestExportPlanContainerNestingAbsentIsNull`. |
| `internal/actor/run/run_actor.go` | `decodeSandboxFromPlanConfig` decodes `container_nesting` (incl. `privileged` bool and nested `resources`); new `decodeResourcesFromPlanConfig()` helper. |
| `internal/actor/run/container_nesting_decode_test.go` | NEW: decode round-trip, typed-null stays nil, and legacy plan without the attribute remains readable. |
| `internal/worker/runner/prompt_contract.go` | `ContainerNesting *sandboxspec.ContainerNestingSpec` on both input structs; `nestedEngineSocketPath` constant; `renderContainerNestingSection(layout, nesting)`; wired into Work (`## Runtime & Protocol Constraints`) and QC (`## Read-Only Audit Environment`). |
| `internal/worker/runner/prompt_contract_test.go` | Full-prompt golden byte-identity for nil nesting (Work + QC), podman/docker section content and ordering for Work + QC, host-layout path consistency. |
| `internal/worker/runner/worker_runner.go` | Pass `workSandbox.ContainerNesting` and `qcSandbox.ContainerNesting` into the prompt inputs. No other gating. |
| `internal/worker/runner/runner_test.go` | `TestWorkerRunnerInjectsContainerNestingIntoWorkAndQCPrompts` end-to-end SystemPrompt assertion. |
| `docs/hcl-contract.md` | New `container_nesting` subsection: grammar, deterministic default table, podman/docker/nerdctl vs host/kirk compatibility matrix, per-scenario exact error strings, `registry_mirror` constraints, nested resources, privilege invariant, prompt-injection contract. |
| `specs/042-container-nesting-schema-and-prompt/{spec,plan,tasks}.md` | Spec-first artifacts (all tasks checked off). |

Untouched as required: `internal/sandbox/runtime/sidecar.go`, `internal/git/cli.go`, `internal/worker/runner/nesting_workspace.go`, and any `043`/`044`-owned file. No exported symbol renamed or reformatted.

## 2. Exported API surface `043` / `044` may rely on

```go
// internal/sandbox/spec
const (
    DefaultNestedPodmanImage     = "quay.io/podman/stable:v5.4"
    DefaultNestedDockerImage     = "docker:27-dind-rootless"
    DefaultNestingStartupTimeout = "45s"
)

type ContainerNestingSpec struct {
    Runtime        string
    Image          string
    Privileged     bool
    StartupTimeout string
    RegistryMirror string
    Resources      *ResourcesSpec
}

type ContainerNestingBlock struct { /* HCL decode only */ }

type SandboxBlock struct {
    // ...
    NestingBlocks []ContainerNestingBlock // hcl:"container_nesting,block"
}

type SandboxConfig struct {
    // ...
    ContainerNesting *ContainerNestingSpec // json:"ContainerNesting,omitempty"
}
```

Guarantees `043`/`044` can depend on:

- `SandboxConfig.ContainerNesting` is **always resolved** (defaults already applied) when the HCL declared `container_nesting`; `nil` otherwise.
- `cloneSandboxConfig()` deep-copies `ContainerNesting` **and** its nested `ResourcesSpec` — no pointer aliasing across nodes or plan re-uses.
- `SandboxConfig.Validate()` already rejects every illegal nesting shape at plan time, so the Sidecar engine can treat a non-nil `ContainerNesting` as trusted-but-well-formed input: `Image` and `RegistryMirror` are guaranteed non-empty and whitespace-free, `Runtime` is exactly `podman`/`docker`, and `StartupTimeout` is a positive Go duration.
- Declared strings are never rewritten by derivation (QC-001), so any accepted value in the persisted plan is exactly the operator-authored value.
- Plans round-trip losslessly through `.sofaplan` (`container_nesting` is a cty attribute, decoded by `decodeSandboxFromPlanConfig`), so standalone and distributed worker paths observe identical nesting semantics.

## 3. TDD evidence (Red → Green → Refactor)

| Red test | Observed first failure | Now |
| --- | --- | --- |
| `TestSandboxBlockContainerNestingDefaults` / `…ExplicitOverrides` / `…Rejections` / `…KeepsValueShape` | `go vet ./internal/sandbox/spec/` → `undefined: DefaultNestedPodmanImage` | PASS |
| `TestExportPlanContainerNestingRoundTrip` | `sandbox.nesting_env(...) Decode error: Unsupported block type; Blocks of type "container_nesting" are not expected here.` | PASS |
| `TestExportPlanContainerNestingAbsentIsNull` | `panic: value has no attribute of that name` on `Config.GetAttr("container_nesting")` | PASS |
| `TestDecodeSandboxFromPlanConfigContainerNesting` | `cfg.ContainerNesting undefined (type spec.SandboxConfig has no field or method ContainerNesting)` | PASS |
| `TestBuildWorkRuntimeContractPrompt…ContainerNestingPodman/Docker`, `TestBuildQC…` | `unknown field ContainerNesting in struct literal of type workRuntimeContractInput` | PASS |
| `TestBuildWorkRuntimeContractPromptNilContainerNestingByteIdentical` / QC twin | same compile failure; golden strings captured from pre-change production output | PASS (byte-identical) |
| `TestWorkerRunnerInjectsContainerNestingIntoWorkAndQCPrompts` | compile failure, then (after first implementation) a genuine behavioural failure: the Work attempt reworked because the required artifact was not written, consuming the QC opener → `expected host tool "sofa_qc_submit_verdict"` + `panic: test timed out after 1m40s` | PASS |
| **QC-001 revision:** `…Rejections/image_with_leading_whitespace`, `/image_with_trailing_whitespace`, `/inner_runtime_with_surrounding_whitespace`, `/startup_timeout_with_surrounding_whitespace`, `/registry_mirror_with_leading_whitespace`, `/registry_mirror_with_trailing_whitespace`; `TestSandboxConfigValidateContainerNesting` leading/trailing variants; `TestSandboxBlockContainerNestingPreservesDeclaredStringsVerbatim` | `An error is expected but got nil.` for all six HCL cases (derivation trimmed the values before validation), and `expected: " bad-image " actual: "bad-image"` for the preservation test | PASS |

Notable Refactor step: after the first implementation, `SandboxConfig` had gained `json` tags on its pre-existing fields. Because `SandboxConfig` is embedded in Dapr actor-state payloads (`internal/actor/node/types.go`, `internal/actor/merge/types.go`, `internal/worker/daemon/daemon.go`), those tags were reverted so the wire format stays additive; only `ContainerNesting` is tagged (`omitempty`). Go's case-insensitive JSON unmarshalling keeps legacy `CPUs`/`Memory` keys readable after the `ResourcesSpec` re-tag.

## 4. Gate results

| Command | Result |
| --- | --- |
| `gofmt -l .` | empty output |
| `go vet ./...` | clean |
| `go vet -tags integration ./...` | clean |
| `go test ./... -count=1` | all packages `ok`, zero failures |
| `go test ./internal/sandbox/spec/... ./internal/planner/... ./internal/plan/... ./internal/worker/runner/... ./internal/actor/run/... -count=1` | all `ok` |

No test was skipped, weakened, or deleted; the only test edit after the first green run was correcting an over-strict assertion (`IsKnown()` is `true` for a known null after a messagepack round-trip) and supplying the Work artifact in the new e2e test.

## 5. Deviations & Limitations

1. **`SandboxBlock.Value()` intentionally unchanged.** No `container_nesting` attribute was added to the `cty.ObjectVal` returned by `Value()`; it keeps exactly `address`/`kind`/`name`/`runtime`/`image`/`network`. Existing consumers (`worker`/`qc` sandbox references, merge extraction, gatekeeper wiring) read only those keys, and `TestSandboxBlockContainerNestingKeepsValueShape` pins the six-attribute shape. The nesting contract travels via `SandboxConfig.ContainerNesting` / the plan-node `container_nesting` attribute, not via `Value()`.
2. **`SandboxConfig()` cannot surface derivation errors.** The accessor has no error channel, so a duplicate-`container_nesting` block yields `nil` nesting there. `ExecuteDuringPlan()` is the authoritative rejection path and always runs before a decoded block is consumed (verified by `decodeSandboxBlock`, which calls it).
3. **Derivation never normalises declared strings** (QC-001 fix). `containerNestingSpec()` copies `runtime`, `image`, `startup_timeout` and `registry_mirror` verbatim from the HCL block; it deliberately does **not** `strings.TrimSpace` them. Leading/trailing whitespace therefore survives into `SandboxConfig.Validate()` and is rejected there (`image must not contain whitespace`, `registry_mirror must be a valid http(s) URL`, `runtime must be podman or docker`, `startup_timeout must be a positive duration`) instead of being silently trimmed into an accepted, rewritten value. Only omitted attributes take defaults; explicit values are never altered.
4. **Resources error text is shared, not prefixed.** Nested `resources` reuses the exact outer messages (`sandbox resources cpus must be a positive number`, `sandbox resources memory must use a container memory size`), which the blueprint's "完全一致的校验逻辑" asks for. Only the duplicate-block messages carry the `container_nesting` scope.
5. **`ContainerNestingBlock` decoding is fully delegated to `golden`/`gohcl`.** Unknown arguments and unknown nested blocks inside `container_nesting` are rejected natively (`An argument named "bogus" is not expected here`, `Blocks of type "bogus" are not expected here`) — no custom checks were written, per the constitution.
6. **No runtime behaviour.** Slice `042` only freezes the schema, plan persistence and prompt text. The Sidecar engine, named volumes, `trusted-repo`, runner workspace layout, and actual socket/watchdog enforcement remain `043`/`044`.

## 6. Prerequisite Assumptions

- `038` (host sandbox schema + dev guard) and `041` (auto runtime system prompt) are already merged; the new nesting rejection runs *before* the `runtime == "host"` early-return branch in `SandboxConfig.Validate()`, so a host sandbox that declares `container_nesting` fails with the nesting compatibility message rather than a host-specific one.
- `plan.Marshal` / `plan.Unmarshal` keep using generic `cty` messagepack (`internal/plan/codec.go` untouched), so any future `container_nesting` field addition must also be added to both `encodeContainerNesting` and `decodeSandboxFromPlanConfig`.
- Prompt assembly order is frozen: the nested-engine section is emitted inside `## Runtime & Protocol Constraints` (Work) and `## Read-Only Audit Environment` (QC), before the protocol-tool sections. `ContainerNesting == nil` produces byte-identical output to the pre-042 prompts, which is asserted against full-prompt goldens.
- Paths in prompt assertions are derived from production `promptPathLayout`, never hardcoded, so host-mode sandboxes render their own working directory in the shared-`/tmp` sentence (covered by `TestBuildWorkRuntimeContractPromptContainerNestingHostLayoutKeepsHostPaths`).
