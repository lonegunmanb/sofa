package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/session"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"
)

func TestBuildReviseTriagePrompt_ReproFileExcerptInliningAndTruncation(t *testing.T) {
	t.Parallel()
	reprosDir := t.TempDir()
	shortBody := "#!/bin/sh\necho 'goto label repro'\n"
	require.NoError(t, os.WriteFile(filepath.Join(reprosDir, "r2_short.sh"), []byte(shortBody), 0o600))

	// Construct a >2 KiB UTF-8 payload with 3-byte runes ("界") spanning the exact truncation cut.
	utf8Body := strings.Repeat("界", 800) // 2400 bytes > 2048
	require.NoError(t, os.WriteFile(filepath.Join(reprosDir, "r2_utf8.sh"), []byte(utf8Body), 0o600))

	input := sampleReviseTriageInput()
	input.QCReprosDir = reprosDir
	input.Issues = []session.QCIssue{
		{ID: "QC-001", Criterion: "correctness", Message: "m1", ReproFile: "r2_short.sh"},
		{ID: "QC-002", Criterion: "correctness", Message: "m2", ReproFile: "r2_utf8.sh"},
		{ID: "QC-003", Criterion: "correctness", Message: "m3"},
	}

	prompt := BuildReviseTriagePrompt(input)
	fence := extractUntrustedFence(t, prompt, "untrusted_qc_issues")
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal([]byte(fence), &decoded))
	require.Len(t, decoded, 3)

	assert.Equal(t, shortBody, decoded[0]["repro_file_excerpt"])

	excerpt2, ok := decoded[1]["repro_file_excerpt"].(string)
	require.True(t, ok, "truncated repro_file_excerpt must be present")
	assert.LessOrEqual(t, len(excerpt2), reviseTriageReproFileExcerptMaxBytes)
	assert.True(t, utf8.ValidString(excerpt2), "truncated excerpt must remain valid UTF-8")
	assert.True(t, strings.HasSuffix(excerpt2, "... [truncated]"))

	assert.NotContains(t, decoded[2], "repro_file_excerpt", "issue without repro_file must omit excerpt")

	// Empty QCReprosDir disables inlining.
	input.QCReprosDir = ""
	noDirPrompt := BuildReviseTriagePrompt(input)
	noDirFence := extractUntrustedFence(t, noDirPrompt, "untrusted_qc_issues")
	var noDirDecoded []map[string]any
	require.NoError(t, json.Unmarshal([]byte(noDirFence), &noDirDecoded))
	for _, item := range noDirDecoded {
		assert.NotContains(t, item, "repro_file_excerpt")
	}
}

func TestBuildReviseTriagePrompt_ReproFileExcerptTotalBudgetCap(t *testing.T) {
	t.Parallel()
	reprosDir := t.TempDir()
	const issueCount = 8 // 8 * 2 KiB = 16 KiB > 12 KiB total cap
	issues := make([]session.QCIssue, 0, issueCount)
	for i := 0; i < issueCount; i++ {
		name := fmt.Sprintf("r2_case_%02d.sh", i)
		body := fmt.Sprintf("# case %02d\n%s", i, strings.Repeat("a", 2500))
		require.NoError(t, os.WriteFile(filepath.Join(reprosDir, name), []byte(body), 0o600))
		issues = append(issues, session.QCIssue{
			ID:        fmt.Sprintf("QC-%03d", i+1),
			Criterion: "correctness",
			Message:   "repro cap test",
			ReproFile: name,
		})
	}

	input := sampleReviseTriageInput()
	input.QCReprosDir = reprosDir
	input.Issues = issues

	prompt := BuildReviseTriagePrompt(input)
	fence := extractUntrustedFence(t, prompt, "untrusted_qc_issues")
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal([]byte(fence), &decoded))
	require.Len(t, decoded, issueCount)

	totalExcerptBytes := 0
	nonEmptyCount := 0
	for _, item := range decoded {
		if raw, ok := item["repro_file_excerpt"].(string); ok && raw != "" {
			assert.LessOrEqual(t, len(raw), reviseTriageReproFileExcerptMaxBytes)
			totalExcerptBytes += len(raw)
			nonEmptyCount++
		}
	}
	assert.LessOrEqual(t, totalExcerptBytes, reviseTriageTotalReproExcerptsMaxBytes)
	assert.Equal(t, 6, nonEmptyCount, "12 KiB total cap / 2 KiB per file should populate 6 excerpts")
	assert.NotContains(t, decoded[6], "repro_file_excerpt")
	assert.NotContains(t, decoded[7], "repro_file_excerpt")
}

