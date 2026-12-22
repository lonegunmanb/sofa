package runner_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
)

var (
	pytestIssueIDPattern       = regexp.MustCompile(`QC-[0-9]{3}`)
	pytestQCIssuesFencePattern = regexp.MustCompile(`(?s)<untrusted_qc_issues>(.*?)</untrusted_qc_issues>`)
)

// downgradeAllTriageServer returns an OpenAI-compatible endpoint that answers every
// revise-triage request by downgrading all issue IDs mentioned in the prompt.
func downgradeAllTriageServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		calls.Add(1)
		seen := make(map[string]struct{})
		var ids []string
		decodedBody := strings.NewReplacer(`\u003c`, "<", `\u003e`, ">").Replace(string(body))
		issuesBody := decodedBody
		if match := pytestQCIssuesFencePattern.FindStringSubmatch(decodedBody); match != nil {
			issuesBody = match[1]
		}
		for _, id := range pytestIssueIDPattern.FindAllString(issuesBody, -1) {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		type decision struct {
			IssueID   string `json:"issue_id"`
			Decision  string `json:"decision"`
			Rationale string `json:"rationale"`
		}
		decisions := make([]decision, 0, len(ids))
		for _, id := range ids {
			decisions = append(decisions, decision{
				IssueID:   id,
				Decision:  "downgrade_to_nit",
				Rationale: "pedantic nit",
			})
		}
		contentRaw, marshalErr := json.Marshal(map[string]any{"decisions": decisions})
		require.NoError(t, marshalErr)
		resp := map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{"content": string(contentRaw)},
			}},
		}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(resp))
	}))
	t.Cleanup(server.Close)
	return server
}

func configurePedanticWorker(t *testing.T, req runner.NodeExecutionRequest, endpoint string, threshold int, thresholdSet bool) runner.NodeExecutionRequest {
	t.Helper()
	triage := workerspec.DefaultQCReviseTriageSpec()
	if thresholdSet {
		triage.MaxConsecutivePedanticRounds = threshold
		triage.MaxConsecutivePedanticRoundsSet = true
	} else if threshold != 0 {
		triage.MaxConsecutivePedanticRounds = threshold
	}
	req.Worker.QC = &workerspec.QCConfig{
		Criteria:               cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
		Harness:                baseHarnessRef("antigravity"),
		MaxQCRounds:            4,
		MaxQCNegotiationRounds: 2,
		ReviseTriage:           triage,
	}
	providers := make(map[string]provider.Config, len(req.ModelProviders))
	for name, cfg := range req.ModelProviders {
		cloned := cfg.Clone()
		if name == "model_provider.openai" {
			cloned.Endpoint = endpoint
		}
		providers[name] = cloned
	}
	req.ModelProviders = providers
	return req
}

func runPedanticExecutorPredecessor(
	t *testing.T,
	runID, nodeAddr string,
	threshold int,
	thresholdSet bool,
	triageCalls *atomic.Int32,
	endpoint string,
) nibworker.Checkpoint {
	t.Helper()
	issues := []session.QCIssueInput{
		{Code: "nit_one", Message: "first blocker"},
		{Code: "nit_two", Message: "second blocker"},
	}
	req := configurePedanticWorker(t, newSofaExecWorkerRequest(t, runID, nodeAddr), endpoint, threshold, thresholdSet)
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			workCompleteOpener(t, "work-pred"),
			qcOpenReviseOpener(t, "qc-pred", issues),
		},
	}
	rig := newSofaExecRig(t, launcher)
	task := newSofaExecWorkerTask(t, req, "task-pred", 1, 1, "lease-a1")

	outcome, err := rig.executor.Execute(context.Background(), task, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.NoError(t, nibworker.ValidateOutcome(outcome))
	assert.Equal(t, []string{"work", "qc"}, launchPhases(launcher))

	saved := rig.checkpoints.snapshot()
	require.NotEmpty(t, saved)
	finalItem := saved[len(saved)-1]
	return finalItem
}

func workProgressCheckpointOpener(t *testing.T, id string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	t.Helper()
	return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{id: id, cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				invokeToolMustOK(t, cfg, session.ToolSofaCheckpoint, map[string]any{
					"completed":  []string{"progress checkpoint"},
					"next_steps": []string{"continue work"},
				})
				invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "work complete"})
				return harnessruntime.TurnSummary{FinalContent: "done"}, nil
			}}, nil
		}}
	}
}

