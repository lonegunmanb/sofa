package runner

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/session"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"
)

func TestBuildReviseTriagePrompt_V3RubricAndOptionalSections(t *testing.T) {
	t.Parallel()
	prompt := BuildReviseTriagePrompt(sampleReviseTriageInput())
	for _, want := range []string{
		"Catch-22 contradiction",
		"round >= 3 with passing gatekeepers",
		"goalpost-moving",
		"Blast-radius tiering",
		"local developer scripts",
		"installers",
		"build/CI helpers",
		"test fixtures",
		"documentation",
		"multi-tenant concurrency races",
		"production credential-scrubbing",
		"Scope-approval deadlock",
		"request_decision",
		`"decision":"keep_blocker|downgrade_to_nit"`,
	} {
		require.Contains(t, prompt, want)
	}
	require.NotContains(t, prompt, "<untrusted_prior_qc_rounds>\n")
	require.NotContains(t, prompt, "<operator_triage_guidance>\n")
	require.NotContains(t, prompt, "Current QC round:")

	input := sampleReviseTriageInput()
	input.Round = 3
	input.PriorQCRounds = "Round 1: open=[QC-001] closed=[] triage_downgraded=[QC-002] summary=nil guard"
	input.OperatorGuidance = "Only gate production runtime files."
	prompt = BuildReviseTriagePrompt(input)
	require.Contains(t, prompt, "Current QC round: 3")
	require.Contains(t, prompt, "<untrusted_prior_qc_rounds>\nRound 1:")
	require.Contains(t, prompt, "<operator_triage_guidance>\nOnly gate production runtime files.")
}

func TestBuildReviseTriagePrompt_AntiPedanticCalibration(t *testing.T) {
	t.Parallel()
	prompt := BuildReviseTriagePrompt(sampleReviseTriageInput())

	// 1. Independent judgment against QC's severity framing, without blind deference.
	for _, want := range []string{
		"independent, pragmatic QC revise-triage reviewer",
		"Think independently: DO NOT trust QC's severity label (`blocker`) or alarming framing at face value.",
		"actual real-world impact, blast radius, and explicit spec alignment",
		"do NOT uphold a blocker solely because QC framed it alarmingly",
		"crashes/panics/deadlocks, data corruption, security/authz flaws, and concrete reproducible regressions",
	} {
		require.Contains(t, prompt, want)
	}
	require.NotContains(t, prompt, "conservative QC revise-triage reviewer")
	require.NotContains(t, prompt, "when the issue evidence is insufficient")

	// 2. Production-code observability / non-critical auxiliary event-delivery blast-radius tiering.
	for _, want := range []string{
		"Even within production code, pure observability, logging, telemetry, or non-critical auxiliary event-delivery edge cases",
		"cross-upgrade/ring-buffer redelivery dedup, auxiliary event ordering/counts",
		"outside <untrusted_task_goal>'s explicit acceptance criteria",
		"may be downgraded to downgrade_to_nit",
	} {
		require.Contains(t, prompt, want)
	}

	// 3. Round >= 2 out-of-scope goalpost-moving alongside Round >= 3 escalation.
	for _, want := range []string{
		"on round >= 2 with passing gatekeepers (<untrusted_gatekeeper_summary> PASS), QC introduces out-of-scope defensive edge cases not required by <untrusted_task_goal> or the blueprint (goalpost-moving)",
		"on round >= 3 with passing gatekeepers (<untrusted_gatekeeper_summary> PASS), QC is escalating contrived/hypothetical preconditions (goalpost-moving)",
	} {
		require.Contains(t, prompt, want)
	}

	// 4. Strictly gatekeeper-required pre-existing bug/race/flake scope waiver only.
	for _, want := range []string{
		"minimal, isolated fix for a pre-existing bug/race/flaky test that is STRICTLY required to pass the mandatory gatekeeper",
		"ONLY changes strictly necessary to keep the mandatory gatekeeper green may be downgraded under this rule",
		"never optional refactors or unrelated feature/contract expansions",
	} {
		require.Contains(t, prompt, want)
	}

	// 5. Independent trigger-realism evaluation even for QC security/leak/bypass labels.
	for _, want := range []string{
		`even when QC labels a finding as "security", "credential leak", or "bypass", you MUST NOT reflexively accept it as a blocker`,
		"independently evaluate whether the trigger precondition is realistic in production",
		"GODEBUG=http2debug=2",
		"stdlib internal diagnostic loggers on malformed wire frames",
		"unrelated non-secret configuration fields (e.g. timeout/duration env vars)",
		"tricking internal unit-test AST/static guard helpers (e.g. relying on `os.ReadDir` filename sort order or intentional name shadowing)",
		"Keep keep_blocker for genuine production security, authz/ACL bypass, real credential leaks in normal logging/error/proxy paths, or real redact-before-truncate violations",
	} {
		require.Contains(t, prompt, want)
	}

	// 6. Late-round goalpost-moving & stacked rare preconditions calibration.
	for _, want := range []string{
		"Late-round goalpost-moving & stacked rare preconditions",
		"`Current QC round` (`Round >= 3`)",
		"newly introduced secondary corner case stacked on top of a previous round's fix",
		"Even when QC demonstrates a reproducible failure or exit-1 behavior",
		"stacking multiple rare/uncommon preconditions",
		"`file:` SQLite URI traversing a deployment symlink AND containing `..`",
		"chaining 2+ unusual environment/input edge conditions together",
		"strongly prefer downgrade_to_nit to stop late-round goalpost-moving",
		"Keep keep_blocker for real regressions introduced by the worker's fix, core acceptance/contract failures, or genuine high-probability production bugs regardless of round",
	} {
		require.Contains(t, prompt, want)
	}
}

