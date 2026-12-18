package run

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/legacy/node"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type nibTerminalTestClient struct {
	mu       sync.Mutex
	getFn    func(taskID string, generation uint64) (*task.GetTaskResp, error)
	submitFn func(spec model.TaskSpec, opts nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error)
	ackFn    func(task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error)
	submits  []nibclient.SubmitTaskOptions
	specs    []model.TaskSpec
	acks     []task.AckTaskTerminalReq
}

func (c *nibTerminalTestClient) SubmitTask(
	_ context.Context, spec model.TaskSpec, opts nibclient.SubmitTaskOptions,
) (*task.SubmitTaskResp, error) {
	c.mu.Lock()
	c.specs = append(c.specs, spec)
	c.submits = append(c.submits, opts)
	c.mu.Unlock()
	if c.submitFn != nil {
		return c.submitFn(spec, opts)
	}
	return &task.SubmitTaskResp{Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation}, nil
}

func (c *nibTerminalTestClient) GetTask(
	_ context.Context, taskID string, generation uint64,
) (*task.GetTaskResp, error) {
	if c.getFn != nil {
		return c.getFn(taskID, generation)
	}
	return &task.GetTaskResp{Found: false}, nil
}

func (c *nibTerminalTestClient) PauseTask(context.Context, task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true}, nil
}

func (c *nibTerminalTestClient) ResumeTask(context.Context, task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return &task.ResumeTaskResp{Accepted: true}, nil
}

func (c *nibTerminalTestClient) CancelTask(context.Context, task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{Accepted: true}, nil
}

func (c *nibTerminalTestClient) AckTaskTerminal(
	_ context.Context, req task.AckTaskTerminalReq,
) (*task.AckTaskTerminalResp, error) {
	c.mu.Lock()
	c.acks = append(c.acks, req)
	ackFn := c.ackFn
	c.mu.Unlock()
	if ackFn != nil {
		return ackFn(req)
	}
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (c *nibTerminalTestClient) snapshot() ([]model.TaskSpec, []nibclient.SubmitTaskOptions, []task.AckTaskTerminalReq) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]model.TaskSpec(nil), c.specs...),
		append([]nibclient.SubmitTaskOptions(nil), c.submits...),
		append([]task.AckTaskTerminalReq(nil), c.acks...)
}

type sequencePinner struct {
	sequence *[]string
	err      error
}

func (p *sequencePinner) PinArtifacts(context.Context, task.ArtifactPin) error {
	*p.sequence = append(*p.sequence, "pin")
	return p.err
}

func (p *sequencePinner) UnpinArtifacts(context.Context, string) error { return nil }

func TestNibTerminalAckThreeStepOrder(t *testing.T) {
	t.Parallel()
	var order []string
	adopter := &nibTerminalAdopter{
		pinner: &sequencePinner{sequence: &order},
		persist: func(context.Context, nibTerminalAdoption) error {
			order = append(order, "persist")
			return nil
		},
		ack: func(_ context.Context, _ string, _ uint64, _ time.Time) (*task.AckTaskTerminalResp, error) {
			order = append(order, "ack")
			return &task.AckTaskTerminalResp{Accepted: true}, nil
		},
	}
	err := adopter.Adopt(context.Background(), nibTerminalAdoption{
		RunID: "run-1", NodeAddr: "worker.w1", TaskID: "task-1", Generation: 1,
		ArtifactRefs: []model.ArtifactRef{{Name: "out", BlobKey: "blob-1"}}, PinRequired: true,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"pin", "persist", "ack"}, order,
		"ACK must strictly follow sofa-owned artifact pin and upper terminal persistence")

	var failedOrder []string
	failing := &nibTerminalAdopter{
		pinner: &sequencePinner{sequence: &failedOrder, err: errors.New("pin down")},
		persist: func(context.Context, nibTerminalAdoption) error {
			failedOrder = append(failedOrder, "persist")
			return nil
		},
		ack: func(_ context.Context, _ string, _ uint64, _ time.Time) (*task.AckTaskTerminalResp, error) {
			failedOrder = append(failedOrder, "ack")
			return &task.AckTaskTerminalResp{Accepted: true}, nil
		},
	}
	err = failing.Adopt(context.Background(), nibTerminalAdoption{
		RunID: "run-1", NodeAddr: "worker.w1", TaskID: "task-1", Generation: 1,
		ArtifactRefs: []model.ArtifactRef{{Name: "out", BlobKey: "blob-1"}}, PinRequired: true,
	})
	require.Error(t, err)
	assert.Equal(t, []string{"pin"}, failedOrder, "a failed pin must block both persistence and ACK")
}