func qcCleanPassOpener(t *testing.T, id string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	t.Helper()
	return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{id: id, cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "clean"})
				return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
			}}, nil
		}}
	}
}

func seedReplacementFromCheckpoint(
	t *testing.T,
	rig *sofaExecRig,
	req runner.NodeExecutionRequest,
	taskID string,
	record []byte,
) nibworker.AssignedTask {
	t.Helper()
	finalData := record
	recordDigest := sha256SumHex(finalData)
	stored := sofaExecDecodeRecord(t, finalData)
	sofaExecSeedBranch(rig.fakeGit, stored.Branch, stored.FinalSHA)
	_, err := rig.artifacts.inner.Put(context.Background(), "recovered-checkpoint", strings.NewReader(string(finalData)), "")
	require.NoError(t, err)
	task := newSofaExecWorkerTask(t, req, taskID, 1, 2, "lease-a2")
	task.CheckpointSeq = stored.Seq
	task.CheckpointBlobKey = "recovered-checkpoint"
	task.CheckpointDigest = recordDigest
	return task
}

func sha256SumHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestIssue136_CleanQCPassPersistsStreakResetAcrossSameEpochRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	issues := []session.QCIssueInput{
		{Code: "nit_one", Message: "first blocker"},
		{Code: "nit_two", Message: "second blocker"},
	}
	var calls atomic.Int32
	server := downgradeAllTriageServer(t, &calls)

	firstReq := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-clean-reset", "worker.recovery"), server.URL, 0, false)
	firstLauncher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-1"),
		qcOpenReviseOpener(t, "qc-1", issues),
	}}
	firstRig := newSofaExecRig(t, firstLauncher)
	firstTask := newSofaExecWorkerTask(t, firstReq, "task-1", 1, 1, "lease-a1")
	outcome, err := firstRig.executor.Execute(ctx, firstTask, firstRig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	firstSaved := firstRig.checkpoints.snapshot()
	require.NotEmpty(t, firstSaved)
	firstCheckpoint := firstSaved[len(firstSaved)-1].Data
	firstRecord := sofaExecDecodeRecord(t, firstCheckpoint)
	require.Equal(t, 1, firstRecord.ConsecutivePedanticRounds)
	require.False(t, firstRecord.QCCircuitBroken)

	cleanReq := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-clean-reset", "worker.recovery"), server.URL, 0, false)
	cleanLauncher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-2"),
		qcCleanPassOpener(t, "qc-2"),
	}}
	cleanRig := newSofaExecRig(t, cleanLauncher)
	cleanTask := seedReplacementFromCheckpoint(t, cleanRig, cleanReq, "task-2", firstCheckpoint)
	outcome, err = cleanRig.executor.Execute(ctx, cleanTask, cleanRig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	assert.Equal(t, []string{"work", "qc"}, launchPhases(cleanLauncher))
	cleanSaved := cleanRig.checkpoints.snapshot()
	require.NotEmpty(t, cleanSaved)
	cleanCheckpoint := cleanSaved[len(cleanSaved)-1].Data
	cleanRecord := sofaExecDecodeRecord(t, cleanCheckpoint)
	require.Equal(t, 0, cleanRecord.ConsecutivePedanticRounds, "clean pass must persist the reset streak")
	require.False(t, cleanRecord.QCCircuitBroken)
	assert.Equal(t, int32(1), calls.Load())

	thirdReq := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-clean-reset", "worker.recovery"), server.URL, 0, false)
	thirdLauncher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-3"),
		qcOpenReviseOpener(t, "qc-3", issues),
	}}
	thirdRig := newSofaExecRig(t, thirdLauncher)
	thirdTask := seedReplacementFromCheckpoint(t, thirdRig, thirdReq, "task-3", cleanCheckpoint)
	outcome, err = thirdRig.executor.Execute(ctx, thirdTask, thirdRig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	assert.Equal(t, int32(2), calls.Load())
	thirdSaved := thirdRig.checkpoints.snapshot()
	require.NotEmpty(t, thirdSaved)
	thirdRecord := sofaExecDecodeRecord(t, thirdSaved[len(thirdSaved)-1].Data)
	assert.Equal(t, 1, thirdRecord.ConsecutivePedanticRounds)
	assert.False(t, thirdRecord.QCCircuitBroken, "nonconsecutive all-pedantic rounds must not trip default threshold 2")
}

