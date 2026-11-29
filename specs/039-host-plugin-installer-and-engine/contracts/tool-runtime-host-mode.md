# Contract: Tool runtime host mode and Windows naming (`internal/tool/runtime`)

## Compiler

- `CompilerOptions` fields unchanged.
- `TargetOS == "windows"`:
  - cache binary name `tool.exe` (already implemented, must not regress);
  - `CompiledTool.ContainerPath == "/.sofa/tools/<toolID>.exe"`;
  - `StageToolsDir` writes `<destToolsDir>/<toolID>.exe` (mode `0755` semantics unchanged).
- `TargetOS ∈ {linux, darwin}`: identical to current behavior (`tool`, `/<.sofa/tools>/<toolID>`,
  `<destToolsDir>/<toolID>`).

## `ExecutorOptions` (fields appended at the end)

| Field | Type | Meaning |
| --- | --- | --- |
| `HostMode` | `bool` | Execute tools on the host instead of a container. |
| `HostToolsDir` | `string` | Absolute host directory containing staged `<toolID>[.exe]`. |

Existing fields `WorkspaceDir`, `ImportsDir`, `BundleDir`, `Exec`, `LookupEnv`, `Functions` keep their positions
and semantics.

## `Invoke` — container mode (unchanged)

- `go_tool`: `/.sofa/tools/<toolID>` with workdir `/workspace`, `env == nil`.
- `external_tool`: `materializeExternalToolEnv` + `ResolveContainerWorkDir` +
  `RelocateBundleCommandArgs` → `/.sofa/bundle/<rel>`; error redaction unchanged.

Container mode output MUST be byte-identical to the pre-slice implementation.

## `Invoke` — host mode (`HostMode == true`)

- `go_tool`: command `<HostToolsDir>/<toolID>` plus `.exe` when `runtime.GOOS == "windows"`; workdir
  `WorkspaceDir`; env = sanitized host base environment + static `binding.Env` + `binding.EnvRefs`.
- `external_tool`: workdir `ResolveHostWorkingDir(WorkspaceDir, binding.Spec.WorkingDir)`, program
  `RelocateBundleCommandArgsForHost(binding.Spec.Program, BundleDir, WorkspaceDir)`, same env composition.
- `Exec` is still the injected `ContainerExecFunc`; the caller wires `HostEngine.Exec` (container name ignored).
- `env_refs`/`api_key_ref` resolution and `redactSecrets` behavior are identical; no secret may appear in
  returned stdout/stderr/errors.
