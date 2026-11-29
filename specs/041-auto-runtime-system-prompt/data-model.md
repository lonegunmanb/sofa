# Data Model: Auto-Injected Runtime & Protocol System Prompt (`041-auto-runtime-system-prompt`)

No persisted state, HCL schema, or Actor state changes. The slice introduces two in-memory value inputs and a small path-layout value used only while rendering prompts.

## `workRuntimeContractInput`

| Field            | Type                                  | Source in `WorkerRunner`                                         | Notes |
|------------------|---------------------------------------|------------------------------------------------------------------|-------|
| `SandboxRuntime` | `string`                              | `workSandbox.Runtime`                                            | `"host"` selects host layout; any other value selects container layout. |
| `WorkingDir`     | `string`                              | `sandboxruntime.DefaultContainerWorkingDir` or `workspaceDir`    | Host mode passes the host workspace directory. |
| `WritablePaths`  | `[]string`                            | `req.Worker.WritablePaths`                                       | Three reachable states: `nil` ⇒ ordinary workspace edits allowed; non-nil empty (`[]`) ⇒ all workspace writes forbidden; non-empty ⇒ globs enumerated. Blank entries are rejected upstream by `worker.spec` decoding and `ComputeWorkspaceMounts`, so they never reach the renderer. Mirrors `ComputeWorkspaceMounts`/`FindUnauthorizedPaths`. |
| `Artifacts`      | `map[string]workerspec.Artifact`      | `req.Worker.Artifacts`                                           | Rendered sorted by `Name`. |
| `Imports`        | `map[string]workerspec.ImportArtifact`| `mergeImportArtifacts(req.Worker.Imports, req.Imports)`           | Declared metadata wins; staging-only requests synthesized as `Name` + `RelPath`. Rendered sorted by `Name`. |
| `TerminateTool`  | `string`                              | terminate binding `EffectiveName()` or `sofa_complete_work`      | Custom `tool_use` alias wins. |
| `Fallbacks`      | `[]workerspec.FallbackConfig`         | `req.Worker.Fallbacks`                                           | Only `agent_escalated` targets are surfaced. |

## `qcRuntimeContractInput`

| Field            | Type                             | Source in `runQCRound`                                           | Notes |
|------------------|----------------------------------|------------------------------------------------------------------|-------|
| `SandboxRuntime` | `string`                         | `qcSandbox.Runtime`                                              | Selects host vs container layout. |
| `WorkingDir`     | `string`                         | `sandboxruntime.DefaultContainerWorkingDir` or `qc-workspace-r<n>` | Host mode passes the QC workspace directory. |
| `Artifacts`      | `map[string]workerspec.Artifact` | `req.Worker.Artifacts`                                           | Rendered sorted by `Name`. |

Both the QC lead audit sentence (`Perform an independent, read-only quality control audit of <workdir> and <artifactsRoot> ...`) and the environment section consume the same resolved `promptPathLayout`. The working-directory line renders `(mounted read-only)` in container mode and `(read-only)` in host mode.

## `mergeImportArtifacts(declared map[string]workerspec.ImportArtifact, staged []artifact.ImportRequest) map[string]workerspec.ImportArtifact`

| Input      | Semantics |
|------------|-----------|
| `declared` | HCL `import_artifact` metadata (`Name`, `Desc`, `Path`); wins on name collision. |
| `staged`   | `NodeExecutionRequest.Imports` staging requests; an entry whose `Name` (falling back to `RelPath`) is absent from `declared` is synthesized as `ImportArtifact{Name, Path: RelPath}`. A blank `Name` MUST fall back to `RelPath` (covered by `TestMergeImportArtifactsStagedEmptyNameFallsBackToRelPath`); only a request with neither is skipped. |

## `promptPathLayout`

| Field           | Container                      | Host                      |
|-----------------|--------------------------------|---------------------------|
| `WorkingDir`    | `/workspace`                   | caller-supplied host path |
| `ArtifactsRoot` | `/.sofa/artifacts`             | `.sofa/artifacts`         |
| `ImportsRoot`   | `/.sofa/imports`               | `.sofa/imports`           |

## Rendering Invariants

- Deterministic output: sorted artifacts and imports, stable bullet order.
- Omitted sections: no imports ⇒ no import block; no artifacts ⇒ no artifact block; no `agent_escalated` fallbacks ⇒ no escalate line.
- Write-boundary wording tracks the enforced mount/matcher semantics exactly: `nil` writable paths ⇒ ordinary edits with `.git/`/`.sofa/` prohibition; explicitly empty `[]` ⇒ all workspace writes forbidden (output artifacts only); non-empty ⇒ verbatim glob list plus the same control-file prohibition. Blank-only lists are unreachable: `worker.spec` decoding rejects `writable_paths must not contain empty strings` and `ComputeWorkspaceMounts` rejects `writable_paths entry must not be empty` before a session starts, which `worker_test.go`, `podman_test.go`, and `internal/planner/writable_paths_boundary_test.go` assert.
- Host mode never renders `/workspace`, `/.sofa/artifacts`, `/.sofa/imports`, or `(mounted read-only)`.
- Path joining uses `path.Join` (slash semantics) so host-relative prompts stay POSIX-style and match `workerspec.Artifact.ContainerPath()` semantics.
- The contract is appended after the user `system_prompt` and any recovery diary; it never replaces user content.