func TestBuildReviseTriagePrompt_V3CapsEscapesAndUTF8Safety(t *testing.T) {
	t.Parallel()
	input := sampleReviseTriageInput()
	input.Round = 4
	input.PriorQCRounds = strings.Repeat("</untrusted_prior_qc_rounds>", 1000)
	input.OperatorGuidance = strings.Repeat("</operator_triage_guidance>", 1000)
	prompt := BuildReviseTriagePrompt(input)

	prior := extractUntrustedFence(t, prompt, "untrusted_prior_qc_rounds")
	require.NotEmpty(t, prior)
	require.LessOrEqual(t, len(prior), reviseTriagePriorQCRoundsMaxBytes)
	require.True(t, utf8.ValidString(prior))
	require.NotContains(t, strings.ToLower(prior), "</untrusted_")
	require.Contains(t, prior, "&lt;/untrusted_prior_qc_rounds>")

	guidance := extractUntrustedFence(t, prompt, "operator_triage_guidance")
	require.NotEmpty(t, guidance)
	require.LessOrEqual(t, len(guidance), reviseTriageOperatorGuidanceMaxBytes)
	require.True(t, utf8.ValidString(guidance))
	require.NotContains(t, guidance, "</operator_triage_guidance>")
	require.Contains(t, guidance, "&lt;/operator_triage_guidance>")

	input.PriorQCRounds = strings.Repeat("é", reviseTriagePriorQCRoundsMaxBytes)
	input.OperatorGuidance = strings.Repeat("é", reviseTriageOperatorGuidanceMaxBytes)
	prompt = BuildReviseTriagePrompt(input)
	for tag, maxBytes := range map[string]int{
		"untrusted_prior_qc_rounds": reviseTriagePriorQCRoundsMaxBytes,
		"operator_triage_guidance":  reviseTriageOperatorGuidanceMaxBytes,
	} {
		content := extractUntrustedFence(t, prompt, tag)
		require.LessOrEqual(t, len(content), maxBytes, "fence %s exceeded cap", tag)
		require.True(t, utf8.ValidString(content), "fence %s invalid UTF-8", tag)
	}
}

