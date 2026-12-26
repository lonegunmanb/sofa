package runner

import (
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildWorkRuntimeContractPromptContainerMode(t *testing.T) {
	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		WritablePaths:  []string{"internal/**", "specs/**"},
		Artifacts: map[string]workerspec.Artifact{
			"summary": {Name: "summary", Type: "file", Path: "summary.md", Description: "Change summary.", Required: true, NonEmpty: true},
		},
		Imports: map[string]workerspec.ImportArtifact{
			"spec_bundle": {Name: "spec_bundle", Desc: "Spec bundle", Path: "bundle"},
		},
		TerminateTool: "sofa_complete_work",
		Fallbacks: []workerspec.FallbackConfig{
			{Name: "replan", On: []string{"agent_escalated"}, Target: "worker.plan"},
			{Name: "unrelated_fallback", On: []string{"qc_exhausted"}, Target: "worker.impl"},
		},
	})

	assert.Contains(t, prompt, "Working directory: /workspace")
	assert.Contains(t, prompt, "git add")
	assert.Contains(t, prompt, "git commit")
	assert.Contains(t, prompt, "git push")
	assert.Contains(t, prompt, "git checkout")
	assert.Contains(t, prompt, "git reset")
	assert.Contains(t, prompt, "git clean")
	assert.Contains(t, prompt, "Allowed writable paths")
	assert.Contains(t, prompt, "internal/**")
	assert.Contains(t, prompt, "specs/**")
	assert.Contains(t, prompt, ".git/")
	assert.Contains(t, prompt, ".sofa/")
	assert.NotContains(t, prompt, "`internal/**` ->")
	assert.Contains(t, prompt, "/.sofa/rw/artifacts/summary.md")
	assert.Contains(t, prompt, "- spec_bundle: /.sofa/ro/imports/bundle")
	assert.NotContains(t, prompt, "`spec_bundle` ->")
	assert.Contains(t, prompt, "Change summary.")
	assert.Contains(t, prompt, "sofa_checkpoint")
	assert.Contains(t, prompt, "sofa_complete_work")
	assert.Contains(t, prompt, "sofa_request_decision")
	assert.Contains(t, prompt, "sofa_escalate")
	assert.Contains(t, prompt, "replan")
	assert.NotContains(t, prompt, "unrelated_fallback")
}

func TestBuildWorkRuntimeContractPromptWithoutWritablePaths(t *testing.T) {
	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "docker",
		WorkingDir:     "/workspace",
		TerminateTool:  "sofa_complete_work",
	})

	assert.Contains(t, prompt, "ordinary workspace files")
	assert.Contains(t, prompt, ".git/")
	assert.NotContains(t, prompt, "Allowed writable paths")
	assert.NotContains(t, prompt, "Imported artifacts")
	assert.NotContains(t, prompt, "Declared output artifacts")
	assert.NotContains(t, prompt, "sofa_escalate")
}

func TestBuildWorkRuntimeContractPromptExplicitEmptyWritablePaths(t *testing.T) {
	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		WritablePaths:  []string{},
		TerminateTool:  "sofa_complete_work",
	})

	// An explicitly empty (non-nil) writable_paths set is the only reachable read-only-workspace
	// state: worker HCL decoding rejects blank entries and sandbox mount validation rejects them
	// again, so blank globs never reach this renderer. Both rejection boundaries are covered by
	// TestDecodeWorkerWritablePathsExplicitEmptyAndBlankRejection,
	// TestComputeWorkspaceMounts, and TestPlannedWorkerWritablePathsBoundaryMatchesSandboxMounts.
	assert.Contains(t, prompt, "Workspace writes are forbidden")
	assert.Contains(t, prompt, "do NOT create, modify, or delete any workspace file")
	assert.Contains(t, prompt, ".git/")
	assert.Contains(t, prompt, ".sofa/")
	assert.NotContains(t, prompt, "ordinary workspace files")
	assert.NotContains(t, prompt, "Allowed writable paths")
	assert.NotContains(t, prompt, "`internal/**`")

	// A nil (unset) writable_paths set keeps ordinary workspace edits legal.
	nilGlobs := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		TerminateTool:  "sofa_complete_work",
	})
	assert.Contains(t, nilGlobs, "ordinary workspace files")
	assert.NotContains(t, nilGlobs, "Workspace writes are forbidden")
}

