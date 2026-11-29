# Tasks: Host Auto-Injected Runtime Environment & Protocol System Prompt (`041-auto-runtime-system-prompt`)

**Input**: Design documents from `/specs/041-auto-runtime-system-prompt/`
**Prerequisites**: `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/prompt-contract.md`

## Phase 1: Tests First (Red Phase — MUST fail before implementation)

- [x] T001 [US1][US2] Add `internal/worker/runner/prompt_contract_test.go` (`package runner`) with failing table tests for `buildWorkRuntimeContractPrompt` covering container mode (`/workspace`, `git commit` prohibition, `writable_paths`, `/.sofa/artifacts/...`, `/.sofa/imports/...`, `sofa_checkpoint`, default `sofa_complete_work`), custom terminate tool name, `agent_escalated` escalation listing, `nil` vs empty `writable_paths`, and `runtime = "host"` switching to `.sofa/artifacts/...` / `.sofa/imports/...` / host workspace path.
- [x] T002 [US2] Add failing tests in `prompt_contract_test.go` for `buildQCRuntimeContractPrompt` covering container mode (`/workspace`, `/.sofa/artifacts/...`, read-only wording, `sofa_qc_open_issues`, `sofa_qc_resolve_issues`, `sofa_qc_submit_verdict`, `pass`/`revise` rules) and `runtime = "host"` switching to `.sofa/artifacts/...` / host `qc-workspace` path.
- [x] T003 [US1][US2] Add failing end-to-end assertions in `internal/worker/runner/runner_test.go` that the Work `SessionConfig.SystemPrompt` contains the user prompt + `git commit` prohibition + `writable_paths` entry + `/.sofa/artifacts/report.json` + `sofa_complete_work`, and the QC `SessionConfig.SystemPrompt` contains `/workspace`, `/.sofa/artifacts/report.json`, and `sofa_qc_submit_verdict`.
- [x] T004 [US1] Add a failing end-to-end assertion in `runner_test.go` (or extend an existing custom-terminate scenario) that a custom `terminate_tool_id`/`tool_use` alias appears in the Work `SystemPrompt`.
- [x] T005 Run `go test ./internal/worker/runner/... ./examples/... -count=1` and confirm the new tests fail for the expected reasons (undefined helpers / missing prompt text).

## Phase 2: Implementation (Green Phase)

- [x] T006 [US1][US2] Create `internal/worker/runner/prompt_contract.go` with `workRuntimeContractInput`, `qcRuntimeContractInput`, `promptPathLayout`, `buildWorkRuntimeContractPrompt`, `buildQCRuntimeContractPrompt`, and the small `terminateToolName` / `agentEscalatedFallbackNames` helpers.
- [x] T007 [US1] Wire `buildWorkRuntimeContractPrompt` into the Work attempt loop in `internal/worker/runner/worker_runner.go` via `appendPromptSection` after the diary append, passing `workSandbox.Runtime`, the effective working directory, `req.Worker.WritablePaths`, `req.Worker.Artifacts`, `req.Worker.Imports`, the terminate binding name, and `req.Worker.Fallbacks`.
- [x] T008 [US2] Wire `buildQCRuntimeContractPrompt` into `runQCRound`'s `qcBaseSession.SystemPrompt` using `qcSandbox.Runtime`, the QC working directory, and `req.Worker.Artifacts`.
- [x] T009 [US3] Remove the `# TODO(041)` hand-written runtime/protocol paragraph from `examples/copilot-agy-self-host/main.sofa.hcl`.

## Phase 3: Verification

- [x] T010 Run `gofmt -l .`, `go vet ./...`, and `go test ./... -count=1`; confirm `examples/examples_test.go` stays green and `grep -Rn "TODO(041)" examples/` is empty.
- [x] T011 Refactor while green (deduplicate rendering helpers, confirm deterministic ordering) and re-run T010.

## Phase 4: QC Round 1 Revision (Contract Compliance)

- [x] T012 [US1] Render every artifact with explicit `required=<bool>, non_empty=<bool>` fields in the frozen contract shape (`- <name> (<type>, required=<bool>, non_empty=<bool>): <path> — <description>`) via the shared `renderArtifactLine` helper, preserving name-sorted ordering (addresses QC-001).
- [x] T013 [US1] Add focused `prompt_contract_test.go` coverage for `WritablePaths: []string{}` and all four `required`/`non_empty` boolean combinations asserting the exact contract line format (addresses QC-002). *(Superseded by T018 for the explicit-empty semantics.)*
## Phase 5: QC Round 2 Revision (Contract Shape & Edge Coverage)