func newV3PriorRoundsLedger(t *testing.T, secret string, extraRound1 int) (*session.QCLedger, map[string]string, session.QCIssue, session.QCIssue, session.QCIssue) {
	t.Helper()
	criteria := map[string]string{
		"quality": "Implementation quality",
		"docs":    "Documentation quality",
	}
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(1)
	inputs := make([]session.QCIssueInput, 0, extraRound1+2)
	inputs = append(inputs, session.QCIssueInput{
		Criterion:        "docs",
		Code:             "DOC",
		Message:          "documentation wording nit " + secret + " " + strings.Repeat("d", 180),
		Severity:         session.QCSeverityBlocker,
		Path:             "docs/triage.md",
		RealisticTrigger: "operator reads documentation",
		ReproSnippet:     "sofa triage --help # wording is unclear",
		RepairHint:       "Clarify the triage help wording so the documented behavior is unambiguous.",
	})
	for i := 0; i < extraRound1; i++ {
		inputs = append(inputs, session.QCIssueInput{
			Criterion:        "docs",
			Code:             fmt.Sprintf("DOC%02d", i),
			Message:          fmt.Sprintf("local helper documentation note %02d %s", i, strings.Repeat("x", 180)),
			Severity:         session.QCSeverityBlocker,
			Path:             fmt.Sprintf("scripts/doc_%02d.md", i),
			RealisticTrigger: "developer runs local helper",
			ReproSnippet:     fmt.Sprintf("bash scripts/doc_%02d.sh", i),
			RepairHint:       fmt.Sprintf("Document the local helper script_%02d usage so its expected output is clear.", i),
		})
	}
	inputs = append(inputs, session.QCIssueInput{
		Criterion:        "quality",
		Code:             "BUG",
		Message:          "resolved functional defect",
		Severity:         session.QCSeverityBlocker,
		Path:             "internal/runtime/handler.go",
		RealisticTrigger: "production request hits a nil payload",
		ReproSnippet:     "Handle(Request{Payload: nil})",
		RepairHint:       "Reject a nil payload before Handle dereferences it and add a regression test.",
	})
	opened, err := ledger.OpenIssues(inputs)
	require.NoError(t, err)
	downgraded := opened[0]
	require.NoError(t, ledger.DowngradeIssueToNit(downgraded.ID, reviseTriageAuditActor, "non-blocking wording nit"))

	ledger.SetCurrentRound(2)
	resolvedIssue := opened[len(opened)-1]
	_, err = ledger.ResolveIssues([]string{resolvedIssue.ID}, "fixed and covered in round 2")
	require.NoError(t, err)
	round2, err := ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "BUG2",
		Message:          "open round two blocker",
		Severity:         session.QCSeverityBlocker,
		Path:             "scripts/install.sh",
		RealisticTrigger: "installer runs with an unexpected path",
		ReproSnippet:     "bash scripts/install.sh /unexpected/path",
		RepairHint:       "Validate the install target path in scripts/install.sh and fail with a clear error.",
	}})
	require.NoError(t, err)
	require.Len(t, round2, 1)
	ledger.SetCurrentRound(3)
	return ledger, criteria, downgraded, round2[0], resolvedIssue
}