func TestIssue136_BreakerTripCheckpointPersistsBeforeQCJudgement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	issues := []session.QCIssueInput{
		{Code: "nit_one", Message: "first blocker"},
		{Code: "nit_two", Message: "second blocker"},
	}
	var calls atomic.Int32
	server := downgradeAllTriageServer(t, &calls)
	req := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-trip-durable", "worker.recovery"), server.URL, 1, true)
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workProgressCheckpointOpener(t, "work-pred"),
		qcOpenReviseOpener(t, "qc-pred", issues),
	}}
	rig := newSofaExecRig(t, launcher)
	rig.checkpoints.failOnSave = 3
	task := newSofaExecWorkerTask(t, req, "task-pred", 1, 1, "lease-a1")

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.Error(t, err)
	require.Equal(t, model.TaskStatusFailed, outcome.Status)
	saved := rig.checkpoints.snapshot()
	require.Len(t, saved, 2, "progress and breaker-trip checkpoints must be accepted before final publication fails")
	progressRecord := sofaExecDecodeRecord(t, saved[0].Data)
	assert.Equal(t, 0, progressRecord.ConsecutivePedanticRounds)
	assert.False(t, progressRecord.QCCircuitBroken)
	tripRecord := sofaExecDecodeRecord(t, saved[1].Data)
	assert.Equal(t, 1, tripRecord.ConsecutivePedanticRounds)
	assert.True(t, tripRecord.QCCircuitBroken)
	assert.Equal(t, int32(1), calls.Load())
	var sawVerdict bool
	for _, event := range rig.events.snapshot() {
		if strings.Contains(string(event.Payload), "qc_verdict_summary") {
			sawVerdict = true
		}
	}
	assert.True(t, sawVerdict, "breaker trip verdict is emitted only after the trip checkpoint is accepted")

	replReq := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-trip-durable", "worker.recovery"), server.URL, 1, true)
	replLauncher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-repl"),
	}}
	replRig := newSofaExecRig(t, replLauncher)
	replTask := seedReplacementFromCheckpoint(t, replRig, replReq, "task-repl", saved[len(saved)-1].Data)
	outcome, err = replRig.executor.Execute(ctx, replTask, replRig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.NoError(t, nibworker.ValidateOutcome(outcome))
	assert.Equal(t, []string{"work"}, launchPhases(replLauncher), "tripped breaker must skip launching QC")
	assert.Equal(t, int32(1), calls.Load(), "tripped breaker must skip triage on replacement")
	replSaved := replRig.checkpoints.snapshot()
	require.NotEmpty(t, replSaved)
	replFinal := sofaExecDecodeRecord(t, replSaved[len(replSaved)-1].Data)
	assert.Equal(t, 1, replFinal.ConsecutivePedanticRounds)
	assert.True(t, replFinal.QCCircuitBroken)
}

func TestIssue136_BreakerTripCheckpointFailureDoesNotEmitQCJudgement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	issues := []session.QCIssueInput{
		{Code: "nit_one", Message: "first blocker"},
		{Code: "nit_two", Message: "second blocker"},
	}
	var calls atomic.Int32
	server := downgradeAllTriageServer(t, &calls)
	req := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-trip-save-fails", "worker.recovery"), server.URL, 1, true)
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workProgressCheckpointOpener(t, "work-pred"),
		qcOpenReviseOpener(t, "qc-pred", issues),
	}}
	rig := newSofaExecRig(t, launcher)
	rig.checkpoints.failOnSave = 2
	task := newSofaExecWorkerTask(t, req, "task-pred", 1, 1, "lease-a1")

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.Error(t, err)
	require.Equal(t, model.TaskStatusFailed, outcome.Status)
	saved := rig.checkpoints.snapshot()
	require.Len(t, saved, 1, "only the earlier progress checkpoint is committed when trip publication fails")
	assert.Equal(t, int32(1), calls.Load())
	for _, event := range rig.events.snapshot() {
		assert.NotContains(t, string(event.Payload), "qc_verdict_summary", "trip verdict must not be emitted before durable acceptance")
	}
}