func TestBuildWorkRuntimeContractPromptArtifactBooleanFlags(t *testing.T) {
	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		Artifacts: map[string]workerspec.Artifact{
			"alpha":   {Name: "alpha", Type: "file", Path: "alpha.txt", Required: true, NonEmpty: true, Description: "Alpha output."},
			"bravo":   {Name: "bravo", Type: "file", Path: "bravo.txt", Required: true, NonEmpty: false},
			"charlie": {Name: "charlie", Type: "directory", Path: "charlie", Required: false, NonEmpty: true},
			"delta":   {Name: "delta", Type: "file", Path: "delta.txt", Required: false, NonEmpty: false},
		},
		TerminateTool: "sofa_complete_work",
	})

	assert.Contains(t, prompt,
		"- alpha (file, required=true, non_empty=true): /.sofa/rw/artifacts/alpha.txt — Alpha output.")
	assert.Contains(t, prompt,
		"- bravo (file, required=true, non_empty=false): /.sofa/rw/artifacts/bravo.txt")
	assert.Contains(t, prompt,
		"- charlie (directory, required=false, non_empty=true): /.sofa/rw/artifacts/charlie")
	assert.Contains(t, prompt,
		"- delta (file, required=false, non_empty=false): /.sofa/rw/artifacts/delta.txt")

	assert.Less(t,
		strings.Index(prompt, "- alpha "),
		strings.Index(prompt, "- bravo "),
		"artifacts must be listed sorted by name",
	)
}

func TestBuildWorkRuntimeContractPromptCustomTerminateTool(t *testing.T) {
	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "nerdctl",
		WorkingDir:     "/workspace",
		TerminateTool:  "submit_result",
	})

	assert.Contains(t, prompt, "submit_result")
	assert.NotContains(t, prompt, "sofa_complete_work")
}

func TestBuildWorkRuntimeContractPromptHostMode(t *testing.T) {
	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "host",
		WorkingDir:     "/tmp/sofa/run/workspace",
		WritablePaths:  []string{"internal/**"},
		Artifacts: map[string]workerspec.Artifact{
			"summary": {Name: "summary", Type: "file", Path: "summary.md", Description: "summary", Required: true},
		},
		Imports: map[string]workerspec.ImportArtifact{
			"bundle": {Name: "bundle", Path: "bundle"},
		},
		TerminateTool: "sofa_complete_work",
	})

	assert.Contains(t, prompt, "Working directory: /tmp/sofa/run/workspace")
	assert.Contains(t, prompt, ".sofa/artifacts/summary.md")
	assert.Contains(t, prompt, "- bundle: .sofa/imports/bundle")
	assert.NotContains(t, prompt, "`bundle` ->")
	assert.NotContains(t, prompt, "/.sofa/rw/artifacts")
	assert.NotContains(t, prompt, "/.sofa/artifacts")
	assert.NotContains(t, prompt, "/.sofa/ro/imports")
	assert.NotContains(t, prompt, "/.sofa/imports")
}

func TestBuildQCRuntimeContractPromptContainerMode(t *testing.T) {
	prompt := buildQCRuntimeContractPrompt(qcRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		Artifacts: map[string]workerspec.Artifact{
			"summary": {Name: "summary", Type: "file", Path: "summary.md", Description: "Change summary.", Required: true, NonEmpty: true},
			"report":  {Name: "report", Type: "file", Path: "report.json", Description: "Report.", Required: true},
		},
	})

	assert.Contains(t, prompt, "/workspace")
	assert.Contains(t, prompt, "/.sofa/rw/artifacts/summary.md")
	assert.Contains(t, prompt, "/.sofa/rw/artifacts/report.json")
	assert.Contains(t, prompt, "read-only")
	assert.Contains(t, prompt, "git status")
	assert.Contains(t, prompt, "git diff")
	assert.Contains(t, prompt, "sofa_qc_open_issues")
	assert.Contains(t, prompt, "sofa_qc_resolve_issues")
	assert.Contains(t, prompt, "sofa_qc_submit_verdict")
	assert.Contains(t, prompt, "pass")
	assert.Contains(t, prompt, "revise")
	assert.Less(t,
		strings.Index(prompt, "/.sofa/rw/artifacts/report.json"),
		strings.Index(prompt, "/.sofa/rw/artifacts/summary.md"),
		"artifacts must be listed sorted by name",
	)
}