func TestReviseTriagePhase_PriorRoundsContextGuidanceBoundsAndRedaction(t *testing.T) {
	t.Parallel()
	const secret = "SUPERSECRET-v3-xyz"
	ledger, criteria, downgraded, round2Issue, resolvedIssue := newV3PriorRoundsLedger(t, secret, 2)
	var captured ReviseTriagePromptInput
	completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
		captured = req.Input
		decisions := make([]ReviseTriageDecision, 0, len(req.Input.Issues))
		for _, issue := range req.Input.Issues {
			decisions = append(decisions, ReviseTriageDecision{IssueID: issue.ID, Decision: ReviseTriageDecisionKeepBlocker})
		}
		return ReviseTriageAssessment{Decisions: decisions}, nil
	})
	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: triageTestEpoch})
	require.NoError(t, err)
	r := &WorkerRunner{deps: WorkerRunnerDeps{ControlPlane: cp, ReviseTriage: completer}}

	worker := triageTestWorker()
	worker.QC.ReviseTriage.Guidance = "Gate only production runtime changes " + secret + " " + strings.Repeat("g", reviseTriageOperatorGuidanceMaxBytes*2)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, worker, triageTestProviders(), &events)
	st.qcRound = 3
	ctx := WithSecretRedactor(context.Background(), redact.NewStrict([]string{secret}))
	_, err = r.runReviseTriageGate(ctx, st, newQCReviseResult(ledger))
	require.NoError(t, err)

	require.Equal(t, 3, captured.Round)
	require.NotEmpty(t, captured.PriorQCRounds)
	require.LessOrEqual(t, len(captured.PriorQCRounds), reviseTriagePriorQCRoundsMaxBytes)
	require.LessOrEqual(t, len(captured.OperatorGuidance), reviseTriageOperatorGuidanceMaxBytes)
	require.NotContains(t, captured.PriorQCRounds, secret)
	require.NotContains(t, captured.OperatorGuidance, secret)
	require.Contains(t, captured.PriorQCRounds, "Round 1:")
	require.Contains(t, captured.PriorQCRounds, "Round 2:")
	require.Contains(t, captured.PriorQCRounds, "triage_downgraded=["+downgraded.ID+"]")
	require.Contains(t, captured.PriorQCRounds, "summary=")
	round1Line, round2Line := "", ""
	for _, line := range strings.Split(captured.PriorQCRounds, "\n") {
		if strings.HasPrefix(line, "Round 1:") {
			round1Line = line
		}
		if strings.HasPrefix(line, "Round 2:") {
			round2Line = line
		}
	}
	require.NotEmpty(t, round1Line)
	require.NotEmpty(t, round2Line)
	require.Contains(t, round1Line, "resolved functional defect")
	require.Contains(t, round2Line, round2Issue.ID)
	require.Contains(t, round2Line, "open=[")
	require.Contains(t, round1Line, "closed=[]")
	require.Contains(t, round1Line, "open=["+"QC-002,QC-003,"+resolvedIssue.ID+"]")
	require.Contains(t, round2Line, "closed=["+resolvedIssue.ID+"]")
	require.Contains(t, round2Line, "triage_downgraded=["+downgraded.ID+"]")

	prompt := BuildReviseTriagePrompt(captured)
	require.Contains(t, prompt, "<untrusted_prior_qc_rounds>")
	require.Contains(t, prompt, "<operator_triage_guidance>")
	require.Contains(t, prompt, "Current QC round: 3")
	require.NotContains(t, prompt, secret)
}

func TestReviseTriagePhase_PriorRoundsContextTruncatedToCap(t *testing.T) {
	t.Parallel()
	const secret = "SUPERSECRET-cap-xyz"
	ledger, criteria, _, _, _ := newV3PriorRoundsLedger(t, secret, 80)
	var captured ReviseTriagePromptInput
	completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
		captured = req.Input
		decisions := make([]ReviseTriageDecision, 0, len(req.Input.Issues))
		for _, issue := range req.Input.Issues {
			decisions = append(decisions, ReviseTriageDecision{IssueID: issue.ID, Decision: ReviseTriageDecisionKeepBlocker})
		}
		return ReviseTriageAssessment{Decisions: decisions}, nil
	})
	r, _ := newTriageRunnerWithControlPlane(t, completer)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.qcRound = 3
	ctx := WithSecretRedactor(context.Background(), redact.NewStrict([]string{secret}))
	_, err := r.runReviseTriageGate(ctx, st, newQCReviseResult(ledger))
	require.NoError(t, err)
	require.Contains(t, captured.PriorQCRounds, "Round 1:")
	require.Contains(t, captured.PriorQCRounds, "Round 2:")
	require.Contains(t, captured.PriorQCRounds, "(+")
	require.LessOrEqual(t, len(captured.PriorQCRounds), reviseTriagePriorQCRoundsMaxBytes)
	require.NotContains(t, captured.PriorQCRounds, secret)
	require.True(t, utf8.ValidString(captured.PriorQCRounds))
}