func TestIssue136_SameEpochRecoveryPreservesPedanticCircuitAcrossCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	issues := []session.QCIssueInput{
		{Code: "nit_one", Message: "first blocker"},
		{Code: "nit_two", Message: "second blocker"},
	}

	t.Run("default threshold accumulates streak and trips on replacement", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		server := downgradeAllTriageServer(t, &calls)
		predCheckpoint := runPedanticExecutorPredecessor(t, "run-qc-recovery-default", "worker.recovery", 0, false, &calls, server.URL)
		predRecord := sofaExecDecodeRecord(t, predCheckpoint.Data)
		require.Equal(t, 1, predRecord.ConsecutivePedanticRounds)
		require.False(t, predRecord.QCCircuitBroken)

		replReq := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-recovery-default", "worker.recovery"), server.URL, 0, false)
		replLauncher := &scriptedSessionLauncher{
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				workCompleteOpener(t, "work-repl"),
				qcOpenReviseOpener(t, "qc-repl", issues),
			},
		}
		replRig := newSofaExecRig(t, replLauncher)
		task := seedReplacementFromCheckpoint(t, replRig, replReq, "task-repl", predCheckpoint.Data)

		outcome, err := replRig.executor.Execute(ctx, task, replRig.runtime)
		require.NoError(t, err)
		require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
		require.NoError(t, nibworker.ValidateOutcome(outcome))
		assert.Equal(t, []string{"work", "qc"}, launchPhases(replLauncher))
		assert.Equal(t, int32(2), calls.Load(), "replacement must run triage again after restoring streak")

		saved := replRig.checkpoints.snapshot()
		require.NotEmpty(t, saved)
		finalRecord := sofaExecDecodeRecord(t, saved[len(saved)-1].Data)
		assert.Equal(t, 2, finalRecord.ConsecutivePedanticRounds)
		assert.True(t, finalRecord.QCCircuitBroken)
	})

	t.Run("threshold one breaker skips QC and triage on replacement", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		server := downgradeAllTriageServer(t, &calls)
		predCheckpoint := runPedanticExecutorPredecessor(t, "run-qc-recovery-trip", "worker.recovery", 1, true, &calls, server.URL)
		predRecord := sofaExecDecodeRecord(t, predCheckpoint.Data)
		require.Equal(t, 1, predRecord.ConsecutivePedanticRounds)
		require.True(t, predRecord.QCCircuitBroken)
		require.Equal(t, int32(1), calls.Load())

		replReq := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-recovery-trip", "worker.recovery"), server.URL, 1, true)
		replLauncher := &scriptedSessionLauncher{
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				workCompleteOpener(t, "work-repl"),
			},
		}
		replRig := newSofaExecRig(t, replLauncher)
		task := seedReplacementFromCheckpoint(t, replRig, replReq, "task-repl", predCheckpoint.Data)

		outcome, err := replRig.executor.Execute(ctx, task, replRig.runtime)
		require.NoError(t, err)
		require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
		require.NoError(t, nibworker.ValidateOutcome(outcome))
		assert.Equal(t, []string{"work"}, launchPhases(replLauncher), "tripped breaker must skip launching QC")
		assert.Equal(t, int32(1), calls.Load(), "tripped breaker must skip triage on replacement")

		saved := replRig.checkpoints.snapshot()
		require.NotEmpty(t, saved)
		finalRecord := sofaExecDecodeRecord(t, saved[len(saved)-1].Data)
		assert.Equal(t, 1, finalRecord.ConsecutivePedanticRounds)
		assert.True(t, finalRecord.QCCircuitBroken)
	})

	t.Run("cross epoch record does not carry breaker state", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		server := downgradeAllTriageServer(t, &calls)
		predCheckpoint := runPedanticExecutorPredecessor(t, "run-qc-recovery-cross", "worker.recovery", 0, false, &calls, server.URL)
		predRecord := sofaExecDecodeRecord(t, predCheckpoint.Data)
		require.Equal(t, 1, predRecord.ConsecutivePedanticRounds)
		require.False(t, predRecord.QCCircuitBroken)

		replReq := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-recovery-cross", "worker.recovery"), server.URL, 0, false)
		replReq.Epoch = 2
		replLauncher := &scriptedSessionLauncher{
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				workCompleteOpener(t, "work-repl"),
				qcOpenReviseOpener(t, "qc-repl", issues),
			},
		}
		replRig := newSofaExecRig(t, replLauncher)
		task := seedReplacementFromCheckpoint(t, replRig, replReq, "task-repl", predCheckpoint.Data)

		outcome, err := replRig.executor.Execute(ctx, task, replRig.runtime)
		require.NoError(t, err)
		require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
		require.NoError(t, nibworker.ValidateOutcome(outcome))
		assert.Equal(t, []string{"work", "qc"}, launchPhases(replLauncher))
		assert.Equal(t, int32(2), calls.Load())

		saved := replRig.checkpoints.snapshot()
		require.NotEmpty(t, saved)
		finalRecord := sofaExecDecodeRecord(t, saved[len(saved)-1].Data)
		assert.Equal(t, 1, finalRecord.ConsecutivePedanticRounds, "cross-epoch recovery must restart the streak at 1")
		assert.False(t, finalRecord.QCCircuitBroken)
	})
}

