package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

func (r *WorkerRunner) executeWorkQCLoop(ctx context.Context, st *runState) (NodeOutcome, bool, error) {
	for {
		outcome, action, err := r.runWorkPhase(ctx, st)
		switch action {
		case loopReturn:
			return outcome, true, err
		case loopContinue:
			continue
		}
		outcome, action, err = r.runGatekeeperPhase(ctx, st)
		switch action {
		case loopReturn:
			return outcome, true, err
		case loopContinue:
			continue
		}
		outcome, action, err = r.runQCRoundPhase(ctx, st)
		switch action {
		case loopReturn:
			return outcome, true, err
		case loopContinue:
			continue
		}
		return NodeOutcome{}, false, nil
	}
}

func (r *WorkerRunner) runWorkPhase(ctx context.Context, st *runState) (NodeOutcome, loopAction, error) {
	st.refreshBoard()
	st.gatekeeperVerifiedTree = ""
	st.workAttempt++
	params, err := st.buildWorkTurn()
	if err != nil {
		outcome, failErr := failedOutcome(err)
		return outcome, loopReturn, failErr
	}
	reprosGuard, guardErr := captureQCReprosGuard(st.roots.qcReprosDir, "work")
	if guardErr != nil {
		outcome, failErr := failedOutcome(guardErr)
		return outcome, loopReturn, failErr
	}
	workRes, workErr := r.runWorkAttempt(ctx, *params)
	if workErr != nil {
		return r.handleWorkAttemptError(ctx, st, workErr)
	}
	if tamperErr := reprosGuard.verify(); tamperErr != nil {
		outcome, failErr := failedOutcome(tamperErr)
		return outcome, loopReturn, failErr
	}
	st.absorbWorkResult(workRes)
	if outcome, terminal, specialErr := r.handleSpecialWorkOutcome(ctx, st, workRes); terminal {
		return outcome, loopReturn, specialErr
	}
	if outcome, action, freezeErr := r.verifyWorkFreeze(ctx, st); action != loopNext {
		return outcome, action, freezeErr
	}
	if outcome, action, artErr := r.validateWorkArtifacts(ctx, st); action != loopNext {
		return outcome, action, artErr
	}
	if err := r.prepareQCWorkspaceForRound(ctx, st); err != nil {
		outcome, failErr := failedOutcome(err)
		return outcome, loopReturn, failErr
	}
	return NodeOutcome{}, loopNext, nil
}

func (r *WorkerRunner) handleWorkAttemptError(ctx context.Context, st *runState, workErr error) (NodeOutcome, loopAction, error) {
	if rbErr := r.rollbackUnauthorizedState(ctx, st.nesting, st.roots.workspaceDir, st.req.Worker.WritablePaths, st.cfg.forbiddenPrefixes); rbErr != nil {
		outcome, failErr := failedOutcome(rbErr)
		return outcome, loopReturn, failErr
	}
	outcome, failErr := failedOutcome(workErr)
	if errors.Is(workErr, session.ErrProtocolAttemptsExhausted) {
		return outcome, loopReturn, nil
	}
	return outcome, loopReturn, failErr
}

func (s *runState) absorbWorkResult(workRes session.WorkResult) {
	if workRes.SessionID != "" {
		s.lastWorkSessionID = workRes.SessionID
	}
	if summary := strings.TrimSpace(workRes.Outcome.Summary); summary != "" {
		s.lastWorkSummary = summary
	}
	if len(workRes.Diaries) > 0 {
		d := workRes.Diaries[len(workRes.Diaries)-1]
		s.lastDiary = &d
		s.absorbRecentDiaryInputs(workRes.Diaries)
	}
	if len(workRes.Outcome.ResultJSON) > 0 {
		s.resultJSON = append([]byte(nil), workRes.Outcome.ResultJSON...)
	}
}

func (r *WorkerRunner) handleSpecialWorkOutcome(ctx context.Context, st *runState, workRes session.WorkResult) (NodeOutcome, bool, error) {
	switch workRes.Outcome.Status {
	case session.OutcomeWaitingHuman:
		pauseDiary := pauseCheckpointDiary(st.lastDiary, workRes.Outcome.DecisionRequest, workRes.Outcome.PauseReason)
		if _, ckptErr := st.saveCheckpoint(ctx, pauseDiary); ckptErr != nil {
			outcome, failErr := failedOutcome(ckptErr)
			return outcome, true, failErr
		}
		if err := r.persistQCLedger(ctx, st.req.Epoch, st.qcLedger); err != nil {
			outcome, failErr := failedOutcome(err)
			return outcome, true, failErr
		}
		return NodeOutcome{
			Status:          StatusWaitingHuman,
			DecisionRequest: workRes.Outcome.DecisionRequest,
			PauseReason:     workRes.Outcome.PauseReason,
		}, true, nil

	case session.OutcomePaused:
		if err := r.persistQCLedger(ctx, st.req.Epoch, st.qcLedger); err != nil {
			outcome, failErr := failedOutcome(err)
			return outcome, true, failErr
		}
		return NodeOutcome{Status: StatusPaused}, true, nil

	case session.OutcomeAgentEscalated:
		escName := ""
		if workRes.Outcome.Escalation != nil {
			escName = workRes.Outcome.Escalation.FallbackName
		}
		fb, found := findFallback(st.req.Worker.Fallbacks, "agent_escalated", escName)
		if !found {
			return NodeOutcome{Status: StatusFailed, FailureReason: "agent escalated without matching fallback"}, true, nil
		}
		if rbErr := r.rollbackUnauthorizedState(ctx, st.nesting, st.roots.workspaceDir, st.req.Worker.WritablePaths, st.cfg.forbiddenPrefixes); rbErr != nil {
			outcome, failErr := failedOutcome(rbErr)
			return outcome, true, failErr
		}
		escDiary := effectiveCheckpointDiary(st.lastDiary, "agent escalated to fallback "+fb.Name, "hand off to "+fb.Target)
		if _, ckptErr := st.saveCheckpoint(ctx, escDiary); ckptErr != nil {
			outcome, failErr := failedOutcome(ckptErr)
			return outcome, true, failErr
		}
		fbArts, pubErr := r.publishFallbackArtifacts(ctx, st.artSvc, st.req.RunID, st.roots.artifactsDir, st.req.Worker.Artifacts, fb.Artifacts)
		if pubErr != nil {
			outcome, failErr := failedOutcome(pubErr)
			return outcome, true, failErr
		}
		return NodeOutcome{
			Status:            StatusFallbackTriggered,
			FallbackName:      fb.Name,
			FallbackTarget:    fb.Target,
			FallbackReason:    "agent_escalated",
			FallbackArtifacts: fbArts,
		}, true, nil
	}
	return NodeOutcome{}, false, nil
}