- [x] T014 [US1] Render the explicit `.git/`/`.sofa/` control-file prohibition inside the configured `writable_paths` branch (previously only in the unset branch), addressing QC-003.
- [x] T015 [US1] Switch imported-artifact entries to the frozen `- <name>: <path>` shape (with optional ` — <description>` suffix), replacing backticked `->` form, addressing QC-004.
- [x] T016 [US1] Add focused `prompt_contract_test.go` coverage for control-file bans in both writable-path branches, exact container/host import shape, no-escalation omission, sorted/deduplicated `agent_escalated` names, and user→diary→contract ordering via `composeWorkSystemPrompt`, addressing QC-005.

## Phase 6: QC Round 3 Revision (Summary Accuracy)

- [x] T017 [Docs] Correct `/.sofa/artifacts/summary.md` to state all 16 tasks (T001–T016) are complete (previously said 11) and fix the malformed inline backticks on the sample escalation line, addressing QC-006. No production code change; `gofmt`/`go vet ./...`/`go test ./... -count=1` re-verified green.

## Phase 7: Issue #2 Revision — Boundary Defect Fixes (`runtime = "host"` QC prompt, explicit-empty writable paths, staged imports)

**Bug context**: GitHub Issue #2 reports three boundary defects where the rendered prompt diverged from enforced runtime behavior. Red tests MUST fail before the Green edits.

### Red Phase

- [x] T018 [US1] Rewrite `TestBuildWorkRuntimeContractPromptExplicitEmptyWritablePaths` to assert the FORBIDDEN-writes wording (`Workspace writes are forbidden`, `do NOT create, modify, or delete any workspace file`, `.git/`, `.sofa/`), assert it does NOT claim `ordinary workspace files` may be edited, and contrast `WritablePaths: nil` (ordinary edits allowed) against `[]string{}` (forbidden). Blank-entry rendering is explicitly out of scope: T027 removes that unreachable claim. Run and confirm it fails.
- [x] T019 [US2] Add `TestBuildQCSystemPromptHostMode` (plus container counterpart) asserting the full QC system prompt lead sentence uses `<host workdir>` and `.sofa/artifacts`, the environment line says `(read-only)` and never `(mounted read-only)`, and neither `/workspace` nor `/.sofa/artifacts` appears; container mode must still say `(mounted read-only)`. Run and confirm it fails.
- [x] T020 [US1] Add `TestWorkerRunnerInjectsStagedNodeImportsIntoWorkPrompt` in `internal/worker/runner/runner_test.go` passing `NodeExecutionRequest.Imports` for a name absent from `Worker.Imports`, asserting the staged import path appears in the captured Work `SessionConfig.SystemPrompt`, and that declared `Worker.Imports` metadata is still preferred/unchanged. Run and confirm it fails.

### Green Phase

- [x] T021 [US2] Replace the hardcoded `qcAuditSystemPrompt` constant with a layout-aware lead sentence and a `buildQCSystemPrompt(qcRuntimeContractInput)` composer; make `buildQCRuntimeContractPrompt` render `(mounted read-only)` for containers and `(read-only)` for host; update `runQCRound`'s `SystemPrompt` wiring.
- [x] T022 [US1] Distinguish the reachable `WritablePaths` states in `buildWorkRuntimeContractPrompt` (`nil` / non-nil empty / non-empty), matching `ComputeWorkspaceMounts` and `FindUnauthorizedPaths`; blank entries are rejected upstream (T027) so they are not an alternate spelling of the read-only state.
- [x] T023 [US1] Add `mergeImportArtifacts(declared map[string]workerspec.ImportArtifact, staged []artifact.ImportRequest)` and pass `mergeImportArtifacts(req.Worker.Imports, req.Imports)` from the Work loop.

### Verification

- [x] T024 Run `gofmt -l .`, `go vet ./...`, and `go test ./... -count=1`; all green, no regression in container-mode prompt tests or `examples/examples_test.go`.
- [x] T025 Update `spec.md`, `data-model.md`, and `contracts/prompt-contract.md` to freeze the corrected three-state writable semantics, host QC lead-sentence layout, and merged-imports contract.

## Phase 8: QC Round 1 Revision — Align `writable_paths` Contract With Trusted Enforcement