func TestNibTerminalAckActorPersistsBeforeAck(t *testing.T) {
	t.Parallel()
	const runID = "run-ack-order"
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	issuedAt := now.Add(-time.Hour)
	taskID := nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 1)
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID: runID, Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
				Status: node.StatusRunning, CurrentEpoch: 1, TaskID: taskID, Generation: 1, IssuedAt: issuedAt,
			},
		},
	})
	client := &nibTerminalTestClient{
		getFn: func(string, uint64) (*task.GetTaskResp, error) {
			return &task.GetTaskResp{
				Found: true, Status: model.TaskStatusSucceeded,
				Terminal: &task.TerminalReceipt{
					TaskID: taskID, Generation: 1, Status: model.TaskStatusSucceeded,
					OutcomeDigest: "digest-1", FinishedAt: now,
					ArtifactRefs: []model.ArtifactRef{{Name: "out", BlobKey: "blob-1", Digest: "sha-1"}},
				},
			}, nil
		},
	}
	var order []string
	pinner := &sequencePinner{sequence: &order}
	opts := RunOptions{
		NibBridge:      NewNibTaskBridge(client, func() time.Time { return now }),
		Clock:          func() time.Time { return now },
		ArtifactPinner: pinner,
	}
	a := newProbeRunActor(t, runID, sm, opts)
	client.ackFn = func(task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
		order = append(order, "ack")
		cur, ok, err := a.loadStateLocked(context.Background())
		require.NoError(t, err)
		require.True(t, ok)
		rec := cur.Nodes["worker.w1"]
		require.True(t, rec.TerminalAckPending, "upper state must be persisted before ACK is sent")
		assert.Equal(t, node.StatusSucceeded, rec.Status)
		return &task.AckTaskTerminalResp{Accepted: true}, nil
	}
	check := nibTerminalCheck{canonAddr: "worker.w1", taskID: taskID, generation: 1, issuedAt: issuedAt}
	changed, err := a.reconcileNibTerminalCheck(context.Background(), a.nibBridge(), check)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, []string{"pin", "ack"}, order)
	cur, ok, err := a.loadStateLocked(context.Background())
	require.NoError(t, err)
	require.True(t, ok)
	rec := cur.Nodes["worker.w1"]
	assert.False(t, rec.TerminalAckPending)
	assert.Equal(t, uint64(1), rec.TerminalAdoptedGen)
	assert.Equal(t, "digest-1", rec.TerminalOutcomeDigest)
	assert.NotEmpty(t, rec.TerminalArtifactPin)
}

func TestNibTerminalAckSevenDayCutoff(t *testing.T) {
	t.Parallel()
	issuedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	horizon := nibResultHorizon()
	assert.Equal(t, task.UnackedTerminalRetention-2*task.MaxClockSkew, horizon)
	assert.False(t, nibResultUnknownAt(issuedAt, issuedAt.Add(horizon-time.Nanosecond)))
	assert.True(t, nibResultUnknownAt(issuedAt, issuedAt.Add(horizon)))

	expired := runNibMissingTaskCase(t, "run-cutoff-expired", issuedAt, issuedAt.Add(horizon))
	assert.True(t, expired.ResultUnknown)
	assert.Equal(t, node.StatusFailed, expired.Status)
	assert.True(t, strings.HasPrefix(expired.ErrorMessage, nibResultUnknownPrefix))

	inside := runNibMissingTaskCase(t, "run-cutoff-inside", issuedAt, issuedAt.Add(horizon-time.Second))
	assert.False(t, inside.ResultUnknown)
	assert.Equal(t, node.StatusPending, inside.Status)
	assert.False(t, inside.ReauthorizedAt.IsZero())
}