func (r *WorkerRunner) verifyWorkFreeze(ctx context.Context, st *runState) (NodeOutcome, loopAction, error) {
	if syncErr := st.nesting.SyncWorktree(ctx); syncErr != nil {
		outcome, failErr := failedOutcome(syncErr)
		return outcome, loopReturn, failErr
	}
	changed, err := r.deps.GitAdapter.StatusPaths(ctx, st.roots.workspaceDir)
	if err != nil {
		outcome, failErr := failedOutcome(err)
		return outcome, loopReturn, failErr
	}
	unauth := git.FilterTrustedGitignore(
		git.FindUnauthorizedPathsWithForbidden(changed, st.req.Worker.WritablePaths, st.cfg.forbiddenPrefixes),
		st.roots.workspaceDir)
	if len(unauth) == 0 {
		return NodeOutcome{}, loopNext, nil
	}
	if rbErr := r.deps.GitAdapter.RevertPaths(ctx, st.roots.workspaceDir, unauth); rbErr != nil {
		outcome, failErr := failedOutcome(rbErr)
		return outcome, loopReturn, failErr
	}
	if resetErr := st.nesting.ResetToTrusted(ctx); resetErr != nil {
		outcome, failErr := failedOutcome(resetErr)
		return outcome, loopReturn, failErr
	}
	return NodeOutcome{
		Status:        StatusFailed,
		FailureReason: fmt.Sprintf("unauthorized paths detected after work freeze and reverted: %s", strings.Join(unauth, ", ")),
	}, loopReturn, nil
}

func (r *WorkerRunner) validateWorkArtifacts(ctx context.Context, st *runState) (NodeOutcome, loopAction, error) {
	if len(st.artifactDecls) == 0 {
		return NodeOutcome{}, loopNext, nil
	}
	_, artIssues, artErr := artifact.Validate(st.roots.artifactsDir, st.artifactDecls)
	if artErr != nil {
		outcome, failErr := failedOutcome(artErr)
		return outcome, loopReturn, failErr
	}
	if len(artIssues) == 0 {
		return NodeOutcome{}, loopNext, nil
	}
	if st.artifactReworks < st.maxArtReworks {
		st.artifactReworks++
		st.reworkPrompt = formatArtifactIssuesPromptWithRoot(artIssues, st.promptPathLayout().artifactsRoot)
		return NodeOutcome{}, loopContinue, nil
	}
	return NodeOutcome{Status: StatusFailed, FailureReason: formatArtifactIssuesPromptWithRoot(artIssues, st.promptPathLayout().artifactsRoot)}, loopReturn, nil
}

func (r *WorkerRunner) prepareQCWorkspaceForRound(ctx context.Context, st *runState) error {
	st.hostQC = nil
	qc := st.req.Worker.QC
	if st.cfg.qcIsHost && qc != nil && (len(qc.Gatekeepers) > 0 || len(st.qcCriteria) > 0) {
		hostQC, err := r.prepareHostQCWorkspace(ctx, st.roots.execRoot, sandboxruntime.NodeQCRole, st.roots.workspaceDir,
			hostQCStateDirs{ArtifactsDir: st.roots.artifactsDir, ImportsDir: st.roots.importsDir}, st.qcRound+1)
		if err != nil {
			return err
		}
		st.hostQC = hostQC
	}
	st.qcWorkspaceDir = st.roots.workspaceDir
	st.qcImportsDir = st.roots.importsDir
	st.qcArtifactsDir = st.roots.artifactsDir
	if st.hostQC != nil {
		st.qcWorkspaceDir = st.hostQC.WorkspaceDir
		st.qcImportsDir = st.hostQC.ImportsDir
		st.qcArtifactsDir = st.hostQC.ArtifactsDir
	}
	if st.nodeContainer != nil {
		st.qcWorkspaceDir = st.workWorkspaceDir
		st.qcImportsDir = st.roots.importsDir
		st.qcArtifactsDir = st.roots.artifactsDir
	}
	return nil
}