func TestIssue136_SubThresholdPedanticStreakCheckpointPersistsBeforeQCJudgement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	issues := []session.QCIssueInput{
		{Code: "nit_one", Message: "first blocker"},
		{Code: "nit_two", Message: "second blocker"},
	}
	var calls atomic.Int32
	server := downgradeAllTriageServer(t, &calls)
	req := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-subthreshold-durable", "worker.recovery"), server.URL, 0, false)
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workProgressCheckpointOpener(t, "work-first"),
		qcOpenReviseOpener(t, "qc-first", issues),
	}}
	rig := newSofaExecRig(t, launcher)
	rig.checkpoints.failOnSave = 3
	task := newSofaExecWorkerTask(t, req, "task-first", 1, 1, "lease-a1")

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.Error(t, err)
	require.Equal(t, model.TaskStatusFailed, outcome.Status)
	saved := rig.checkpoints.snapshot()
	require.Len(t, saved, 2, "progress and sub-threshold streak checkpoints must be accepted before final publication fails")
	streakRecord := sofaExecDecodeRecord(t, saved[1].Data)
	assert.Equal(t, 1, streakRecord.ConsecutivePedanticRounds, "sub-threshold streak increment must be durable before verdict emission")
	assert.False(t, streakRecord.QCCircuitBroken)
	assert.Equal(t, int32(1), calls.Load())
	var sawVerdict bool
	for _, event := range rig.events.snapshot() {
		if strings.Contains(string(event.Payload), "qc_verdict_summary") {
			sawVerdict = true
		}
	}
	assert.True(t, sawVerdict, "first all-pedantic verdict must be emitted only after the streak checkpoint is accepted")

	replReq := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-subthreshold-durable", "worker.recovery"), server.URL, 0, false)
	replLauncher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-repl"),
		qcOpenReviseOpener(t, "qc-repl", issues),
	}}
	replRig := newSofaExecRig(t, replLauncher)
	replTask := seedReplacementFromCheckpoint(t, replRig, replReq, "task-repl", saved[len(saved)-1].Data)

	outcome, err = replRig.executor.Execute(ctx, replTask, replRig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.NoError(t, nibworker.ValidateOutcome(outcome))
	assert.Equal(t, []string{"work", "qc"}, launchPhases(replLauncher))
	assert.Equal(t, int32(2), calls.Load())
	replSaved := replRig.checkpoints.snapshot()
	require.NotEmpty(t, replSaved)
	replFinal := sofaExecDecodeRecord(t, replSaved[len(replSaved)-1].Data)
	assert.Equal(t, 2, replFinal.ConsecutivePedanticRounds, "replacement must count the durable first pedantic round")
	assert.True(t, replFinal.QCCircuitBroken, "replacement reaching threshold 2 must trip the breaker")
	var replVerdictPayload string
	for _, event := range replRig.events.snapshot() {
		if strings.Contains(string(event.Payload), "qc_verdict_summary") {
			replVerdictPayload = string(event.Payload)
		}
	}
	assert.Contains(t, replVerdictPayload, "QC circuit breaker tripped after 2 consecutive all-pedantic rounds",
		"threshold-reaching verdict must explain the breaker trip")
}