func TestBuildQCRuntimeContractPromptHostMode(t *testing.T) {
	prompt := buildQCRuntimeContractPrompt(qcRuntimeContractInput{
		SandboxRuntime: "host",
		WorkingDir:     "/tmp/sofa/run/qc-workspace-r1",
		Artifacts: map[string]workerspec.Artifact{
			"summary": {Name: "summary", Type: "file", Path: "summary.md", Description: "summary"},
		},
	})

	assert.Contains(t, prompt, "/tmp/sofa/run/qc-workspace-r1")
	assert.Contains(t, prompt, ".sofa/artifacts/summary.md")
	assert.NotContains(t, prompt, "/.sofa/rw/artifacts")
	assert.NotContains(t, prompt, "/.sofa/artifacts")
	assert.Contains(t, prompt, "sofa_qc_submit_verdict")
}

func TestBuildQCSystemPromptContainerMode(t *testing.T) {
	prompt := buildQCSystemPrompt(qcRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
	})

	assert.Contains(t, prompt,
		"Perform an independent, read-only quality control audit of /workspace and /.sofa/rw/artifacts against all declared criteria.")
	assert.Contains(t, prompt, "Working directory: /workspace (mounted read-only)")
	assert.Contains(t, prompt, "Artifacts root: /.sofa/rw/artifacts (read-only)")
	assert.Contains(t, prompt, "sofa_qc_submit_verdict")
}

func TestBuildQCSystemPromptHostMode(t *testing.T) {
	prompt := buildQCSystemPrompt(qcRuntimeContractInput{
		SandboxRuntime: "host",
		WorkingDir:     "/tmp/sofa/run/qc-workspace-r1",
	})

	assert.Contains(t, prompt,
		"Perform an independent, read-only quality control audit of /tmp/sofa/run/qc-workspace-r1 and .sofa/artifacts against all declared criteria.")
	assert.Contains(t, prompt, "Working directory: /tmp/sofa/run/qc-workspace-r1 (read-only)")
	assert.Contains(t, prompt, "Artifacts root: .sofa/artifacts (read-only)")
	assert.Contains(t, prompt, "sofa_qc_submit_verdict")

	assert.NotContains(t, prompt, "/workspace")
	assert.NotContains(t, prompt, "/.sofa/rw/artifacts")
	assert.NotContains(t, prompt, "/.sofa/artifacts")
	assert.NotContains(t, prompt, "(mounted read-only)")
}

func TestBuildWorkRuntimeContractPromptEscalationNamesSortedAndDeduped(t *testing.T) {
	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		TerminateTool:  "sofa_complete_work",
		Fallbacks: []workerspec.FallbackConfig{
			{Name: "zeta", On: []string{"agent_escalated"}, Target: "worker.zeta"},
			{Name: "alpha", On: []string{"agent_escalated"}, Target: "worker.alpha"},
			{Name: "alpha", On: []string{"agent_escalated"}, Target: "worker.alpha2"},
			{Name: "skipped", On: []string{"qc_exhausted"}, Target: "worker.skip"},
			{Name: "  ", On: []string{"agent_escalated"}, Target: "worker.blank"},
		},
	})

	assert.Contains(t, prompt, "Escalation fallbacks: `alpha`, `zeta`.")
	assert.NotContains(t, prompt, "`skipped`")
	assert.Less(t,
		strings.Index(prompt, "`alpha`"),
		strings.Index(prompt, "`zeta`"),
		"escalation fallbacks must be sorted by name",
	)
	// The duplicated alpha name must appear exactly once.
	assert.Equal(t, 1, strings.Count(prompt, "`alpha`"))
}

func TestComposeWorkSystemPromptOrdering(t *testing.T) {
	userPrompt := "USER DOMAIN PROMPT"
	diary := "RECOVERY DIARY CONTEXT"
	contract := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		TerminateTool:  "sofa_complete_work",
	})

	composed := composeWorkSystemPrompt(userPrompt, diary, contract)
	assert.True(t, strings.HasPrefix(composed, userPrompt), "user prompt must lead")
	assert.Less(t, strings.Index(composed, userPrompt), strings.Index(composed, diary))
	assert.Less(t, strings.Index(composed, diary), strings.Index(composed, contract),
		"recovery diary must precede the host runtime contract")

	noDiary := composeWorkSystemPrompt(userPrompt, "", contract)
	assert.True(t, strings.HasPrefix(noDiary, userPrompt))
	assert.Less(t, strings.Index(noDiary, userPrompt), strings.Index(noDiary, contract))
	assert.NotContains(t, noDiary, "\n\n\n", "blank diary must not leave an empty section")
}