func (r *WorkerRunner) runGatekeeperPhase(ctx context.Context, st *runState) (NodeOutcome, loopAction, error) {
	qc := st.req.Worker.QC
	if qc == nil || len(qc.Gatekeepers) == 0 {
		if tamperErr := st.hostQC.verifyIsolation(); tamperErr != nil {
			outcome, failErr := failedOutcome(tamperErr)
			return outcome, loopReturn, failErr
		}
		return NodeOutcome{}, loopNext, nil
	}
	st.gatekeeperAttempt++
	st.emitGatekeeper(harnessruntime.EventGatekeeperStart, st.gatekeeperAttempt, fmt.Sprintf("running %d gatekeeper(s)", len(qc.Gatekeepers)))
	testedTree := r.captureGatekeeperTestedTree(ctx, st.qcWorkspaceDir)
	results, gkFail, gkErr, phaseErr := r.executeGatekeepers(ctx, st)
	if phaseErr != nil {
		outcome, failErr := failedOutcome(phaseErr)
		return outcome, loopReturn, failErr
	}
	return r.handleGatekeeperResult(ctx, st, results, gkFail, gkErr, testedTree)
}

func (r *WorkerRunner) executeGatekeepers(ctx context.Context, st *runState) ([]sandboxruntime.GatekeeperRunResult, *sandboxruntime.GatekeeperFailure, error, error) {
	nestingEnv, envErr := materializeContainerNestingEnv(st.cfg.qcSandbox.ContainerNesting, st.cfg.lookupEnv)
	if envErr != nil {
		return nil, nil, nil, envErr
	}
	var gkFail *sandboxruntime.GatekeeperFailure
	var gkErr error
	var roundResults []sandboxruntime.GatekeeperRunResult
	for _, gatekeeper := range st.req.Worker.QC.Gatekeepers {
		guard, guardErr := captureContainerQCGuard(st.nodeContainer, st.workWorkspaceDir,
			hostQCStateDirs{ArtifactsDir: st.roots.artifactsDir, ImportsDir: st.roots.importsDir, QCReprosDir: st.roots.qcReprosDir},
			st.gatekeeperAttempt, qcWorkspaceRestorerFor(r.deps.GitAdapter))
		if guardErr != nil {
			return nil, nil, nil, guardErr
		}
		reprosGuard, reprosGuardErr := captureQCReprosGuard(st.roots.qcReprosDir, "gatekeeper")
		if reprosGuardErr != nil {
			return nil, nil, nil, reprosGuardErr
		}
		gkFail, gkErr = r.sandboxEngine().RunGatekeepers(ctx, sandboxruntime.GatekeeperRunSpec{
			Sandbox:               st.cfg.qcSandbox,
			HostWorkspaceDir:      st.qcWorkspaceDir,
			BundleDir:             st.req.BundleDir,
			ImportsDir:            st.qcImportsDir,
			ArtifactsDir:          st.qcArtifactsDir,
			HostOS:                st.cfg.hostOS,
			NestingStorageVolume:  "",
			NestingEnv:            nestingEnv,
			ExistingContainerName: nodeContainerName(st.nodeContainer),
			AllocatedDevices:      st.req.AllocatedDevices,
			Results:               &roundResults,
		}, []workerspec.GatekeeperConfig{gatekeeper})
		if st.nodeContainer != nil {
			r.reapNodeContainerProcesses(st.req)
		}
		if tamperErr := st.hostQC.verifyIsolation(); tamperErr != nil {
			return nil, nil, nil, tamperErr
		}
		if tamperErr := guard.verify(); tamperErr != nil {
			return nil, nil, nil, tamperErr
		}
		if tamperErr := reprosGuard.verify(); tamperErr != nil {
			return nil, nil, nil, tamperErr
		}
		guard.restoreWorkspace(ctx, st.gatekeeperAttempt, qcWorkspaceWarnFunc(st.req))
		if gkErr != nil || gkFail != nil {
			break
		}
	}
	return roundResults, gkFail, gkErr, nil
}

func (r *WorkerRunner) handleGatekeeperResult(ctx context.Context, st *runState, results []sandboxruntime.GatekeeperRunResult, gkFail *sandboxruntime.GatekeeperFailure, gkErr error, testedTree string) (NodeOutcome, loopAction, error) {
	if gkErr != nil {
		st.emitGatekeeper(harnessruntime.EventGatekeeperFailure, st.gatekeeperAttempt, gkErr.Error())
		outcome, failErr := failedOutcome(gkErr)
		return outcome, loopReturn, failErr
	}
	if gkFail == nil {
		st.gatekeeperResults = results
		st.gatekeeperVerifiedTree = testedTree
		r.markCheckpointsMatchingTree(ctx, st, testedTree)
		st.emitGatekeeper(harnessruntime.EventGatekeeperResult, st.gatekeeperAttempt, "gatekeeper passed")
		return NodeOutcome{}, loopNext, nil
	}
	st.emitGatekeeper(harnessruntime.EventGatekeeperFailure, st.gatekeeperAttempt, formatGatekeeperFailurePrompt(gkFail))
	if st.gatekeeperReworks < st.maxGKReworks {
		st.gatekeeperReworks++
		st.reworkPrompt = formatGatekeeperFailurePrompt(gkFail)
		return NodeOutcome{}, loopContinue, nil
	}
	if fb, found := findFallback(st.req.Worker.Fallbacks, "gatekeeper_exhausted", ""); found {
		fbArts, pubErr := r.publishFallbackArtifacts(ctx, st.artSvc, st.req.RunID, st.roots.artifactsDir, st.req.Worker.Artifacts, fb.Artifacts)
		if pubErr != nil {
			outcome, failErr := failedOutcome(pubErr)
			return outcome, loopReturn, failErr
		}
		return NodeOutcome{
			Status:            StatusFallbackTriggered,
			FallbackName:      fb.Name,
			FallbackTarget:    fb.Target,
			FallbackReason:    "gatekeeper_exhausted",
			FallbackArtifacts: fbArts,
		}, loopReturn, nil
	}
	return NodeOutcome{Status: StatusFailed, FailureReason: formatGatekeeperFailurePrompt(gkFail)}, loopReturn, nil
}