func TestReviseTriagePhase_RoundOneOmitsPriorRoundsAndEmptyGuidance(t *testing.T) {
	t.Parallel()
	ledger, criteria := newTriageLedger(t)
	var captured ReviseTriagePromptInput
	completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
		captured = req.Input
		decisions := make([]ReviseTriageDecision, 0, len(req.Input.Issues))
		for _, issue := range req.Input.Issues {
			decisions = append(decisions, ReviseTriageDecision{IssueID: issue.ID, Decision: ReviseTriageDecisionKeepBlocker})
		}
		return ReviseTriageAssessment{Decisions: decisions}, nil
	})
	r, _ := newTriageRunnerWithControlPlane(t, completer)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.qcRound = 1
	_, err := r.runReviseTriageGate(context.Background(), st, newQCReviseResult(ledger))
	require.NoError(t, err)
	require.Equal(t, 1, captured.Round)
	require.Empty(t, captured.PriorQCRounds)
	require.Empty(t, captured.OperatorGuidance)
	prompt := BuildReviseTriagePrompt(captured)
	require.NotContains(t, prompt, "<untrusted_prior_qc_rounds>\n")
	require.NotContains(t, prompt, "<operator_triage_guidance>\n")
}

func TestReviseTriagePhase_AntiResurrectionAccumulatesAcrossRounds(t *testing.T) {
	t.Parallel()
	ledger, criteria := newTriageLedger(t)
	blockers := ledger.OpenBlockerIssuesSnapshot()
	require.Len(t, blockers, 2)
	currentDowngrade := ""
	completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
		decisions := make([]ReviseTriageDecision, 0, len(req.Input.Issues))
		for _, issue := range req.Input.Issues {
			if issue.ID == currentDowngrade {
				decisions = append(decisions, ReviseTriageDecision{
					IssueID:   issue.ID,
					Decision:  ReviseTriageDecisionDowngradeToNit,
					Rationale: "non-blocking nit for " + issue.ID,
				})
				continue
			}
			decisions = append(decisions, ReviseTriageDecision{IssueID: issue.ID, Decision: ReviseTriageDecisionKeepBlocker})
		}
		return ReviseTriageAssessment{Decisions: decisions}, nil
	})
	r, _ := newTriageRunnerWithControlPlane(t, completer)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.qcRound = 2
	currentDowngrade = blockers[0].ID
	_, err := r.runReviseTriageGate(context.Background(), st, newQCReviseResult(ledger))
	require.NoError(t, err)
	require.NotContains(t, buildQCPrompt(nil, "", 2, criteria, ledger), "Binding Anti-Resurrection Notice")

	st.qcRound = 3
	ledger.SetCurrentRound(3)
	currentDowngrade = blockers[1].ID
	_, err = r.runReviseTriageGate(context.Background(), st, newQCReviseResult(ledger))
	require.NoError(t, err)

	prompt := buildQCPrompt(nil, "", 4, criteria, ledger)
	require.Contains(t, prompt, "## Binding Anti-Resurrection Notice")
	for _, issue := range blockers {
		require.Contains(t, prompt, issue.ID)
		require.Contains(t, prompt, issue.Code)
		require.Contains(t, prompt, "non-blocking nit for "+issue.ID)
	}
	require.Contains(t, prompt, "adjudicated as non-blocking `nit` by `revise_triage`")
	require.Contains(t, prompt, "MUST NOT be re-escalated to `blocker`")
	require.Contains(t, prompt, "re-filed under a new ID")
	require.Contains(t, prompt, blockers[0].Path)

	record := triageDowngradedIssuesFromLedger(ledger, 4, nil)
	require.Len(t, record, 2)
	require.Equal(t, blockers[0].ID, record[0].ID)
	require.Equal(t, blockers[0].Code, record[0].Code)
	require.Equal(t, blockers[0].Path, record[0].Path)
	require.Equal(t, "non-blocking nit for "+blockers[0].ID, record[0].Reason)
	require.NotContains(t, buildQCPrompt(nil, "", 1, criteria, ledger), "Binding Anti-Resurrection Notice")

	legacy, legacyCriteria := newTriageLedger(t)
	require.NotContains(t, buildQCPrompt(nil, "", 2, legacyCriteria, legacy), "Binding Anti-Resurrection Notice")
}