// TestMergeImportArtifactsStagedEmptyNameFallsBackToRelPath locks the FR-008
// staging fallback: a staged ImportRequest without a Name still advertises the
// import, keyed by its RelPath, and such an entry is rendered by the Work
// contract instead of being dropped.
func TestMergeImportArtifactsStagedEmptyNameFallsBackToRelPath(t *testing.T) {
	merged := mergeImportArtifacts(nil, []artifact.ImportRequest{
		{Name: "", RelPath: "staged/only"},
		{Name: "   ", RelPath: "staged/blank-name"},
		{Name: "", RelPath: ""},
	})

	require.Len(t, merged, 2, "requests with neither Name nor RelPath must be skipped")

	for _, key := range []string{"staged/only", "staged/blank-name"} {
		imported, ok := merged[key]
		require.Truef(t, ok, "staged import with blank Name must fall back to RelPath %q", key)
		assert.Equal(t, key, imported.Name)
		assert.Equal(t, key, imported.Path)
	}

	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		Imports:        merged,
		TerminateTool:  "sofa_complete_work",
	})
	assert.Contains(t, prompt, "- staged/only: /.sofa/ro/imports/staged/only")
	assert.Contains(t, prompt, "- staged/blank-name: /.sofa/ro/imports/staged/blank-name")
}

// goldenWithBackticks expands the "'" stand-in into a backtick so the golden
// prompt fixtures stay readable inside Go raw string literals. The fixtures must
// not contain a literal apostrophe.
func goldenWithBackticks(raw string) string {
	return strings.ReplaceAll(raw, "'", "`")
}

func TestBuildWorkRuntimeContractPromptNilContainerNestingByteIdentical(t *testing.T) {
	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		WritablePaths:  []string{"internal/**"},
		Artifacts: map[string]workerspec.Artifact{
			"summary": {Name: "summary", Type: "file", Path: "summary.md", Required: true, NonEmpty: true},
		},
		Imports: map[string]workerspec.ImportArtifact{
			"spec_bundle": {Name: "spec_bundle", Desc: "Spec bundle", Path: "bundle"},
		},
		TerminateTool: "sofa_complete_work",
		Fallbacks: []workerspec.FallbackConfig{
			{Name: "replan", On: []string{"agent_escalated"}, Target: "worker.plan"},
		},
	})

	want := goldenWithBackticks(`## Runtime & Protocol Constraints

### Working directory and Git ownership
- Working directory: /workspace
- NEVER run git add, git commit, git push, git checkout, git reset, or git clean. The sofa host manages Git checkpoints, branch creation, and pushes automatically; only write ordinary files and let the host capture them.

### Write boundaries
- Allowed writable paths (workspace-relative globs; modify nothing else):
  - 'internal/**'
- You MUST NOT touch '.git/' or '.sofa/' control files even when they appear to match an allowed glob.

### Imported artifacts (read-only)
- spec_bundle: /.sofa/ro/imports/bundle — Spec bundle

### Declared output artifacts
- summary (file, required=true, non_empty=true): /.sofa/rw/artifacts/summary.md

### Protocol tools
- At key milestones call 'sofa_checkpoint' with a structured progress diary ('completed', 'next_steps').
- Once all work and declared artifacts are written and self-verified, you MUST call 'sofa_complete_work' to end the turn. Never stop with plain text only.
- Call 'sofa_request_decision' only when blocked on requirement ambiguity or human sign-off.
- When blocked on scope, 'sofa_request_decision' may include 'requested_writable_paths' (workspace-relative paths) to ask the operator for temporary write access; you cannot grant paths yourself.
- Escalation fallbacks: 'replan'. Call 'sofa_escalate' with the chosen fallback name when the task exceeds your scope.`)

	require.Equal(t, want, prompt)
}