func (s *runState) emitGatekeeper(kind harnessruntime.EventKind, round int, text string) {
	if s.req.OnEvent == nil {
		return
	}
	s.req.OnEvent(harnessruntime.Event{
		TimestampUnixNano: time.Now().UnixNano(),
		Kind:              kind,
		SessionRole:       "gatekeeper",
		Round:             round,
		Text:              text,
	})
}

func (r *WorkerRunner) runQCRoundPhase(ctx context.Context, st *runState) (NodeOutcome, loopAction, error) {
	if st.req.Worker.QC == nil || len(st.qcCriteria) == 0 {
		return NodeOutcome{}, loopNext, nil
	}
	st.syncPedanticCircuitStateFromLedger()
	if st.qcCircuitBroken {
		return r.skipQCRoundForCircuitBreaker(st), loopNext, nil
	}
	st.refreshBoard()
	st.qcRound++
	st.qcLedger.SetCurrentRound(st.qcRound)
	st.lastQCSessionID = ""
	st.resetQCVerdictTriageProjection()
	roundHeadSHA := r.captureQCRoundHeadSHA(ctx, st)
	promptOverride, err := r.buildFreshQCOverride(ctx, st)
	if err != nil {
		outcome, failErr := failedOutcome(err)
		return outcome, loopReturn, failErr
	}
	convergence := st.prepareQCRoundConvergence(ctx)
	defer st.qcLedger.ClearRoundGate()
	containerQC, guardErr := captureContainerQCGuard(st.nodeContainer, st.workWorkspaceDir,
		hostQCStateDirs{ArtifactsDir: st.roots.artifactsDir, ImportsDir: st.roots.importsDir},
		st.qcRound, qcWorkspaceRestorerFor(r.deps.GitAdapter))
	if guardErr != nil {
		outcome, failErr := failedOutcome(guardErr)
		return outcome, loopReturn, failErr
	}
	qcRes, qcErr := r.runQCRound(ctx, st.req, st.qcRoundParams(containerQC, promptOverride, convergence))
	containerQC.restoreWorkspace(ctx, st.qcRound, qcWorkspaceWarnFunc(st.req))
	if tamperErr := containerQC.verify(); tamperErr != nil {
		_ = r.snapshotQCReprosToLedger(ctx, st)
		_ = r.persistQCLedger(ctx, st.req.Epoch, st.qcLedger)
		outcome, failErr := failedOutcome(tamperErr)
		return outcome, loopReturn, failErr
	}
	if qcErr == nil && roundHeadSHA != "" {
		st.prevQCRoundSHA = roundHeadSHA
		st.qcLedger.SetLastAuditedSHA(roundHeadSHA)
	}
	if snapReproErr := r.snapshotQCReprosToLedger(ctx, st); snapReproErr != nil {
		outcome, failErr := failedOutcome(snapReproErr)
		return outcome, loopReturn, failErr
	}
	if snapErr := r.persistQCLedger(ctx, st.req.Epoch, st.qcLedger); snapErr != nil {
		outcome, failErr := failedOutcome(snapErr)
		return outcome, loopReturn, failErr
	}
	if qcErr != nil {
		outcome, failErr := failedOutcome(qcErr)
		if errors.Is(qcErr, session.ErrProtocolAttemptsExhausted) {
			return outcome, loopReturn, nil
		}
		return outcome, loopReturn, failErr
	}
	st.lastQCSessionID = qcRes.SessionID
	var gateResult reviseTriageGateResult
	if !isReviseQCDecision(qcRes.Verdict.Decision) || st.qcLedger.HasNewBlockerOrHintUpdateInRound(st.effectiveQCAuditRound()) {
		var gateErr error
		gateResult, gateErr = r.runReviseTriageGate(ctx, st, &qcRes)
		if gateErr != nil {
			outcome, failErr := failedOutcome(gateErr)
			return outcome, loopReturn, failErr
		}
	}
	if !gateResult.emitted {
		st.emitQCVerdictSummary(qcRes.Verdict, st.qcLedger.OpenIssuesSnapshot())
	}
	if !isReviseQCDecision(qcRes.Verdict.Decision) {
		return NodeOutcome{}, loopNext, nil
	}
	if !gateResult.allPedantic {
		if resetErr := r.resetConsecutivePedanticQCRounds(ctx, st); resetErr != nil {
			outcome, failErr := failedOutcome(resetErr)
			return outcome, loopReturn, failErr
		}
	}
	return r.handleQCRevise(ctx, st, qcRes)
}

func (r *WorkerRunner) skipQCRoundForCircuitBreaker(st *runState) NodeOutcome {
	st.refreshBoard()
	st.qcRound++
	st.qcLedger.SetCurrentRound(st.qcRound)
	st.resetQCVerdictTriageProjection()
	verdict := session.QCVerdict{
		Decision: "pass",
		Summary: fmt.Sprintf("QC circuit breaker active after %d consecutive all-pedantic rounds; skipped QC round",
			st.consecutivePedanticQCRounds),
	}
	st.emitQCVerdictSummary(verdict, st.qcLedger.OpenIssuesSnapshot())
	return NodeOutcome{}
}