func runNibMissingTaskCase(t *testing.T, runID string, issuedAt, now time.Time) *nodeStateRecord {
	t.Helper()
	taskID := nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 1)
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID: runID, Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
				Status: node.StatusRunning, CurrentEpoch: 1, TaskID: taskID, Generation: 1, IssuedAt: issuedAt,
			},
		},
	})
	client := &nibTerminalTestClient{
		getFn: func(string, uint64) (*task.GetTaskResp, error) {
			return nil, &nibclient.APIError{StatusCode: 404, Code: "TASK_NOT_FOUND"}
		},
	}
	opts := RunOptions{
		NibBridge: NewNibTaskBridge(client, func() time.Time { return now }),
		Clock:     func() time.Time { return now },
	}
	a := newProbeRunActor(t, runID, sm, opts)
	check := nibTerminalCheck{canonAddr: "worker.w1", taskID: taskID, generation: 1, issuedAt: issuedAt}
	changed, err := a.reconcileNibTerminalCheck(context.Background(), a.nibBridge(), check)
	require.NoError(t, err)
	assert.True(t, changed)
	_, submits, _ := client.snapshot()
	assert.Empty(t, submits, "missing-task classification must not auto-submit")
	cur, ok, err := a.loadStateLocked(context.Background())
	require.NoError(t, err)
	require.True(t, ok)
	return cur.Nodes["worker.w1"]
}

func TestNibTerminalAckReauthorizeSubmitInsideWindow(t *testing.T) {
	t.Parallel()
	const runID = "run-reauthorize"
	issuedAt := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	now := issuedAt.Add(time.Hour)
	client := &nibTerminalTestClient{}
	bridge := NewNibTaskBridge(client, func() time.Time { return now })
	workerRaw, err := json.Marshal(workerspec.Config{UpstreamURL: "https://example.test/repo.git"})
	require.NoError(t, err)
	act := dispatchNodeAction{
		canonAddr: "worker.w1", taskID: nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 1),
		generation: 1, epoch: 1, reauthorize: true,
		req: &node.StartOrResumeReq{RunID: runID, NodeAddr: "worker.w1", Worker: workerRaw},
	}
	out := startNibTaskNode(context.Background(), bridge, act)
	require.NoError(t, out.err)
	require.NotNil(t, out.resp)
	_, submits, _ := client.snapshot()
	require.Len(t, submits, 1)
	assert.Equal(t, now, submits[0].IssuedAt)
	assert.Equal(t, now.Add(task.MaxSubmitLifetime), submits[0].SubmitDeadline)
}

func TestNibTerminalAckReworkGenerationIncrement(t *testing.T) {
	t.Parallel()
	const runID = "run-rework-gen"
	oldTaskID := nibTaskID(runID, "worker.impl", NibTaskRoleWorker, 2)
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID: runID, Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.impl": {
				Address: "worker.impl", CanonicalAddress: "worker.impl", Kind: "worker",
				Status: node.StatusSucceeded, CurrentEpoch: 1, TaskID: oldTaskID, Generation: 2,
				ControlVersion: 4, IssuedAt: time.Now().UTC(), TerminalAckPending: true,
				TerminalAdoptedGen: 2, TerminalOutcomeDigest: "old", ReauthorizedAt: time.Now().UTC(),
			},
		},
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{NibClient: &nibTerminalTestClient{}})
	changed := a.applyNibReworkAdvance(context.Background(), mergeReworkAdvanceAction{
		sourceCanon: "worker.impl", targetEpoch: 2, baseSHA: "new-base", basedSource: "refs/2",
	})
	require.True(t, changed)
	cur, ok, err := a.loadStateLocked(context.Background())
	require.NoError(t, err)
	require.True(t, ok)
	rec := cur.Nodes["worker.impl"]
	assert.Equal(t, uint64(3), rec.Generation, "rework must advance Generation by exactly one")
	assert.Empty(t, rec.TaskID)
	assert.NotEqual(t, oldTaskID, nibTaskID(runID, "worker.impl", NibTaskRoleWorker, rec.Generation))
	assert.Equal(t, node.StatusPending, rec.Status)
	assert.Equal(t, "new-base", rec.BaseSHA)
	assert.Equal(t, "refs/2", rec.BasedSource)
	assert.False(t, rec.TerminalAckPending)
	assert.Zero(t, rec.ControlVersion)
	assert.True(t, rec.IssuedAt.IsZero())
}