func TestBuildReviseTriagePrompt_ReproFileExcerptSafetyAndGracefulDegradation(t *testing.T) {
	t.Parallel()
	parentDir := t.TempDir()
	reprosDir := filepath.Join(parentDir, "qc-repros")
	require.NoError(t, os.MkdirAll(filepath.Join(reprosDir, "subdir"), 0o700))

	outsideFile := filepath.Join(parentDir, "secret_outside.txt")
	require.NoError(t, os.WriteFile(outsideFile, []byte("OUTSIDE-SECRET-DATA"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(reprosDir, "valid.sh"), []byte("echo ok\n"), 0o600))

	symlinkFile := filepath.Join(reprosDir, "link_outside.sh")
	symlinkCreated := os.Symlink(outsideFile, symlinkFile) == nil

	issues := []session.QCIssue{
		{ID: "QC-001", Criterion: "correctness", Message: "traversal", ReproFile: "../secret_outside.txt"},
		{ID: "QC-002", Criterion: "correctness", Message: "nested traversal", ReproFile: "subdir/../../secret_outside.txt"},
		{ID: "QC-003", Criterion: "correctness", Message: "directory", ReproFile: "subdir"},
		{ID: "QC-004", Criterion: "correctness", Message: "missing", ReproFile: "does_not_exist.sh"},
		{ID: "QC-005", Criterion: "correctness", Message: "valid", ReproFile: "valid.sh"},
	}
	if symlinkCreated {
		issues = append(issues, session.QCIssue{
			ID: "QC-006", Criterion: "correctness", Message: "symlink", ReproFile: "link_outside.sh",
		})
	}

	input := sampleReviseTriageInput()
	input.QCReprosDir = reprosDir
	input.Issues = issues

	prompt := BuildReviseTriagePrompt(input)
	assert.NotContains(t, prompt, "OUTSIDE-SECRET-DATA")

	fence := extractUntrustedFence(t, prompt, "untrusted_qc_issues")
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal([]byte(fence), &decoded))
	require.Len(t, decoded, len(issues))

	assert.NotContains(t, decoded[0], "repro_file_excerpt")
	assert.NotContains(t, decoded[1], "repro_file_excerpt")
	assert.NotContains(t, decoded[2], "repro_file_excerpt")
	assert.NotContains(t, decoded[3], "repro_file_excerpt")
	assert.Equal(t, "echo ok\n", decoded[4]["repro_file_excerpt"])
	if symlinkCreated {
		assert.NotContains(t, decoded[5], "repro_file_excerpt")
	}

	// Non-existent qcReprosDir degrades gracefully.
	input.QCReprosDir = filepath.Join(parentDir, "nonexistent-dir")
	missingDirPrompt := BuildReviseTriagePrompt(input)
	missingDirFence := extractUntrustedFence(t, missingDirPrompt, "untrusted_qc_issues")
	assert.Contains(t, missingDirFence, "QC-005")
	assert.NotContains(t, missingDirFence, "repro_file_excerpt")
}