func TestBuildQCSystemPromptNilContainerNestingByteIdentical(t *testing.T) {
	prompt := buildQCSystemPrompt(qcRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		Artifacts: map[string]workerspec.Artifact{
			"summary": {Name: "summary", Type: "file", Path: "summary.md", Required: true, NonEmpty: true},
		},
	})

	want := goldenWithBackticks(`Perform an independent, read-only quality control audit of /workspace and /.sofa/rw/artifacts against all declared criteria.

## Read-Only Audit Environment

- Working directory: /workspace (mounted read-only)
- Artifacts root: /.sofa/rw/artifacts (read-only)
- QC repros directory: /.sofa/rw/qc-repros (writable for QC, read-only for the Worker; also exposed as 'SOFA_QC_REPROS_DIR')
- Do not modify any workspace or artifact file and never run Git write commands. Use 'git status' and 'git diff' to inspect the delivered changes.
- Whenever you write and run a temporary failing test or repro script to verify a blocker, save that minimal runnable repro file under '/.sofa/rw/qc-repros' (for example '/.sofa/rw/qc-repros/r<round>_<code>_test.go', at most 32 KiB) and pass its relative filename in 'repro_file' when calling 'sofa_qc_open_issues' or 'sofa_qc_update_issue_hint'. Keep '/workspace' untouched.

### Worker writable_paths scope
- The Worker 'writable_paths' is unrestricted ('**' or unset): the Worker may create or modify any ordinary workspace file, but never '.git/' or '.sofa/' control files.

### Artifacts under review
- summary (file, required=true, non_empty=true): /.sofa/rw/artifacts/summary.md

### QC protocol tools
- Record every problem you find with 'sofa_qc_open_issues'. Every 'blocker' issue REQUIRES a concrete 'realistic_trigger', a non-empty 'repro_snippet' (minimal repro code/input, or a 1-line factual evidence string for non-code blockers; at most 800 bytes and 15 lines), and an actionable 'repair_hint' (at most 1000 bytes) that MUST state (a) the verifiable closure condition (what behavior or invariant closes the issue), (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block specifying concrete regression test case(s) (exact setup, input, boundary/interaction condition, and expected assertion) that the Worker MUST add to lock in the fix and prevent follow-up regressions; 'nit'/'suggestion' issues do not require them.
- In Round 2+, when a 'blocker' remains open, call 'sofa_qc_update_issue_hint' to update its 'repair_hint' with the exact per-issue residual gap and any needed 'Regression test:' case(s) the Worker must close next round (it is rendered per-issue into the next Work prompt).
- Re-check repaired problems with 'sofa_qc_resolve_issues'.
- You MUST call 'sofa_qc_submit_verdict' to end the round: 'pass' requires zero open 'blocker' issues ('nit'/'suggestion' issues may remain open); 'revise' requires at least one open 'blocker' issue with a concrete 'realistic_trigger'.`)

	require.Equal(t, want, prompt)
}

func TestBuildWorkRuntimeContractPromptContainerNestingPodman(t *testing.T) {
	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		WritablePaths:  []string{"internal/**"},
		TerminateTool:  "sofa_complete_work",
		ContainerNesting: &sandboxspec.ContainerNestingSpec{
			Runtime:        "podman",
			Image:          sandboxspec.DefaultNestedPodmanImage,
			Privileged:     true,
			StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
		},
	})

	layout := newPromptPathLayout("podman", "/workspace")
	assert.Contains(t, prompt, "### Nested Container Engine (container_nesting)")
	assert.Contains(t, prompt, "`CONTAINER_HOST=unix:///.sofa/engine/engine.sock`")
	assert.Contains(t, prompt, "`DOCKER_HOST=unix:///.sofa/engine/engine.sock`")
	assert.Contains(t, prompt, "`podman` and `docker` CLIs are usable")
	assert.Contains(t, prompt, "`"+layout.workingDir+"` and `/tmp` are shared with the nested engine")
	assert.Contains(t, prompt, "`127.0.0.1:<port>`")
	assert.Contains(t, prompt, "do NOT start a long-running background engine daemon yourself")

	// The nested-engine contract belongs to the Work runtime section and must be
	// emitted before the protocol tool contract.
	assert.Less(t,
		strings.Index(prompt, "### Nested Container Engine (container_nesting)"),
		strings.Index(prompt, "### Protocol tools"))
}

func TestBuildWorkRuntimeContractPromptContainerNestingDocker(t *testing.T) {
	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "docker",
		WorkingDir:     "/workspace",
		TerminateTool:  "sofa_complete_work",
		ContainerNesting: &sandboxspec.ContainerNestingSpec{
			Runtime:        "docker",
			Image:          sandboxspec.DefaultNestedDockerImage,
			Privileged:     true,
			StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
		},
	})

	assert.Contains(t, prompt, "### Nested Container Engine (container_nesting)")
	assert.Contains(t, prompt, "`DOCKER_HOST=unix:///.sofa/engine/engine.sock` is pre-set; the `docker` CLI is usable")
	assert.NotContains(t, prompt, "CONTAINER_HOST")
	assert.Contains(t, prompt, "`127.0.0.1:<port>`")
	assert.Contains(t, prompt, "do NOT start a long-running background engine daemon yourself")
}