**QC context**: QC-001 (`WRITABLE_PATHS_CONTRACT_MISMATCH`) and QC-002 (`WRITABLE_PATHS_BOUNDARY_COVERAGE`) found that the Phase 7 artifacts claimed an all-blank `writable_paths` list equals an explicit empty list, while `worker.spec` decoding and `ComputeWorkspaceMounts` reject blank entries before launch, and that the suite only exercised the pure renderer. Chosen resolution: keep trusted validation strict and remove the unreachable state from the contract, locking the real boundary with tests.

### Red Phase

- [x] T026 [US1] Add `TestPlannedWorkerWritablePathsBoundaryMatchesSandboxMounts` in `internal/planner/writable_paths_boundary_test.go` first asserting the old claim (all-blank list decodes and mounts `/workspace` read-only). Run and confirm it fails with `worker "work" writable_paths must not contain empty strings`, proving the state is unreachable.
- [x] T027 [US1] Remove the all-blank assertion from `TestBuildWorkRuntimeContractPromptExplicitEmptyWritablePaths` and document in the test that `worker.spec` decoding and `ComputeWorkspaceMounts` reject blank entries before the renderer runs.

### Green Phase

- [x] T028 [US1] Add `TestDecodeWorkerWritablePathsExplicitEmptyAndBlankRejection` in `internal/worker/spec/worker_test.go`: unset ⇒ `nil`, `[]` ⇒ non-nil empty, `["internal/**"]` ⇒ verbatim, blank entries ⇒ error containing `must not contain empty strings`.
- [x] T029 [US1] Add a whitespace-only rejection subtest to `TestComputeWorkspaceMounts` in `internal/sandbox/runtime/podman_test.go` alongside the existing `[]` ⇒ single read-only `/workspace` assertion.
- [x] T030 [US1] Rewrite the planner test with the enforced semantics: absent ⇒ `nil` + read-write `/workspace`, `[]` ⇒ non-nil empty + read-only `/workspace`, blank entries ⇒ plan error (`worker "work" writable_paths must not contain empty strings`) so no session can launch.
- [x] T031 [US1] Correct `spec.md` (US1 contract list, edge cases, FR-003), `data-model.md` (input table + rendering invariants), and `contracts/prompt-contract.md` (three-state boundary) to state that blank entries are rejected before launch and that the reachable states are exactly `nil`, `[]`, and non-blank globs.

### Verification

- [x] T032 Run `gofmt -l .`, `go vet ./...`, and `go test ./... -count=1`; all green.
- [x] T033 Update `/.sofa/artifacts/summary.md` with the enforcement-aligned semantics and the new boundary tests.
- [x] T034 List every delivered Slice 041 file in the summary's "Files changed" inventory (QC-003), matching `git diff --name-only 6bf9c27..HEAD`: both runner files, all five test files incl. `internal/planner/writable_paths_boundary_test.go`, and the four spec artifacts.

## Phase 9: QC Round 3 Revision — Regression Coverage for the Staged-Import Name Fallback

**QC context**: QC-004 (`tdd_and_tests`) found the FR-008 fallback from a blank staged `ImportRequest.Name` to `RelPath` had no regression test; runner-package coverage confirmed `prompt_contract.go` line 270 was never executed. Resolution: add focused coverage only — production behavior is already correct and unchanged.

### Red Phase

- [x] T035 [US1] Add `TestMergeImportArtifactsStagedEmptyNameFallsBackToRelPath` in `internal/worker/runner/prompt_contract_test.go` (white-box `package runner`): staged `{Name: "", RelPath: "staged/only"}`, `{Name: "   ", RelPath: "staged/blank-name"}`, and `{Name: "", RelPath: ""}` merge to exactly the two RelPath-keyed entries with `Name == Path == RelPath`, the degenerate request is skipped, and both fallback lines render in the Work contract. Mutation check (replacing the fallback assignment with `_ =`) confirmed the test fails, proving it guards the uncovered branch.

### Green Phase

- [x] T036 [Docs] Record the blank-`Name` → `RelPath` MUST and its regression test in `contracts/prompt-contract.md` and `data-model.md`; update `/.sofa/artifacts/summary.md` and keep the "Files changed" inventory at the exact 11-file `git diff --name-only 6bf9c27..HEAD` set.

### Verification

- [x] T037 Run `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`, and `go test ./examples/... -count=1`; all green. Coverage now reports `prompt_contract.go:270` executed.