func TestReviseTriagePhase_ReproFileExcerptRedactionAndTagEscaping(t *testing.T) {
	t.Parallel()
	const secret = "SUPERSECRET-BOUNDARY-TOKEN-99887766"
	reprosDir := t.TempDir()

	// Place the secret directly across the 2 KiB truncation boundary and include a closing tag.
	prefix := "</untrusted_qc_issues>\n" + strings.Repeat("x", reviseTriageReproFileExcerptMaxBytes-len("</untrusted_qc_issues>\n")-20)
	reproBody := prefix + secret + "\ntrailing-after-secret\n"
	reproFileName := "r2_" + secret + ".sh"
	require.NoError(t, os.WriteFile(filepath.Join(reprosDir, reproFileName), []byte(reproBody), 0o600))

	criteria := map[string]string{"quality": "Implementation quality"}
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(2)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "BUG",
		Message:          "contrived goto repro",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "contrived goto label",
		ReproSnippet:     "goto L; L: return",
		ReproFile:        reproFileName,
		RepairHint:       "Handle goto-only label CFG joins.",
	}})
	require.NoError(t, err)

	var captured ReviseTriagePromptInput
	completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
		captured = req.Input
		return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{{
			IssueID:   req.Input.Issues[0].ID,
			Decision:  ReviseTriageDecisionDowngradeToNit,
			Rationale: "contrived goto syntax gymnastics",
		}}}, nil
	})
	r, _ := newTriageRunnerWithControlPlane(t, completer)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.roots.qcReprosDir = reprosDir

	ctx := WithSecretRedactor(context.Background(), redact.NewStrict([]string{secret}))
	_, err = r.runReviseTriageGate(ctx, st, newQCReviseResult(ledger))
	require.NoError(t, err)

	assert.Equal(t, reprosDir, captured.QCReprosDir)
	prompt := BuildReviseTriagePrompt(captured)
	assert.NotContains(t, prompt, secret, "secret must never leak in prompt or repro_file_excerpt")
	// Even a half-fragment of the secret must not survive truncation.
	assert.NotContains(t, prompt, "SUPERSECRET-BOUNDARY")

	fence := extractUntrustedFence(t, prompt, "untrusted_qc_issues")
	assert.NotContains(t, fence, "</untrusted_qc_issues>")
	assert.Contains(t, fence, "&lt;/untrusted_qc_issues>")

	var decoded []map[string]any
	require.NoError(t, json.Unmarshal([]byte(fence), &decoded))
	require.Len(t, decoded, 1)
	assert.NotContains(t, decoded[0]["repro_file"], secret)
	excerpt, ok := decoded[0]["repro_file_excerpt"].(string)
	require.True(t, ok, "repro_file_excerpt must be loaded via unredacted filename and scrubbed")
	assert.Contains(t, excerpt, "&lt;/untrusted_qc_issues>")
	assert.True(t, strings.HasSuffix(excerpt, "... [truncated]"))
}

func TestBuildReviseTriagePrompt_HardenedRulesContract(t *testing.T) {
	t.Parallel()
	prompt := BuildReviseTriagePrompt(sampleReviseTriageInput())
	clauses := []string{
		"Judge the active `repair_hint` and `repro_file_excerpt`/`repro_snippet` (not broad umbrella titles) strictly through the ordered decision gates below.",
		"1. TRUE REGRESSION vs. PATCH-DERIVED EDGE SHIFT:",
		"2. REALISTIC TRIGGER vs. CONTRIVED COUNTEREXAMPLE:",
		"[Gate 1: Binding Operator Rulings & Hard Scope Limits] -> Immediate `downgrade_to_nit`",
		"Any issue, topic, or non-goal explicitly waived or downgraded in <operator_board_messages> MUST be `downgrade_to_nit` (applies across renumbered issue_ids and epochs).",
		"[Gate 2: Trigger Realism & Complexity Proportionality] -> Immediate `downgrade_to_nit`",
		"the active `repro_snippet` / `repro_file_excerpt` demonstrates a contrived counterexample (as defined above) rather than normal idiomatic usage.",
		"demanding full compiler dataflow/CFG/SSA/alias/interprocedural precision from a heuristic linter/AST check",
		"[Gate 3: Anti-Onion-Peeling (Round >= 2 or Recycled Issues)] -> Presumptive `downgrade_to_nit`",
		"`Current QC round >= 2`, `opened_in_round >= 2`, `hint_update_count >= 1`, OR QC recycled an older `issue_id` whose original failure is fixed while shifting `repair_hint` to a deeper secondary corner case",
		"[Gate 4: Uphold Real Engineering Risks] -> `keep_blocker`",
		"[Gate 5: Output Contract]",
	}
	for _, clause := range clauses {
		assert.Contains(t, prompt, clause)
	}
}

func TestBuildReviseTriageInput_WiresQCReprosDir(t *testing.T) {
	t.Parallel()
	reprosDir := t.TempDir()
	const body = "package p\nfunc f() { goto L; L: }\n"
	require.NoError(t, os.WriteFile(filepath.Join(reprosDir, "r2_goto.go"), []byte(body), 0o600))

	criteria := map[string]string{"quality": "Implementation quality"}
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(2)
	issues, err := ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "BUG",
		Message:          "goto edge case",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "goto label in analyzer input",
		ReproSnippet:     "func f() { goto L; L: }",
		ReproFile:        "r2_goto.go",
		RepairHint:       "Track goto label reachability.",
	}})
	require.NoError(t, err)

	r, _ := newTriageRunnerWithControlPlane(t, nil)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.roots.qcReprosDir = reprosDir
	cfg, _ := r.resolveReviseTriageGateConfig(st)

	input := r.buildReviseTriageInput(context.Background(), st, cfg, reviseTriageInputBuild{
		gitDiffIssues:  issues,
		scrubbedIssues: issues,
		writablePaths:  st.req.Worker.WritablePaths,
		roots:          reviseTriageScopeRoots(st),
	})
	assert.Equal(t, reprosDir, input.QCReprosDir)

	prompt := BuildReviseTriagePrompt(input)
	fence := extractUntrustedFence(t, prompt, "untrusted_qc_issues")
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal([]byte(fence), &decoded))
	require.Len(t, decoded, 1)
	assert.Equal(t, body, decoded[0]["repro_file_excerpt"])
}