func TestBuildQCRuntimeContractPromptContainerNestingPodman(t *testing.T) {
	prompt := buildQCSystemPrompt(qcRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		ContainerNesting: &sandboxspec.ContainerNestingSpec{
			Runtime:        "podman",
			Image:          sandboxspec.DefaultNestedPodmanImage,
			Privileged:     true,
			StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
		},
	})

	layout := newPromptPathLayout("podman", "/workspace")
	assert.Contains(t, prompt, "## Read-Only Audit Environment")
	assert.Contains(t, prompt, "### Nested Container Engine (container_nesting)")
	assert.Contains(t, prompt, "`CONTAINER_HOST=unix:///.sofa/engine/engine.sock`")
	assert.Contains(t, prompt, "`DOCKER_HOST=unix:///.sofa/engine/engine.sock`")
	assert.Contains(t, prompt, "`"+layout.workingDir+"` and `/tmp` are shared with the nested engine")
	assert.Contains(t, prompt, "`127.0.0.1:<port>`")
	assert.Contains(t, prompt, "do NOT start a long-running background engine daemon yourself")

	assert.Less(t,
		strings.Index(prompt, "## Read-Only Audit Environment"),
		strings.Index(prompt, "### Nested Container Engine (container_nesting)"))
	assert.Less(t,
		strings.Index(prompt, "### Nested Container Engine (container_nesting)"),
		strings.Index(prompt, "### QC protocol tools"))
}

func TestBuildQCRuntimeContractPromptContainerNestingDocker(t *testing.T) {
	prompt := buildQCSystemPrompt(qcRuntimeContractInput{
		SandboxRuntime: "docker",
		WorkingDir:     "/workspace",
		ContainerNesting: &sandboxspec.ContainerNestingSpec{
			Runtime:        "docker",
			Image:          sandboxspec.DefaultNestedDockerImage,
			Privileged:     true,
			StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
		},
	})

	assert.Contains(t, prompt, "### Nested Container Engine (container_nesting)")
	assert.Contains(t, prompt, "`DOCKER_HOST=unix:///.sofa/engine/engine.sock` is pre-set; the `docker` CLI is usable")
	assert.NotContains(t, prompt, "CONTAINER_HOST")
	assert.Contains(t, prompt, "`127.0.0.1:<port>`")
}

func TestBuildWorkRuntimeContractPromptContainerNestingHostLayoutKeepsHostPaths(t *testing.T) {
	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
		SandboxRuntime: "host",
		WorkingDir:     "/home/runner/work/sofa",
		TerminateTool:  "sofa_complete_work",
		ContainerNesting: &sandboxspec.ContainerNestingSpec{
			Runtime:        "podman",
			Image:          sandboxspec.DefaultNestedPodmanImage,
			StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
		},
	})

	layout := newPromptPathLayout("host", "/home/runner/work/sofa")
	assert.Contains(t, prompt, "`"+layout.workingDir+"` and `/tmp` are shared with the nested engine")
}

// Issue #28: a mixed decision card answers a top-level option and structured questions at once. The
// board-decision prompt section must render the top-level answer text too instead of dropping it
// whenever `selected_option` is present.
func TestFormatBoardDecisionContextKeepsTopLevelAnswerTextAndDigest(t *testing.T) {
	entries := []session.ConversationEntry{
		{
			ID:             "conv-4#int=decision:card-mixed",
			TimelineSeq:    4,
			Kind:           session.ConversationKindDecisionResponse,
			Question:       "Two decisions are needed before the migration can continue.",
			SelectedOption: "proceed",
			Text:           "ship it after the migration window; storage: s3; guards: csp, ticket",
		},
		{
			ID:          "conv-5#int=decision:card-legacy",
			TimelineSeq: 5,
			Kind:        session.ConversationKindDecisionResponse,
			Question:    "REST or gRPC?",
			Text:        "REST",
		},
		{
			ID:             "conv-6#int=decision:card-dup",
			TimelineSeq:    6,
			Kind:           session.ConversationKindDecisionResponse,
			Question:       "Ship it?",
			SelectedOption: "approve",
			Text:           "approve",
		},
	}

	got := formatBoardDecisionContext(entries)
	require.NotEmpty(t, got)
	assert.Contains(t, got,
		`human decision on "Two decisions are needed before the migration can continue.": proceed — ship it after the migration window; storage: s3; guards: csp, ticket`)
	assert.Contains(t, got, `human decision on "REST or gRPC?": REST`)
	assert.Contains(t, got, `human decision on "Ship it?": approve`)
	assert.NotContains(t, got, "approve — approve", "an equal option and text must never repeat")
}

