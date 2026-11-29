# Contract: Runtime & Protocol System Prompt Rendering (`041`)

Internal Go contract (unexported, package `runner`). No network or serialized wire format.

## `buildWorkRuntimeContractPrompt(in workRuntimeContractInput) string`

Must return a non-empty Markdown-ish plain-text section that:

1. Names the working directory exactly once (`Working directory: <layout.WorkingDir>`), where `<layout.WorkingDir>` is `/workspace` in container mode and the caller-supplied host workspace path in host mode.
2. Contains the literal prohibition covering `git add`, `git commit`, `git push`, `git checkout`, `git reset`, `git clean`, and states that the sofa host manages checkpoint commits/branch pushes and that `.git/` and `.sofa/` control files must not be modified.
3. Renders the three-state write boundary:
   - `in.WritablePaths == nil`: states ordinary workspace files may be created/modified, excluding `.git/` and `.sofa/` control files.
   - `in.WritablePaths != nil && len(compactStrings(in.WritablePaths)) == 0`: states workspace writes are forbidden — do NOT create, modify, or delete any workspace file (only declared output artifacts may be written), and never touch `.git/` or `.sofa/` control files. At runtime this branch is reached only by an explicitly empty `[]`: blank entries are rejected by `worker.spec` decoding and by `ComputeWorkspaceMounts`, so no launched session can carry a blank-only list (see `worker_test.go`, `podman_test.go`, and `internal/planner/writable_paths_boundary_test.go`).
   - `len(compactStrings(in.WritablePaths)) > 0`: lists each glob verbatim and states the `.git/`/`.sofa/` control-file prohibition.
4. When imports exist, lists the merged `Worker.Imports`/`NodeExecutionRequest.Imports` set as `- <name>: <importsRoot>/<relPath>` (containers `/.sofa/imports/...`, host `.sofa/imports/...`); declared `Worker.Imports` metadata wins when both describe one name.
5. When artifacts exist (sorted by name), lists `- <name> (<type>, required=<bool>, non_empty=<bool>): <artifactsRoot>/<path> — <description>`.
6. Requires `sofa_checkpoint` milestones, requires ending with the terminate tool named by `in.TerminateTool` (default `sofa_complete_work`), and restricts `sofa_request_decision` to blocking ambiguity.
7. Only when `agent_escalated` fallbacks exist: lists the sorted, de-duplicated fallback **names** (the value `sofa_escalate` validates against `allowedFallbacks`) and requires `sofa_escalate`; non-`agent_escalated` fallbacks MUST NOT appear.

## `buildQCRuntimeContractPrompt(in qcRuntimeContractInput) string`

Must return a non-empty section that:

1. States the audit working directory (`- Working directory: <layout.WorkingDir> (mounted read-only)` in container mode; `(read-only)` in host mode) and artifacts root (`<layout.ArtifactsRoot> (read-only)`), forbidding any workspace/artifact modification and any Git write command.
2. When artifacts exist (sorted by name), lists each artifact path and description and points at `git status` / `git diff` for verification.
3. Requires `sofa_qc_open_issues` to open problems, `sofa_qc_resolve_issues` to close verified-fixed issues, and mandates ending with `sofa_qc_submit_verdict`; states `pass` requires zero open issues and `revise` requires at least one open issue.

## `buildQCSystemPrompt(in qcRuntimeContractInput) string`

Composes the full QC system prompt: the layout-aware lead sentence (`Perform an independent, read-only quality control audit of <layout.WorkingDir> and <layout.ArtifactsRoot> against all declared criteria.`) followed by `buildQCRuntimeContractPrompt(in)` separated by a blank line. Host mode MUST NOT contain `/workspace` or `/.sofa/artifacts` anywhere.

## `mergeImportArtifacts(declared map[string]workerspec.ImportArtifact, staged []artifact.ImportRequest) map[string]workerspec.ImportArtifact`

Returns a copy of `declared` plus one synthesized `ImportArtifact` per staging request whose `Name` (else `RelPath`) is not already declared; synthesized entries use `Name` as key and `RelPath` as `Path` so `EffectiveImportRelPath` resolves them. Declared entries are never overwritten. A staging request with a blank `Name` MUST fall back to its `RelPath`; only a request with neither is skipped. Regression coverage: `TestMergeImportArtifactsStagedEmptyNameFallsBackToRelPath` in `internal/worker/runner/prompt_contract_test.go`.

## Path layout mapping

| Sandbox runtime | Workdir (caller-supplied) | Artifacts root | Imports root |
|-----------------|---------------------------|----------------|--------------|
| `host` (trimmed) | host path | `.sofa/artifacts` | `.sofa/imports` |
| anything else | `/workspace` | `/.sofa/artifacts` | `/.sofa/imports` |

## Integration contract

- `WorkerRunner` Work loop: `effectiveSysPrompt = appendPromptSection(effectiveSysPrompt, buildWorkRuntimeContractPrompt(...))` after the diary append, before constructing `workBaseSession`; `Imports` is `mergeImportArtifacts(req.Worker.Imports, req.Imports)`.
- `runQCRound`: `SystemPrompt: buildQCSystemPrompt(qcRuntimeContractInput{...})`, which resolves one `promptPathLayout` for the lead sentence and the environment section.