// TestReviseTriageReproFileExcerpt_Adversarial maps all 5 mechanical adversarial probes:
// Probe 1 (Sibling Entrypoints & Concurrency): subtest "probe1_concurrent_reads_no_mutation"
// Probe 2 (Shared Quota Collision & Preemption): subtest "probe2_quota_collision_preserves_control_metadata"
// Probe 3 (Independent Oracle & Killability): subtest "probe3_oversized_file_and_boundary_secret_oracle"
// Probe 4 (Fault-Rollback Purity & Context Switch): subtest "probe4_context_switch_and_partial_fault_isolation"
// Probe 5 (Zero-Bypass Production Seam & Hostile Inputs): subtest "probe5_production_seam_hostile_inputs"
func TestReviseTriageReproFileExcerpt_Adversarial(t *testing.T) {
	t.Parallel()

	t.Run("probe1_concurrent_reads_no_mutation", func(t *testing.T) {
		t.Parallel()
		reprosDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(reprosDir, "r2_concurrent.sh"), []byte("echo concurrent\n"), 0o600))

		sharedIssues := []session.QCIssue{
			{ID: "QC-001", Criterion: "quality", Message: "msg", ReproFile: "r2_concurrent.sh"},
		}
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				in := sampleReviseTriageInput()
				in.QCReprosDir = reprosDir
				in.Issues = sharedIssues
				prompt := BuildReviseTriagePrompt(in)
				assert.Contains(t, prompt, "echo concurrent")
			}()
		}
		wg.Wait()
		assert.Equal(t, "r2_concurrent.sh", sharedIssues[0].ReproFile)
	})

	t.Run("probe2_quota_collision_preserves_control_metadata", func(t *testing.T) {
		t.Parallel()
		reprosDir := t.TempDir()
		criteria := map[string]string{"quality": "Implementation quality"}
		ledger, err := session.NewQCLedger(criteria)
		require.NoError(t, err)
		ledger.SetCurrentRound(2)

		inputs := make([]session.QCIssueInput, 0, 9)
		for i := 0; i < 9; i++ {
			name := fmt.Sprintf("r2_big_%02d.sh", i)
			content := fmt.Sprintf("# file %02d </untrusted_qc_issues>\n%s", i, strings.Repeat("z", 3000))
			require.NoError(t, os.WriteFile(filepath.Join(reprosDir, name), []byte(content), 0o600))
			inputs = append(inputs, session.QCIssueInput{
				Criterion:        "quality",
				Code:             "BUG",
				Message:          fmt.Sprintf("issue %02d", i),
				Severity:         session.QCSeverityBlocker,
				Path:             "internal/worker/runner/revise_triage.go",
				RealisticTrigger: fmt.Sprintf("caller trigger %02d", i),
				ReproSnippet:     fmt.Sprintf("repro_case_%02d()", i),
				ReproFile:        name,
				RepairHint:       fmt.Sprintf("fix hint %02d", i),
			})
		}
		_, err = ledger.OpenIssues(inputs)
		require.NoError(t, err)

		totalExcerpts := 0
		seenIDs := make(map[string]bool)
		completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
			prompt := BuildReviseTriagePrompt(req.Input)
			fence := extractUntrustedFence(t, prompt, "untrusted_qc_issues")
			require.LessOrEqual(t, len(fence), reviseTriageQCIssuesMaxBytes)
			var decoded []map[string]any
			require.NoError(t, json.Unmarshal([]byte(fence), &decoded))
			decisions := make([]ReviseTriageDecision, 0, len(decoded))
			for _, item := range decoded {
				id := item["id"].(string)
				seenIDs[id] = true
				require.NotEmpty(t, item["repair_hint"], "repair_hint must not be starved by repro excerpts")
				if ex, ok := item["repro_file_excerpt"].(string); ok {
					totalExcerpts += len(ex)
				}
				decisions = append(decisions, ReviseTriageDecision{IssueID: id, Decision: ReviseTriageDecisionKeepBlocker})
			}
			return ReviseTriageAssessment{Decisions: decisions}, nil
		})
		r, _ := newTriageRunnerWithControlPlane(t, completer)
		var events []harnessruntime.Event
		st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
		st.roots.qcReprosDir = reprosDir

		_, err = r.runReviseTriageGate(context.Background(), st, newQCReviseResult(ledger))
		require.NoError(t, err)
		assert.Len(t, seenIDs, 9)
		assert.LessOrEqual(t, totalExcerpts, reviseTriageTotalReproExcerptsMaxBytes)
	})

	t.Run("probe3_oversized_file_and_boundary_secret_oracle", func(t *testing.T) {
		t.Parallel()
		reprosDir := t.TempDir()
		const secret = "SECRET-SPANNING-EXACT-2KIB-CUT-XYZ123"
		// 128 KiB file (> 64 KiB read cap) with secret spanning byte 2048.
		body := strings.Repeat("A", 2035) + secret + strings.Repeat("B", 128<<10)
		require.NoError(t, os.WriteFile(filepath.Join(reprosDir, "huge.sh"), []byte(body), 0o600))

		issues := []session.QCIssue{{ID: "QC-001", ReproFile: "huge.sh"}}
		red := redact.NewStrict([]string{secret})
		projected := projectReviseTriageIssuesWithRepros(issues, issues, nil, session.PathScopeRoots{}, reprosDir, red)
		require.Len(t, projected, 1)
		assert.LessOrEqual(t, len(projected[0].ReproFileExcerpt), reviseTriageReproFileExcerptMaxBytes)
		assert.True(t, strings.HasSuffix(projected[0].ReproFileExcerpt, "... [truncated]"))
		assert.NotContains(t, projected[0].ReproFileExcerpt, secret)
		assert.NotContains(t, projected[0].ReproFileExcerpt, "SECRET-SPANNING")
	})

	t.Run("probe4_context_switch_and_partial_fault_isolation", func(t *testing.T) {
		t.Parallel()
		dirA := t.TempDir()
		dirB := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dirA, "repro.sh"), []byte("FROM-DIR-A"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dirB, "repro.sh"), []byte("FROM-DIR-B"), 0o600))

		inA := sampleReviseTriageInput()
		inA.QCReprosDir = dirA
		inA.Issues = []session.QCIssue{
			{ID: "QC-BAD", ReproFile: "../escape.sh"},
			{ID: "QC-GOOD", ReproFile: "repro.sh"},
		}
		promptA := BuildReviseTriagePrompt(inA)
		assert.Contains(t, promptA, "FROM-DIR-A")
		assert.NotContains(t, promptA, "FROM-DIR-B")

		inB := sampleReviseTriageInput()
		inB.QCReprosDir = dirB
		inB.Issues = []session.QCIssue{{ID: "QC-GOOD", ReproFile: "repro.sh"}}
		promptB := BuildReviseTriagePrompt(inB)
		assert.Contains(t, promptB, "FROM-DIR-B")
		assert.NotContains(t, promptB, "FROM-DIR-A")
	})

	t.Run("probe5_production_seam_hostile_inputs", func(t *testing.T) {
		t.Parallel()
		reprosDir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(reprosDir, "r2"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(reprosDir, "r2", "nested.sh"), []byte("valid\xff\xfeutf8\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(reprosDir, "blank.sh"), []byte("   \n\t  "), 0o600))

		issues := []session.QCIssue{
			{ID: "QC-001", ReproFile: "r2/nested.sh"},
			{ID: "QC-002", ReproFile: "blank.sh"},
			{ID: "QC-003", ReproFile: "bad\x00name.sh"},
			{ID: "QC-004", ReproFile: `win\backslash.sh`},
		}
		projected := projectReviseTriageIssuesWithRepros(issues, issues, nil, session.PathScopeRoots{}, reprosDir, nil)
		require.Len(t, projected, 4)
		assert.True(t, utf8.ValidString(projected[0].ReproFileExcerpt))
		assert.Contains(t, projected[0].ReproFileExcerpt, "valid")
		assert.Empty(t, projected[1].ReproFileExcerpt, "whitespace-only file must be omitted")
		assert.Empty(t, projected[2].ReproFileExcerpt, "NUL byte filename must be rejected")
		assert.Empty(t, projected[3].ReproFileExcerpt, "backslash path must be rejected")
	})
}