func TestBuildWorkRuntimeContractPromptContainerNestingIsolatedKernel(t *testing.T) {
	for _, runtimeName := range []string{"katacontainer"} {
		t.Run(runtimeName, func(t *testing.T) {
			prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
				SandboxRuntime: runtimeName,
				WorkingDir:     "/workspace",
				WritablePaths:  []string{"internal/**"},
				TerminateTool:  "sofa_complete_work",
				ContainerNesting: &sandboxspec.ContainerNestingSpec{
					Runtime:        "docker",
					Image:          sandboxspec.DefaultNestedIsolatedDockerImg,
					StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
				},
			})

			layout := newPromptPathLayout(runtimeName, "/workspace")
			assert.Contains(t, prompt, "### Nested Container Engine (container_nesting)")
			assert.Contains(t, prompt, "hardware/kernel-isolated sidecar")
			assert.Contains(t, prompt, "`DOCKER_TLS_VERIFY=1`")
			assert.Contains(t, prompt, "`DOCKER_CERT_PATH=/.sofa/ro/engine-tls`")
			assert.Contains(t, prompt, "`SOFA_NESTING_HOST`")
			assert.Contains(t, prompt, "`TESTCONTAINERS_HOST_OVERRIDE`")
			assert.Contains(t, prompt, "`"+layout.workingDir+"` and `/tmp` are shared with the nested engine")
			assert.NotContains(t, prompt, "unix:///.sofa/engine/engine.sock")
			assert.NotContains(t, prompt, "CONTAINER_HOST")

			assert.Less(t,
				strings.Index(prompt, "### Nested Container Engine (container_nesting)"),
				strings.Index(prompt, "### Protocol tools"))
		})
	}
}

func TestBuildQCRuntimeContractPromptContainerNestingIsolatedKernel(t *testing.T) {
	for _, runtimeName := range []string{"katacontainer"} {
		t.Run(runtimeName, func(t *testing.T) {
			prompt := buildQCSystemPrompt(qcRuntimeContractInput{
				SandboxRuntime: runtimeName,
				WorkingDir:     "/workspace",
				ContainerNesting: &sandboxspec.ContainerNestingSpec{
					Runtime:        "docker",
					Image:          sandboxspec.DefaultNestedIsolatedDockerImg,
					StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
				},
			})

			layout := newPromptPathLayout(runtimeName, "/workspace")
			assert.Contains(t, prompt, "## Read-Only Audit Environment")
			assert.Contains(t, prompt, "### Nested Container Engine (container_nesting)")
			assert.Contains(t, prompt, "hardware/kernel-isolated sidecar")
			assert.Contains(t, prompt, "`DOCKER_TLS_VERIFY=1`")
			assert.Contains(t, prompt, "`DOCKER_CERT_PATH=/.sofa/ro/engine-tls`")
			assert.Contains(t, prompt, "`SOFA_NESTING_HOST`")
			assert.Contains(t, prompt, "`TESTCONTAINERS_HOST_OVERRIDE`")
			assert.Contains(t, prompt, "`"+layout.workingDir+"` and `/tmp` are shared with the nested engine")
			assert.NotContains(t, prompt, "unix:///.sofa/engine/engine.sock")
			assert.NotContains(t, prompt, "CONTAINER_HOST")

			assert.Less(t,
				strings.Index(prompt, "### Nested Container Engine (container_nesting)"),
				strings.Index(prompt, "### QC protocol tools"))
		})
	}
}

func TestBuildQCPromptAuditDisciplineByRound(t *testing.T) {
	t.Parallel()
	criteria := map[string]string{
		"correctness": "Code compiles and passes unit tests.",
	}

	t.Run("round 1 uses exhaustive single-pass audit directive", func(t *testing.T) {
		for _, round := range []int{0, 1} {
			prompt := buildQCPrompt(nil, "", round, criteria, nil)
			assert.Contains(t, prompt, "Round 1 Audit Discipline (Exhaustive Single-Pass Scan):")
			assert.Contains(t, prompt, "exhaustive single-pass audit")
			assert.Contains(t, prompt, "never stop scanning early")
			assert.NotContains(t, prompt, "Round 2+ Audit Discipline (Convergence & Regression Verification):")
			assert.NotContains(t, prompt, "Do NOT open new blockers on untouched code")
		}
	})

	t.Run("round 2+ uses convergence and regression verification directive", func(t *testing.T) {
		for _, round := range []int{2, 3, 5} {
			prompt := buildQCPrompt(nil, "", round, criteria, nil)
			assert.Contains(t, prompt, "Round 2+ Audit Discipline (Convergence & Regression Verification):")
			assert.Contains(t, prompt, "convergence & regression verification round")
			assert.Contains(t, prompt, "verifying whether previously opened blockers are fixed")
			assert.Contains(t, prompt, "genuine regressions")
			assert.Contains(t, prompt, "Do NOT open new blockers on untouched code")
			assert.Contains(t, prompt, "security vulnerability, data corruption/loss, panic/crash, or deadlock/fencing bypass")
			assert.Contains(t, prompt, "`nit`/`suggestion`")
			assert.NotContains(t, prompt, "Round 1 Audit Discipline (Exhaustive Single-Pass Scan):")
			assert.NotContains(t, prompt, "never stop scanning early")
		}
	})
}