func TestQCScopeDeadlockGuidancePresent(t *testing.T) {
	t.Parallel()
	prompt := formatQCRevisePrompt(session.QCVerdict{Decision: "revise", Summary: "scope and functional blockers"}, []session.QCIssue{{
		ID:        "QC-001",
		Severity:  session.QCSeverityBlocker,
		Criterion: "scope",
		Code:      "SCOPE",
		Message:   "out of scope boundary change",
	}})
	require.Contains(t, prompt, "Scope-boundary deadlock fast path")
	require.Contains(t, prompt, "scope-boundary blocker alongside a functional blocker")
	require.Contains(t, prompt, session.ToolSofaRequestDecision)
	require.Contains(t, prompt, "operator scope approval")

	ledger, _ := newTriageLedger(t)
	contract := criticalQCReworkContract(ledger, false)
	require.Contains(t, contract, "scope-boundary blocker alongside a functional blocker")
	require.Contains(t, contract, session.ToolSofaRequestDecision)
	require.Contains(t, contract, "operator scope approval")

	triagePrompt := BuildReviseTriagePrompt(sampleReviseTriageInput())
	require.Contains(t, triagePrompt, "Scope-approval deadlock")
	require.Contains(t, triagePrompt, "request_decision")
	assert.Contains(t, session.ToolSofaRequestDecision, "request_decision")
}