func TestNibTerminalAckDivergeCandidateIsolation(t *testing.T) {
	t.Parallel()
	srv := newNibBridgeTestServer(t)
	bridge := NewNibTaskBridge(nibclient.New(srv.server.URL, ""), nil)
	requests := []NibTaskRequest{
		{RunID: "run-diverge", NodeAddr: "worker.impl", CandidateID: "cand-a", Generation: 1,
			Payload: json.RawMessage(`{"candidate":"a"}`)},
		{RunID: "run-diverge", NodeAddr: "worker.impl", CandidateID: "cand-b", Generation: 1,
			Payload: json.RawMessage(`{"candidate":"b"}`)},
	}
	submissions, err := bridge.DispatchDivergeCandidates(context.Background(), requests)
	require.NoError(t, err)
	require.Len(t, submissions, 2)
	assert.NotEqual(t, submissions[0].Spec.Owner.SubID, submissions[1].Spec.Owner.SubID)
	assert.Contains(t, submissions[0].Spec.Owner.SubID, ":diverge:cand-a")
	assert.Contains(t, submissions[1].Spec.Owner.SubID, ":diverge:cand-b")
	assert.NotEqual(t, submissions[0].Spec.TaskID, submissions[1].Spec.TaskID)
	assert.Len(t, srv.snapshot(), 2, "each diverge candidate must submit an independent TaskSpec")

	duplicate := []NibTaskRequest{requests[0], requests[0]}
	_, err = bridge.DispatchDivergeCandidates(context.Background(), duplicate)
	require.Error(t, err)
}

func TestNibTerminalAckIgnoresStaleAcknowledgedReceipt(t *testing.T) {
	t.Parallel()
	const runID = "run-stale-ack"
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	taskID := nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 1)
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID: runID, Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
				Status: node.StatusRunning, CurrentEpoch: 1, TaskID: taskID, Generation: 1,
				IssuedAt: now.Add(-time.Hour), TerminalAdoptedGen: 1,
			},
		},
	})
	client := &nibTerminalTestClient{
		getFn: func(string, uint64) (*task.GetTaskResp, error) {
			return &task.GetTaskResp{
				Found: true, Status: model.TaskStatusSucceeded,
				Terminal: &task.TerminalReceipt{
					TaskID: taskID, Generation: 1, Status: model.TaskStatusSucceeded,
					ArtifactRefs: []model.ArtifactRef{{Name: "out", BlobKey: "blob-1"}},
				},
			}, nil
		},
	}
	var order []string
	opts := RunOptions{
		NibBridge:      NewNibTaskBridge(client, func() time.Time { return now }),
		Clock:          func() time.Time { return now },
		ArtifactPinner: &sequencePinner{sequence: &order},
	}
	a := newProbeRunActor(t, runID, sm, opts)
	check := nibTerminalCheck{canonAddr: "worker.w1", taskID: taskID, generation: 1, issuedAt: now.Add(-time.Hour)}
	changed, err := a.reconcileNibTerminalCheck(context.Background(), a.nibBridge(), check)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Empty(t, order, "an already acknowledged generation must not be pinned or re-ACKed")
	_, _, acks := client.snapshot()
	assert.Empty(t, acks)
}

func TestNibTerminalAckIgnoresSupersededGeneration(t *testing.T) {
	t.Parallel()
	const runID = "run-superseded-gen"
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	oldTaskID := nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 1)
	newTaskID := nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 2)
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID: runID, Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
				Status: node.StatusRunning, CurrentEpoch: 1, TaskID: newTaskID, Generation: 2,
				IssuedAt: now,
			},
		},
	})
	client := &nibTerminalTestClient{
		getFn: func(string, uint64) (*task.GetTaskResp, error) {
			return &task.GetTaskResp{
				Found: true, Status: model.TaskStatusSucceeded,
				Terminal: &task.TerminalReceipt{
					TaskID: oldTaskID, Generation: 1, Status: model.TaskStatusSucceeded,
				},
			}, nil
		},
	}
	a := newProbeRunActor(t, runID, sm, RunOptions{NibBridge: NewNibTaskBridge(client, func() time.Time { return now })})
	check := nibTerminalCheck{canonAddr: "worker.w1", taskID: oldTaskID, generation: 1, issuedAt: now}
	changed, err := a.reconcileNibTerminalCheck(context.Background(), a.nibBridge(), check)
	require.NoError(t, err)
	assert.False(t, changed, "a superseded generation's receipt must be ignored")
	cur, ok, loadErr := a.loadStateLocked(context.Background())
	require.NoError(t, loadErr)
	require.True(t, ok)
	assert.Equal(t, newTaskID, cur.Nodes["worker.w1"].TaskID)
	assert.Equal(t, node.StatusRunning, cur.Nodes["worker.w1"].Status)
}