func TestIssue136_CleanPassResetCheckpointPersistsBeforeQCJudgement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	issues := []session.QCIssueInput{
		{Code: "nit_one", Message: "first blocker"},
		{Code: "nit_two", Message: "second blocker"},
	}
	var calls atomic.Int32
	server := downgradeAllTriageServer(t, &calls)
	predCheckpoint := runPedanticExecutorPredecessor(t, "run-qc-clean-durable", "worker.recovery", 0, false, &calls, server.URL)
	predRecord := sofaExecDecodeRecord(t, predCheckpoint.Data)
	require.Equal(t, 1, predRecord.ConsecutivePedanticRounds)
	require.Equal(t, int32(1), calls.Load())

	cleanReq := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-clean-durable", "worker.recovery"), server.URL, 0, false)
	cleanLauncher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workProgressCheckpointOpener(t, "work-clean"),
		qcCleanPassOpener(t, "qc-clean"),
	}}
	cleanRig := newSofaExecRig(t, cleanLauncher)
	cleanRig.checkpoints.failOnSave = 3
	cleanTask := seedReplacementFromCheckpoint(t, cleanRig, cleanReq, "task-clean", predCheckpoint.Data)

	outcome, err := cleanRig.executor.Execute(ctx, cleanTask, cleanRig.runtime)
	require.Error(t, err)
	require.Equal(t, model.TaskStatusFailed, outcome.Status)
	saved := cleanRig.checkpoints.snapshot()
	require.Len(t, saved, 2, "progress and streak-reset checkpoints must be accepted before final publication fails")
	resetRecord := sofaExecDecodeRecord(t, saved[1].Data)
	assert.Equal(t, 0, resetRecord.ConsecutivePedanticRounds, "clean pass reset must be durable before clean verdict emission")
	assert.False(t, resetRecord.QCCircuitBroken)
	assert.Equal(t, int32(1), calls.Load(), "clean pass must not invoke revise triage")
	var sawVerdict bool
	for _, event := range cleanRig.events.snapshot() {
		if strings.Contains(string(event.Payload), "qc_verdict_summary") {
			sawVerdict = true
		}
	}
	assert.True(t, sawVerdict, "clean verdict must be emitted only after the reset checkpoint is accepted")

	thirdReq := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-clean-durable", "worker.recovery"), server.URL, 0, false)
	thirdLauncher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-third"),
		qcOpenReviseOpener(t, "qc-third", issues),
	}}
	thirdRig := newSofaExecRig(t, thirdLauncher)
	thirdTask := seedReplacementFromCheckpoint(t, thirdRig, thirdReq, "task-third", saved[len(saved)-1].Data)

	outcome, err = thirdRig.executor.Execute(ctx, thirdTask, thirdRig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.NoError(t, nibworker.ValidateOutcome(outcome))
	assert.Equal(t, []string{"work", "qc"}, launchPhases(thirdLauncher))
	assert.Equal(t, int32(2), calls.Load())
	thirdSaved := thirdRig.checkpoints.snapshot()
	require.NotEmpty(t, thirdSaved)
	thirdFinal := sofaExecDecodeRecord(t, thirdSaved[len(thirdSaved)-1].Data)
	assert.Equal(t, 1, thirdFinal.ConsecutivePedanticRounds, "replacement seeded from clean reset must restart the streak at 1")
	assert.False(t, thirdFinal.QCCircuitBroken, "a cleanly reset streak must not resurrect the previous breaker state")
}

func TestIssue136_StreakResetCheckpointFailureDoesNotEmitCleanQCJudgement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var calls atomic.Int32
	server := downgradeAllTriageServer(t, &calls)
	predCheckpoint := runPedanticExecutorPredecessor(t, "run-qc-clean-reset-fail", "worker.recovery", 0, false, &calls, server.URL)

	req := configurePedanticWorker(t, newSofaExecWorkerRequest(t, "run-qc-clean-reset-fail", "worker.recovery"), server.URL, 0, false)
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workProgressCheckpointOpener(t, "work-clean"),
		qcCleanPassOpener(t, "qc-clean"),
	}}
	rig := newSofaExecRig(t, launcher)
	rig.checkpoints.failOnSave = 2
	task := seedReplacementFromCheckpoint(t, rig, req, "task-clean", predCheckpoint.Data)

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.Error(t, err)
	require.Equal(t, model.TaskStatusFailed, outcome.Status)
	require.Len(t, rig.checkpoints.snapshot(), 1, "failed reset checkpoint must not be accepted")
	for _, event := range rig.events.snapshot() {
		assert.NotContains(t, string(event.Payload), "qc_verdict_summary", "clean verdict must not be emitted when the reset checkpoint fails")
	}
}