func (r *WorkerRunner) buildFreshQCOverride(ctx context.Context, st *runState) (string, error) {
	if !st.forceFreshNextQC {
		return "", nil
	}
	st.forceFreshNextQC = false
	st.lastQCSessionID = ""
	st.qcLedger.SupersedeAllOpenIssues(session.QCSupersededByArbitrationReason, st.qcRound)
	st.qcLedger.ResetFreezeBaselineForFreshQC(st.effectiveQCAuditRound())
	if persistErr := r.persistQCLedger(ctx, st.req.Epoch, st.qcLedger); persistErr != nil {
		return "", persistErr
	}
	freshBase := strings.TrimSpace(st.baseSHA)
	diff, headSHA, _, diffErr := r.captureWorkspaceDiff(ctx, st.qcWorkspaceDir, freshBase, arbitrationDiffLimitBytes)
	if diffErr != nil {
		return "", diffErr
	}
	override := strings.TrimSpace(session.FormatFreshQCArbitrationNotice(session.FreshQCArbitrationInput{
		SpecPrompt:        st.req.QCPrompt,
		Criteria:          st.qcCriteria,
		GatekeeperSummary: formatGatekeeperPassSummary(st.gatekeeperResults),
		BaseSHA:           freshBase,
		HeadSHA:           headSHA,
		Diff:              diff,
		MaxDiffBytes:      arbitrationDiffLimitBytes,
		HumanDecision:     st.freshQCHumanDecision,
		HumanPlan:         st.freshQCHumanPlan,
	}))
	if notice := formatTriageAntiResurrectionNotice(triageDowngradedIssuesFromLedger(st.qcLedger, st.qcRound, SecretRedactorFromContext(ctx))); notice != "" {
		if override != "" {
			override += "\n\n"
		}
		override += notice
	}
	return override, nil
}

type qcRoundConvergence struct {
	policy                 session.ConvergencePolicy
	relRound               int
	frozen                 bool
	deltaSpans             *session.UnifiedDiffDeltaSpans
	maxNonHostToolCalls    int
	priorTriageCalibration string
}

func (s *runState) prepareQCRoundConvergence(ctx context.Context) qcRoundConvergence {
	qc := s.req.Worker.QC
	policy := session.ConvergencePolicy{
		MaxQCRounds:      qc.MaxQCRounds,
		FreezeAfterRound: qc.FreezeAfterRound,
		BlockerQuotas:    qc.BlockerQuotas,
	}
	effectiveRound := s.effectiveQCAuditRound()
	relRound := s.qcLedger.RelativeEffectiveRound(effectiveRound)
	frozen := policy.IsFrozenRelRound(relRound)

	var deltaSpans *session.UnifiedDiffDeltaSpans
	if !frozen && relRound >= 2 && git.IsValidCommitSHA(strings.TrimSpace(s.prevQCRoundSHA)) {
		dir := strings.TrimSpace(s.qcWorkspaceDir)
		if dir == "" {
			dir = strings.TrimSpace(s.roots.workspaceDir)
		}
		if parsed, ok := captureQCRoundDeltaSpans(ctx, dir, s.prevQCRoundSHA); ok {
			deltaSpans = parsed
		}
	}

	workspaceRoot := sandboxruntime.DefaultContainerWorkingDir
	artifactsRoot := workerspec.ContainerArtifactsRoot
	if sandboxspec.HostRuntime == s.cfg.qcSandbox.Runtime {
		workspaceRoot = s.qcWorkspaceDir
		artifactsRoot = s.qcArtifactsDir
	}
	s.qcLedger.SetRoundGate(session.QCRoundGateConfig{
		Policy:        policy,
		DeltaSpans:    qcDeltaLineSet(deltaSpans),
		WorkspaceRoot: workspaceRoot,
		ArtifactsRoot: artifactsRoot,
		Enforce:       true,
	})

	var priorCalibration string
	if !frozen && relRound >= 2 {
		priorCalibration = formatPriorTriageCalibrationForSystemPrompt(s.qcLedger, effectiveRound, SecretRedactorFromContext(ctx))
	}

	maxNonHostToolCalls := policy.NonHostToolCapForRelRound(relRound, 0)
	if frozen {
		maxNonHostToolCalls = session.FrozenNonHostToolCap(len(s.qcLedger.OpenBlockerIssuesSnapshot()))
	}

	return qcRoundConvergence{
		policy:                 policy,
		relRound:               relRound,
		frozen:                 frozen,
		deltaSpans:             deltaSpans,
		maxNonHostToolCalls:    maxNonHostToolCalls,
		priorTriageCalibration: priorCalibration,
	}
}

func captureQCRoundDeltaSpans(ctx context.Context, workspaceDir, prevRoundSHA string) (*session.UnifiedDiffDeltaSpans, bool) {
	dir := strings.TrimSpace(workspaceDir)
	prev := strings.TrimSpace(prevRoundSHA)
	if dir == "" || !git.IsValidCommitSHA(prev) {
		return nil, false
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "-c", "core.quotepath=false", "diff", "--no-color", "--no-ext-diff", "-U0", prev, "HEAD") //nolint:gosec // G204: vetted git diff with validated commit SHA
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, false
	}
	return session.ParseUnifiedDiffDeltaSpans(stdout.String(), session.DefaultDeltaLineMargin), true
}