func TestNibTerminalAckWakeAdvancesGeneration(t *testing.T) {
	t.Parallel()
	const runID = "run-wake-generation"
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	taskID := nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 1)
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID: runID, Status: RunStatusFailed,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
				Status: node.StatusFailed, CurrentEpoch: 2, TaskID: taskID, Generation: 1,
				IssuedAt: now, TerminalAdoptedGen: 1, TerminalOutcomeDigest: "old",
			},
		},
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{NibClient: &nibTerminalTestClient{}})
	require.NoError(t, a.advanceNibGenerationOnWake(context.Background(), "worker.w1", 2, node.StatusFailed))
	cur, ok, err := a.loadStateLocked(context.Background())
	require.NoError(t, err)
	require.True(t, ok)
	rec := cur.Nodes["worker.w1"]
	assert.Equal(t, uint64(2), rec.Generation)
	assert.Empty(t, rec.TaskID)
	assert.True(t, rec.IssuedAt.IsZero())
	assert.Zero(t, rec.TerminalAdoptedGen)
	assert.Empty(t, rec.TerminalOutcomeDigest)
	assert.Equal(t, node.StatusFailed, rec.Status)
}

func TestNibTerminalAckPRClosedReworkAdvancesGeneration(t *testing.T) {
	t.Parallel()
	const runID = "run-pr-closed-rework"
	taskID := nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 1)
	st := &persistedRunState{
		RunID: runID, Status: RunStatusWaitingHuman,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
				Status: node.StatusWaitingHuman, CurrentEpoch: 1, TaskID: taskID, Generation: 1,
				IssuedAt: time.Now().UTC(), TerminalAdoptedGen: 1,
			},
		},
	}
	rec := st.Nodes["worker.w1"]
	card := &node.DecisionCard{CardID: "card-1", Epoch: 1, TrapName: "pr:check"}
	step := &AfterStepRecord{Address: "worker.w1::after[pr]", Status: node.StatusWaitingHuman}
	applyPRClosedContinueRework(st, rec, card, step, "42", false)
	assert.Equal(t, uint64(2), rec.Generation)
	assert.Empty(t, rec.TaskID)
	assert.Zero(t, rec.TerminalAdoptedGen)
	assert.True(t, rec.IssuedAt.IsZero())
	assert.Equal(t, node.StatusPending, rec.Status)
}

func TestWorkPromotionDivergeSelectsBestCandidate(t *testing.T) {
	t.Parallel()
	results := []DivergeCandidateResult{
		{CandidateID: "cand-a", Generation: 1, Priority: 10, Status: model.TaskStatusSucceeded, CommitSHA: "sha-a"},
		{CandidateID: "cand-b", Generation: 1, Priority: 20, Status: model.TaskStatusSucceeded, CommitSHA: "sha-b"},
		{CandidateID: "cand-c", Generation: 2, Priority: 99, Status: model.TaskStatusFailed, CommitSHA: "sha-c"},
	}
	best, ok := SelectBestDivergeCandidate(results)
	require.True(t, ok)
	assert.Equal(t, "cand-b", best.CandidateID)
	st := &persistedRunState{
		RunID: "run-diverge-best",
		Nodes: map[string]*nodeStateRecord{
			"worker.impl": {CanonicalAddress: "worker.impl", Kind: "worker", RepoURL: "https://example.test/repo.git",
				WorkBranch: "sofa/work/run-diverge-best/worker.impl"},
		},
	}
	promo, ok := ApplyBestDivergePromotion(st, st.Nodes["worker.impl"], results)
	require.True(t, ok)
	assert.Equal(t, "sha-b", promo.DesiredSHA)
	key := workPromotionKey("https://example.test/repo.git", "sofa/work/run-diverge-best/worker.impl")
	assert.Equal(t, "sha-b", st.WorkPromotions[key].DesiredSHA)
}
