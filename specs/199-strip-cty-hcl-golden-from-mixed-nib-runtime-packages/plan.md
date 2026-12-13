# Implementation Plan: Slice 199

## Approach

Structural-first, behavior-preserving extraction. Each package is decoupled in a
separate step and verified by compiling the touched packages before moving on.

## Step 1 — `nib/artifact`

- Create `internal/artifact/import_spec.go` with `ImportSpec`, `ImportArtifact`,
  path helpers and `ctyjson` wire codec.
- Delete `nib/artifact/json.go`; strip `ImportSpec` from `nib/artifact/types.go`.
- Repoint `nib/artifact.Issue` to `nib/model.Issue`.
- Repoint deprecated aliases in `internal/worker/spec/artifact.go` to
  `internal/artifact`.

## Step 2 — `nib/spec`

- Remove `EvalTolerationsValue` and its cty import from `nib/spec/taints.go`.
- Add `internal/spec/taints_cty.go` with the evaluator; delegate from
  `internal/spec/spec_alias.go`.
- Move the cty-specific test into `internal/spec`.

## Step 3 — `nib/harness`

- Move `LockPlugins`, module scanning and `parseStaticHarnessConfig` into
  `internal/harness/hcl_init.go`.
- Export the minimal lock helpers required by the internal scanner
  (`WriteLockFile`, `ResolveAndVerifyPlugin`, `CanReuseCachedEntry`,
  `CloneLockEntry`, `MergeHarnessConfigs`, `SigningKeysMatch`,
  `MergeSignatureModes`).
- Keep `PluginLockFile`, validation and OpenPGP verification in `nib/harness`.
- Move `lock_test.go` HCL-locking tests to `internal/harness`.

## Step 4 — `nib/harness/runtime`

- Add `internal/harness/options_cty.go` with `MarshalHarnessOptions` and
  `stringMapFromCty` (exported `StringMapFromCty` if needed).
- Change `MaterializeProviderConfig` to accept a pure `ProviderInput`
  (`Headers map[string]string`), and add an internal adapter from
  `provider.Config`.
- Update `internal/worker/runner` call sites to the internal helpers.

## Step 5 — `nib/tool/runtime`

- Add `nib/tool/runtime/tool_spec.go` with `ToolSpecDTO`, `PostconditionDTO`, and
  `PayloadValidator`.
- Change `ToolBinding.Spec` to `ToolSpecDTO`, `PresetInputJSON` remains the only
  preset channel; `InvocationResult` validated payloads become `json.RawMessage`.
- Delegate schema derivation, input/output validation, quote-path checks and
  postconditions to `ExecutorOptions.Validator`.
- Implement `internal/tool/cty_validator.go` with the cty/plan/toolspec logic.
- Update `nib/plan.ToolSpec.RuntimeDTO()` and all binding/compiler call sites.

## Step 6 — Verification

- `gofmt`, `go vet ./...`, package tests, `go run ./scripts/check-go-quality.go`.
- Record residual transitive HCL dependencies owned by Slice 200 / s197.