func TestQCAndWorkerReworkPromptsRequireRegressionTests(t *testing.T) {
	t.Parallel()

	qcPrompt := buildQCSystemPrompt(qcRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
	})
	assert.Contains(t, qcPrompt, "Regression test:")
	assert.Contains(t, qcPrompt, "exact setup, input, boundary/interaction condition, and expected assertion")
	assert.Contains(t, qcPrompt, "lock in the fix and prevent follow-up regressions")

	ledger, err := session.NewQCLedger(map[string]string{
		"correctness": "Code compiles and passes unit tests.",
	})
	require.NoError(t, err)
	ledger.SetCurrentRound(1)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "correctness",
		Code:             "FILTER_REGRESSION",
		Message:          "Filter broke SAME_AS recanonicalization",
		RealisticTrigger: "Caller filters records with SAME_AS aliases.",
		ReproSnippet:     "filter(sameAsRecords)",
		RepairHint:       "Preserve canonical IDs during filtering. Regression test: pass two SAME_AS records through filter and assert both resolve to the same canonical ID.",
	}})
	require.NoError(t, err)

	reworkContract := criticalQCReworkContract(ledger, false)
	assert.Contains(t, reworkContract, "MUST also implement the concrete regression test case(s)")
	assert.Contains(t, reworkContract, "Regression test:")

	strippedContract := criticalQCReworkContract(ledger, true)
	assert.NotContains(t, strippedContract, "repair_hint")

	revisePrompt := formatQCRevisePrompt(session.QCVerdict{
		Decision: "revise",
		Summary:  "Fix filter regression",
	}, ledger.OpenBlockerIssuesSnapshot())
	assert.Contains(t, revisePrompt, "Regression tests: for every blocker you fix, you MUST also implement the concrete regression test case(s)")

	round2QCPrompt := buildQCPrompt(nil, "", 2, ledger.Criteria(), ledger)
	assert.Contains(t, round2QCPrompt, "Regression test:")
}

func TestHostPromptsUseLayoutRoots(t *testing.T) {
	t.Parallel()

	frozen := buildQCSystemPrompt(qcRuntimeContractInput{
		SandboxRuntime: HostSandboxRuntime,
		WorkingDir:     "/tmp/host-workspace",
		QCReprosDir:    "/tmp/host-repros",
		Frozen:         true,
	})
	assert.Contains(t, frozen, "ONLY run the locked /tmp/host-repros/* repros")
	assert.NotContains(t, frozen, "/.sofa/rw/qc-repros")

	container := buildQCSystemPrompt(qcRuntimeContractInput{
		SandboxRuntime: "podman",
		WorkingDir:     "/workspace",
		Frozen:         true,
	})
	assert.Contains(t, container, frozenQCAuditSystemPrompt)

	rework := formatArtifactIssuesPromptWithRoot(nil, ".sofa/artifacts")
	assert.Contains(t, rework, "under .sofa/artifacts")
	assert.NotContains(t, rework, "/.sofa/rw/artifacts")
}

func testContainerPromptLayout() promptPathLayout {
	return newPromptPathLayout("podman", "/workspace")
}

func TestIssue167_WorkPromptDocumentsWritablePathsPrefill(t *testing.T) {
	t.Parallel()
	prompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{WritablePaths: []string{"src/**"}})
	_, protocol, found := strings.Cut(prompt, "### Protocol tools")
	require.True(t, found)
	assert.Contains(t, protocol, "`"+session.ToolSofaRequestDecision+"`")
	assert.Contains(t, protocol, "`requested_writable_paths`")
	assert.Contains(t, protocol, "workspace-relative")
}