func formatPriorTriageCalibrationForSystemPrompt(ledger *session.QCLedger, effectiveRound int, redactor *redact.Redactor) string {
	downgraded := triageDowngradedIssuesFromLedger(ledger, effectiveRound, redactor)
	if len(downgraded) == 0 {
		return ""
	}
	var b strings.Builder
	for _, iss := range downgraded {
		fmt.Fprintf(&b, "- [%s] %s", iss.ID, strings.TrimSpace(iss.Code))
		if p := strings.TrimSpace(iss.Path); p != "" {
			fmt.Fprintf(&b, " (%s)", p)
		}
		if r := strings.TrimSpace(iss.Reason); r != "" {
			fmt.Fprintf(&b, " — triage ruling: %s", r)
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func (s *runState) qcRoundParams(containerQC *containerQCWorkspace, promptOverride string, conv qcRoundConvergence) qcRoundParams {
	qcSkillsRoot := ""
	if strings.TrimSpace(s.qcContainerSkillsRoot) != "" {
		qcSkillsRoot = s.roots.qcSkillsRoot
	}
	return qcRoundParams{
		Round:               s.qcRound,
		BoardConversation:   s.boardConversation,
		Req:                 s.req,
		Criteria:            s.qcCriteria,
		Ledger:              s.qcLedger,
		Platform:            s.qcPlatform,
		HostOS:              s.cfg.hostOS,
		LookupEnv:           s.cfg.lookupEnv,
		QCSandbox:           s.cfg.qcSandbox,
		WorkHarness:         s.cfg.workHarness,
		HasWorkProvider:     s.cfg.hasWorkProvider,
		WorkProvider:        s.cfg.workProvider,
		WorkRetry:           s.cfg.workRetry,
		WorkspaceDir:        s.qcWorkspaceDir,
		ImportsDir:          s.qcImportsDir,
		ArtifactsDir:        s.qcArtifactsDir,
		ToolsDir:            s.roots.qcToolsDir,
		SessionStoreDir:     s.roots.qcStoreDir,
		ExecRoot:            s.roots.execRoot,
		HostQC:              s.hostQC,
		ContainerQC:         containerQC,
		ContainerToolsDir:   s.qcContainerToolsDir,
		ContainerSkillsRoot: s.qcContainerSkillsRoot,
		QCSkillsRoot:        qcSkillsRoot,
		ToolIPCDir:          s.roots.qcToolIPCDir,
		QCReprosDir:         s.roots.qcReprosDir,
		DualRoot:            s.usesDualRootNodeContainer(),
		OnSessionConfig: func(cfg harnessruntime.SessionConfig) {
			s.lastQCBase = cfg
		},
		OnPrepared: func(harness harnessspec.HarnessConfig, retry provider.RetryPolicy) {
			s.lastQCHarness = harness
			s.lastQCRetry = retry
		},
		PromptOverride:         promptOverride,
		PrevRoundSHA:           s.prevQCRoundSHA,
		ConvergencePolicy:      conv.policy,
		RelRound:               conv.relRound,
		Frozen:                 conv.frozen,
		DeltaSpans:             conv.deltaSpans,
		MaxNonHostToolCalls:    conv.maxNonHostToolCalls,
		PriorTriageCalibration: conv.priorTriageCalibration,
		OnSessionOpened: func(sessionID string, _ harnessruntime.Capabilities) {
			if sessionID != "" {
				s.lastQCSessionID = sessionID
			}
		},
	}
}

func (r *WorkerRunner) captureQCRoundHeadSHA(ctx context.Context, st *runState) string {
	if r == nil || r.deps.GitAdapter == nil || st == nil {
		return ""
	}
	dir := strings.TrimSpace(st.qcWorkspaceDir)
	if dir == "" {
		dir = strings.TrimSpace(st.roots.workspaceDir)
	}
	if dir == "" {
		return ""
	}
	headSHA, err := r.deps.GitAdapter.HeadSHA(ctx, dir)
	if err != nil {
		return ""
	}
	headSHA = strings.TrimSpace(headSHA)
	if !git.IsValidCommitSHA(headSHA) {
		return ""
	}
	return headSHA
}

func (r *WorkerRunner) handleQCRevise(ctx context.Context, st *runState, qcRes session.QCResult) (NodeOutcome, loopAction, error) {
	if outcome, action, handled, err := r.maybeRunArbitration(ctx, st, qcRes); handled {
		return outcome, action, err
	}
	if st.qcRound >= st.req.Worker.QC.MaxQCRounds {
		return r.exhaustQC(ctx, st, qcRes)
	}
	st.stripRepairHints = false
	if st.cfg.duo == nil && st.req.Worker.QC.MaxQCNegotiationRounds > 0 {
		return r.runNegotiationRework(ctx, st)
	}
	st.reworkPrompt = formatQCRevisePromptWithReprosRoot(qcRes.Verdict, qcRes.OpenIssues, st.qcReprosPromptRoot())
	return NodeOutcome{}, loopContinue, nil
}

func (r *WorkerRunner) maybeRunArbitration(ctx context.Context, st *runState, qcRes session.QCResult) (NodeOutcome, loopAction, bool, error) {
	duo := st.cfg.duo
	if duo == nil {
		return NodeOutcome{}, loopNext, false, nil
	}
	maxArbitrations := effectiveMaxArbitrations(duo)
	used := qcLedgerArbitrationsUsed(st.qcLedger)
	if used >= maxArbitrations {
		outcome, err := r.pauseForArbitrationExhaustion(ctx, st, qcRes, used, maxArbitrations)
		return outcome, loopReturn, true, err
	}
	if st.qcRound < duo.TriggerAfterRound {
		return NodeOutcome{}, loopNext, false, nil
	}
	outcome, action, err := r.runArbitrationRound(ctx, st, qcRes, duo.FreshQCAfterArbitration)
	return outcome, action, true, err
}

func (r *WorkerRunner) runArbitrationRound(ctx context.Context, st *runState, qcRes session.QCResult, freshQC bool) (NodeOutcome, loopAction, error) {
	arbRes, arbErr := r.runDuoReviewArbitration(ctx, st.duoReviewParams(qcRes))
	if arbErr != nil {
		outcome, failErr := failedOutcome(arbErr)
		return outcome, loopReturn, failErr
	}
	st.qcLedger.RecordArbitrationRun(arbRes.Outcome.Action == session.ArbitrationActionProceedE3 && freshQC)
	st.arbitrationExecuted = true
	if arbRes.Payload != nil {
		arbRes.Payload.ArbitrationsUsed = st.qcLedger.ArbitrationsUsed()
		arbRes.Payload.MaxArbitrations = effectiveMaxArbitrations(st.cfg.duo)
	}
	if persistErr := r.persistQCLedger(ctx, st.req.Epoch, st.qcLedger); persistErr != nil {
		outcome, failErr := failedOutcome(persistErr)
		return outcome, loopReturn, failErr
	}
	return r.routeArbitrationOutcome(ctx, st, qcRes, arbRes, freshQC)
}

func (s *runState) duoReviewParams(qcRes session.QCResult) duoReviewArbitrationParams {
	return duoReviewArbitrationParams{
		Req:               s.req,
		Round:             s.qcRound,
		Criteria:          s.qcCriteria,
		Ledger:            s.qcLedger,
		QCSummary:         qcRes.Verdict.Summary,
		ResultJSON:        s.resultJSON,
		GatekeeperResults: s.gatekeeperResults,
		QCSandbox:         s.cfg.qcSandbox,
		Platform:          s.qcPlatform,
		HostOS:            s.cfg.hostOS,
		LookupEnv:         s.cfg.lookupEnv,
		HasWorkProvider:   s.cfg.hasWorkProvider,
		WorkProvider:      s.cfg.workProvider,
		ExecRoot:          s.roots.execRoot,
		Expert1Paths:      s.roots.expert1Paths,
		Expert2Paths:      s.roots.expert2Paths,
		SofaRORoot:        s.roots.sofaRORoot,
		SofaRWRoot:        s.roots.sofaRWRoot,
		BaseSHA:           s.baseSHA,
		WorkspaceDir:      s.qcWorkspaceDir,
		ArtifactsDir:      s.qcArtifactsDir,
		ImportsDir:        s.qcImportsDir,
		QCReprosDir:       s.roots.qcReprosDir,
		DualRoot:          s.usesDualRootNodeContainer(),
		NodeContainer:     s.nodeContainer,
	}
}

func (r *WorkerRunner) routeArbitrationOutcome(ctx context.Context, st *runState, qcRes session.QCResult, arbRes *duoReviewArbitrationResult, freshQC bool) (NodeOutcome, loopAction, error) {
	switch arbRes.Outcome.Action {
	case session.ArbitrationActionPassOverride:
		st.lastQCSessionID = ""
		st.stripRepairHints = false
		return NodeOutcome{}, loopNext, nil
	case session.ArbitrationActionProceedE3:
		st.forceFreshNextQC = freshQC
		st.lastQCSessionID = ""
		st.stripRepairHints = true
		st.reworkPrompt = appendQCListIssuesRecoveryHint(session.FormatArbitrationReworkPrompt(session.ArbitrationReworkPromptInput{
			SpecPrompt:   st.req.QCPrompt,
			Criteria:     st.qcCriteria,
			UnmetIssues:  qcRes.OpenIssues,
			Expert1:      &arbRes.Expert1,
			Expert2:      &arbRes.Expert2,
			QCReprosRoot: st.qcReprosPromptRoot(),
		}))
		return NodeOutcome{}, loopContinue, nil
	default:
		outcome, err := r.pauseForArbitration(ctx, st, arbRes)
		return outcome, loopReturn, err
	}
}

func (r *WorkerRunner) pauseForArbitration(ctx context.Context, st *runState, arbRes *duoReviewArbitrationResult) (NodeOutcome, error) {
	return r.pauseForArbitrationDecision(ctx, st, arbRes.Outcome.Reason, arbRes.Payload)
}

func (r *WorkerRunner) pauseForArbitrationExhaustion(ctx context.Context, st *runState, qcRes session.QCResult, used, maxArbitrations int) (NodeOutcome, error) {
	payload := buildExhaustionArbitrationPayload(st.qcRound, qcRes, st.resultJSON, used, maxArbitrations)
	return r.pauseForArbitrationDecision(ctx, st, payload.RouteReason, payload)
}

func (r *WorkerRunner) pauseForArbitrationDecision(ctx context.Context, st *runState, reason string, payload *ArbitrationDecisionPayload) (NodeOutcome, error) {
	st.stripRepairHints = false
	pauseRec, ckptErr := st.saveCheckpoint(ctx, pauseCheckpointDiary(st.lastDiary, nil, reason))
	if ckptErr != nil {
		outcome, failErr := failedOutcome(ckptErr)
		return outcome, failErr
	}
	if payload != nil {
		payload.CheckpointSeq = pauseRec.Seq
		payload.FinalSHA = pauseRec.FinalSHA
		payload.HasArtifacts = pauseRec.ArtifactsSnapshot != nil
		if pauseRec.ArtifactsSnapshot != nil {
			payload.ArtifactsSHA256 = pauseRec.ArtifactsSnapshot.SHA256
		}
	}
	return NodeOutcome{
		Status:              StatusWaitingHuman,
		PauseReason:         reason,
		ArbitrationDecision: payload,
	}, nil
}

func (r *WorkerRunner) runNegotiationRework(ctx context.Context, st *runState) (NodeOutcome, loopAction, error) {
	st.refreshBoard()
	var waitingHuman *session.PhaseOutcome
	directPass, negotiatedRework, negErr := runQCNegotiationLoop(ctx, qcNegotiationLoopConfig{
		Ledger:       st.qcLedger,
		Conversation: st.boardConversation,
		MaxRounds:    st.req.Worker.QC.MaxQCNegotiationRounds,
		QCReprosRoot: st.qcReprosPromptRoot(),
		WorkTurn: func(turnCtx context.Context, pendingIDs []string, round int, prompt string) (session.NegotiationResult, error) {
			res, turnErr := r.runGuardedWorkNegotiationTurn(turnCtx, st, pendingIDs, round, prompt)
			if turnErr == nil && res.Outcome.Status == session.OutcomeWaitingHuman {
				waiting := res.Outcome
				waitingHuman = &waiting
			}
			return res, turnErr
		},
		QCTurn: func(turnCtx context.Context, disputedIDs []string, round int, prompt string) (session.NegotiationResult, error) {
			return r.runQCNegotiationAttempt(turnCtx, qcNegotiationParams{
				Req:              st.req,
				Sandbox:          st.cfg.qcSandbox,
				Harness:          st.lastQCHarness,
				Platform:         st.qcPlatform,
				BaseSession:      st.lastQCBase,
				SessionID:        st.lastQCSessionID,
				Prompt:           prompt,
				Ledger:           st.qcLedger,
				DisputedIDs:      disputedIDs,
				NegotiationRound: round,
				QCRound:          st.qcRound,
				WorkspaceDir:     st.qcWorkspaceDir,
				ImportsDir:       st.qcImportsDir,
				ArtifactsDir:     st.qcArtifactsDir,
				ToolsDir:         st.roots.qcToolsDir,
				SessionStoreDir:  st.roots.qcStoreDir,
				ToolIPCDir:       st.roots.qcToolIPCDir,
				QCReprosDir:      st.roots.qcReprosDir,
				DualRoot:         st.usesDualRootNodeContainer(),
				HostQC:           st.hostQC,
				RetryPolicy:      st.lastQCRetry,
				HostOS:           st.cfg.hostOS,
			})
		},
		Persist: func(persistCtx context.Context) error {
			return r.persistQCLedger(persistCtx, st.req.Epoch, st.qcLedger)
		},
	})
	if negErr != nil {
		outcome, failErr := failedOutcome(negErr)
		if errors.Is(negErr, errQCNegotiationExhausted) {
			return outcome, loopReturn, nil
		}
		return outcome, loopReturn, failErr
	}
	if waitingHuman != nil {
		return r.pauseNegotiationForHuman(ctx, st, waitingHuman)
	}
	if directPass {
		return NodeOutcome{}, loopNext, nil
	}
	st.stripRepairHints = false
	st.reworkPrompt = negotiatedRework
	return NodeOutcome{}, loopContinue, nil
}

func (r *WorkerRunner) runGuardedWorkNegotiationTurn(
	ctx context.Context,
	st *runState,
	pendingIDs []string,
	round int,
	prompt string,
) (session.NegotiationResult, error) {
	reprosGuard, guardErr := captureQCReprosGuard(st.roots.qcReprosDir, "work negotiation")
	if guardErr != nil {
		return session.NegotiationResult{}, guardErr
	}
	res, turnErr := r.runWorkNegotiationAttempt(ctx, workNegotiationParams{
		Req:              st.req,
		Sandbox:          st.cfg.workSandbox,
		Harness:          st.cfg.workHarness,
		MountLayout:      st.workLayout,
		Platform:         st.workPlatform,
		BaseSession:      st.lastWorkBase,
		SessionID:        st.lastWorkSessionID,
		Prompt:           prompt,
		Ledger:           st.qcLedger,
		PendingIssueIDs:  pendingIDs,
		NegotiationRound: round,
		RetryPolicy:      st.cfg.workRetry,
	})
	if turnErr == nil {
		if tamperErr := reprosGuard.verify(); tamperErr != nil {
			return res, tamperErr
		}
	}
	return res, turnErr
}

func (r *WorkerRunner) pauseNegotiationForHuman(ctx context.Context, st *runState, waiting *session.PhaseOutcome) (NodeOutcome, loopAction, error) {
	pauseDiary := pauseCheckpointDiary(st.lastDiary, waiting.DecisionRequest, waiting.PauseReason)
	if _, ckptErr := st.saveCheckpoint(ctx, pauseDiary); ckptErr != nil {
		outcome, failErr := failedOutcome(ckptErr)
		return outcome, loopReturn, failErr
	}
	if err := r.persistQCLedger(ctx, st.req.Epoch, st.qcLedger); err != nil {
		outcome, failErr := failedOutcome(err)
		return outcome, loopReturn, failErr
	}
	return NodeOutcome{
		Status:          StatusWaitingHuman,
		DecisionRequest: waiting.DecisionRequest,
		PauseReason:     waiting.PauseReason,
	}, loopReturn, nil
}

func (r *WorkerRunner) exhaustQC(ctx context.Context, st *runState, qcRes session.QCResult) (NodeOutcome, loopAction, error) {
	if fb, found := findFallback(st.req.Worker.Fallbacks, "qc_exhausted", ""); found {
		fbArts, pubErr := r.publishFallbackArtifacts(ctx, st.artSvc, st.req.RunID, st.roots.artifactsDir, st.req.Worker.Artifacts, fb.Artifacts)
		if pubErr != nil {
			outcome, failErr := failedOutcome(pubErr)
			return outcome, loopReturn, failErr
		}
		return NodeOutcome{
			Status:            StatusFallbackTriggered,
			FallbackName:      fb.Name,
			FallbackTarget:    fb.Target,
			FallbackReason:    "qc_exhausted",
			FallbackArtifacts: fbArts,
		}, loopReturn, nil
	}
	return NodeOutcome{
		Status:        StatusFailed,
		FailureReason: fmt.Sprintf("qc exhausted after %d rounds: %s", st.qcRound, qcRes.Verdict.Summary),
	}, loopReturn, nil
}