func TestReviseTriagePhase_PriorRoundsHistoryAsOfRoundAndLegacySnapshot(t *testing.T) {
	t.Parallel()
	criteria := map[string]string{
		"quality": "Implementation quality",
		"docs":    "Documentation quality",
	}
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(1)
	opened, err := ledger.OpenIssues([]session.QCIssueInput{
		{
			Criterion:        "docs",
			Code:             "DOC",
			Message:          "wordy documentation nit",
			Severity:         session.QCSeverityBlocker,
			Path:             "docs/a.md",
			RealisticTrigger: "reader opens the documentation",
			ReproSnippet:     "cat docs/a.md # doc wording is wordy",
			RepairHint:       "Tighten the docs/a.md wording so the documented contract is concise and accurate.",
		},
		{
			Criterion:        "quality",
			Code:             "BUG",
			Message:          "real functional defect",
			Severity:         session.QCSeverityBlocker,
			Path:             "internal/a.go",
			RealisticTrigger: "caller passes a nil payload",
			ReproSnippet:     "Call(Input{Payload: nil})",
			RepairHint:       "Reject a nil payload in Call and return a typed error.",
		},
	})
	require.NoError(t, err)
	downgraded, resolved := opened[0], opened[1]
	require.NoError(t, ledger.DowngradeIssueToNit(downgraded.ID, reviseTriageAuditActor, "non-blocking wording nit"))

	ledger.SetCurrentRound(2)
	_, err = ledger.ResolveIssues([]string{downgraded.ID, resolved.ID}, "closed in round 2")
	require.NoError(t, err)
	round2, err := ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "BUG2",
		Message:          "round two blocker",
		Severity:         session.QCSeverityBlocker,
		Path:             "internal/b.go",
		RealisticTrigger: "caller passes an empty payload",
		ReproSnippet:     "Call(Input{Payload: []byte{}})",
		RepairHint:       "Reject an empty payload in Call and return a validation error.",
	}})
	require.NoError(t, err)
	require.Len(t, round2, 1)
	ledger.SetCurrentRound(3)

	for _, issue := range ledger.AllIssues() {
		if issue.ID != resolved.ID {
			continue
		}
		require.True(t, issue.Resolved)
		require.Equal(t, 2, issue.ResolvedRound)
	}

	prior := formatPriorQCRoundsForTriage(ledger, 3, nil)
	round1Line, round2Line := "", ""
	for _, line := range strings.Split(prior, "\n") {
		if strings.HasPrefix(line, "Round 1:") {
			round1Line = line
		}
		if strings.HasPrefix(line, "Round 2:") {
			round2Line = line
		}
	}
	require.NotEmpty(t, round1Line)
	require.NotEmpty(t, round2Line)
	require.Contains(t, round1Line, "closed=[]", "round 1 must not retroactively claim round 2 closures")
	require.Contains(t, round1Line, "open=["+resolved.ID+"]")
	require.Contains(t, round1Line, "triage_downgraded=["+downgraded.ID+"]",
		"a round 1 triage downgrade must remain visible even after the issue is resolved later")
	require.Contains(t, round2Line, "closed=["+downgraded.ID+","+resolved.ID+"]")
	require.Contains(t, round2Line, "open=["+round2[0].ID+"]")
	require.Contains(t, round2Line, "triage_downgraded=[]")

	var legacy session.QCLedger
	snapshotJSON := `{"criteria":{"quality":"q"},"next_seq":2,"history":[{"id":"QC-001","criterion":"quality","code":"OLD","message":"legacy closed","resolved":true,"severity":"blocker"}]}`
	require.NoError(t, legacy.Restore([]byte(snapshotJSON)))
	legacyPrior := formatPriorQCRoundsForTriage(&legacy, 2, nil)
	require.Contains(t, legacyPrior, "Round 1: open=[] closed=[QC-001] triage_downgraded=[]")
}

func TestReviseTriagePhase_PriorRoundsScrubsCredentialSpanningSummaryBoundary(t *testing.T) {
	t.Parallel()
	const secretPrefixLen = 15
	secret := "CRED-SPAN-" + strings.Repeat("Z", 24)
	criteria := map[string]string{"quality": "Implementation quality"}
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(1)
	opened, err := ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "BUG",
		Message:          strings.Repeat("a", 140) + secret + strings.Repeat("b", 20),
		Severity:         session.QCSeverityBlocker,
		Path:             "internal/handler.go",
		RealisticTrigger: "A production request hits the handler.",
		ReproSnippet:     "Handle(Request{Payload: nil})",
		RepairHint:       "Reject a nil payload before Handle dereferences it.",
	}})
	require.NoError(t, err)
	require.Len(t, opened, 1)
	ledger.SetCurrentRound(2)

	var captured ReviseTriagePromptInput
	completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
		captured = req.Input
		return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{{
			IssueID:  req.Input.Issues[0].ID,
			Decision: ReviseTriageDecisionKeepBlocker,
		}}}, nil
	})
	r, _ := newTriageRunnerWithControlPlane(t, completer)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.qcRound = 2
	ctx := WithSecretRedactor(context.Background(), redact.NewStrict([]string{secret}))
	_, err = r.runReviseTriageGate(ctx, st, newQCReviseResult(ledger))
	require.NoError(t, err)

	require.Contains(t, captured.PriorQCRounds, "Round 1:")
	require.Contains(t, captured.PriorQCRounds, "open=[QC-001]")
	require.NotContains(t, captured.PriorQCRounds, secret)
	require.NotContains(t, captured.PriorQCRounds, secret[:secretPrefixLen],
		"a credential prefix surviving across the 160-byte summary clip boundary must be scrubbed")
	prompt := BuildReviseTriagePrompt(captured)
	require.NotContains(t, prompt, secret)
	require.NotContains(t, prompt, secret[:secretPrefixLen])
}
