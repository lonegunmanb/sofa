package node_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	nibnode "github.com/lonegunmanb/sofa/internal/legacy/node"
	nibdaemon "github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	lifecycleSHA1 = "1111111111111111111111111111111111111111"
	lifecycleSHA2 = "2222222222222222222222222222222222222222"
)

// lifecycleStateManager is the minimal Dapr actor StateManager a hook-free substrate needs.
type lifecycleStateManager struct {
	mu        sync.Mutex
	persisted map[string][]byte
	staged    map[string][]byte
}

func newLifecycleStateManager() *lifecycleStateManager {
	return &lifecycleStateManager{persisted: map[string][]byte{}, staged: map[string][]byte{}}
}

func (m *lifecycleStateManager) Add(_ context.Context, key string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.staged[key]; ok {
		return fmt.Errorf("duplicate staged key %q", key)
	}
	if _, ok := m.persisted[key]; ok {
		return fmt.Errorf("duplicate persisted key %q", key)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.staged[key] = raw
	return nil
}

func (m *lifecycleStateManager) Get(_ context.Context, key string, reply any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, ok := m.staged[key]
	if !ok {
		raw, ok = m.persisted[key]
	}
	if !ok {
		return fmt.Errorf("state %q not found", key)
	}
	return json.Unmarshal(raw, reply)
}

func (m *lifecycleStateManager) Set(_ context.Context, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged[key] = raw
	return nil
}

func (m *lifecycleStateManager) SetWithTTL(ctx context.Context, key string, value any, _ time.Duration) error {
	return m.Set(ctx, key, value)
}

func (m *lifecycleStateManager) Remove(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.staged, key)
	delete(m.persisted, key)
	return nil
}

func (m *lifecycleStateManager) Contains(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.staged[key]; ok {
		return true, nil
	}
	_, ok := m.persisted[key]
	return ok, nil
}

func (m *lifecycleStateManager) Save(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, v := range m.staged {
		m.persisted[k] = append([]byte(nil), v...)
	}
	m.staged = map[string][]byte{}
	return nil
}

func (m *lifecycleStateManager) Flush(context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = map[string][]byte{}
}

type lifecycleSlots struct{}

func (lifecycleSlots) ClaimSlot(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	return &registry.ClaimSlotResp{
		Granted:   true,
		LeaseID:   "lease-" + req.LeaseKey,
		LeaseKey:  req.LeaseKey,
		ProcessID: "proc-1",
		AppID:     "worker-1",
	}, nil
}

func (lifecycleSlots) ReleaseSlot(context.Context, *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return &registry.ReleaseSlotResp{Released: true}, nil
}

func (lifecycleSlots) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{}, nil
}

type lifecycleDispatcher struct{}

func (lifecycleDispatcher) StartNode(_ context.Context, _ string, req nibdaemon.StartNodeRequest) (nibdaemon.StartNodeResponse, error) {
	return nibdaemon.StartNodeResponse{Accepted: true, ProcessID: req.ProcessID}, nil
}

func (lifecycleDispatcher) AbortNode(context.Context, string, nibdaemon.AbortNodeRequest) (nibdaemon.AbortNodeResponse, error) {
	return nibdaemon.AbortNodeResponse{Aborted: true}, nil
}

func (lifecycleDispatcher) PauseNode(context.Context, string, nibdaemon.PauseNodeRequest) (nibdaemon.PauseNodeResponse, error) {
	return nibdaemon.PauseNodeResponse{Accepted: true}, nil
}

type lifecycleReminders struct{}

func (lifecycleReminders) RegisterSlotRetryReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (lifecycleReminders) UnregisterSlotRetryReminder(context.Context, string, string, string) error {
	return nil
}

// TestNodeActor_NoopHooksDomainAgnosticLifecycle proves the extracted substrate can run a complete
// node lifecycle without any sofa hooks or sofa domain implementation. The nil Option seams are the
// substrate's no-op defaults, so this is the exact path a non-Git host such as r42 takes.
func TestNodeActor_NoopHooksDomainAgnosticLifecycle(t *testing.T) {
	ctx := context.Background()
	const (
		runID    = "run-lifecycle"
		nodeAddr = "worker.plan"
	)

	actorID, err := nibnode.EncodeNodeActorID(runID, nodeAddr)
	require.NoError(t, err)
	sm := newLifecycleStateManager()
	actor := nibnode.NewNodeActor(nibnode.Options{
		Hooks:             nibnode.NoopNodeHooks{},
		Domain:            nibnode.NoopNodeDomain{},
		SlotManager:       lifecycleSlots{},
		WorkerDispatcher:  lifecycleDispatcher{},
		ReminderScheduler: lifecycleReminders{},
	})
	actor.SetID(actorID)
	actor.SetStateManager(sm)

	// Start: no slot/config/domain host wiring beyond the injected adapters.
	start, err := actor.StartOrResume(ctx, &nibnode.StartOrResumeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		RepoURL:     "r42://research",
		BasedSource: "collection",
		BaseSHA:     lifecycleSHA1,
		Worker:      json.RawMessage(`{"model":"gpt-5"}`),
	})
	require.NoError(t, err)
	require.Equal(t, nibnode.StatusRunning, start.Status)
	require.Equal(t, uint64(1), start.Epoch)

	// Checkpoint: begin and complete one diary checkpoint.
	diary := nibsession.DiaryInput{Completed: []string{"collected sources"}, NextSteps: []string{"synthesize"}}
	begin, err := actor.BeginCheckpoint(ctx, &nibnode.BeginCheckpointReq{
		Epoch:      start.Epoch,
		Branch:     "checkpoints/run-lifecycle/worker.plan/e1",
		InitialSHA: lifecycleSHA1,
		Diary:      diary,
	})
	require.NoError(t, err)
	require.Empty(t, begin.ErrorCode)
	completeCkpt, err := actor.CompleteCheckpoint(ctx, &nibnode.CompleteCheckpointReq{
		Epoch:    start.Epoch,
		Seq:      begin.Seq,
		FinalSHA: lifecycleSHA2,
	})
	require.NoError(t, err)
	require.True(t, completeCkpt.OK)
	checkpoints, err := actor.ListCheckpoints(ctx, &nibnode.ListCheckpointsReq{})
	require.NoError(t, err)
	require.Len(t, checkpoints.Records, 1)
	assert.Equal(t, nibcheckpoint.StatusComplete, checkpoints.Records[0].Status)
	assert.Equal(t, lifecycleSHA2, checkpoints.Records[0].FinalSHA)

	// RequestDecision: the agent asks a human and the node parks in WAITING_HUMAN.
	pauseOutcome, err := actor.ReportNodeOutcome(ctx, &nibdaemon.NodeOutcomeReport{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    start.Epoch,
		Outcome: nibexecutor.NodeOutcome{
			Status: nibexecutor.StatusWaitingHuman,
			DecisionRequest: &nibsession.DecisionRequest{
				Question:    "Publish the research brief?",
				Context:     "The brief cites every source.",
				Options:     []string{"approve", "revise"},
				Recommended: "approve",
				Category:    nibsession.DecisionCategoryArchitecture,
				Tags:        []string{"research", "publish"},
			},
		},
	})
	require.NoError(t, err)
	require.True(t, pauseOutcome.Accepted)
	require.Equal(t, nibnode.StatusWaitingHuman, pauseOutcome.Status)
	require.NotNil(t, pauseOutcome.DecisionCard)
	cardID := pauseOutcome.DecisionCard.CardID

	// SubmitDecision: answering the card auto-resumes into a fresh epoch.
	submitted, err := actor.SubmitDecision(ctx, &nibnode.SubmitDecisionReq{
		CardID:         cardID,
		SelectedOption: "approve",
		AnswerText:     "Approved for publication.",
	})
	require.NoError(t, err)
	require.True(t, submitted.Accepted)
	require.True(t, submitted.AutoResumed)
	require.Equal(t, nibnode.StatusRunning, submitted.Status)
	require.Greater(t, submitted.Epoch, start.Epoch)

	// DiaryMessage: a mid-flight operator message queues without disturbing the live epoch.
	interjection, err := actor.EnqueueInterjection(ctx, &nibnode.EnqueueInterjectionReq{
		Message: "Please include the executive summary.",
	})
	require.NoError(t, err)
	assert.NotEmpty(t, interjection.ID)
	assert.Equal(t, submitted.Epoch, interjection.Epoch)
	require.False(t, interjection.AutoResumed)

	// Pause then Resume: a forced pause advances the epoch and a resume re-dispatches.
	paused, err := actor.PauseNode(ctx, &nibnode.PauseNodeReq{Force: true, Reason: "operator pause"})
	require.NoError(t, err)
	require.Equal(t, nibnode.StatusPaused, paused.Status)
	require.True(t, paused.AbortedWorker)
	resumed, err := actor.StartOrResume(ctx, &nibnode.StartOrResumeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		RepoURL:     "r42://research",
		BasedSource: "collection",
		BaseSHA:     lifecycleSHA1,
		Worker:      json.RawMessage(`{"model":"gpt-5"}`),
		ForceResume: true,
	})
	require.NoError(t, err)
	require.Equal(t, nibnode.StatusRunning, resumed.Status)
	require.GreaterOrEqual(t, resumed.Epoch, paused.Epoch)

	// Complete: a terminal outcome closes the node without any Git publication hook.
	finished, err := actor.ReportNodeOutcome(ctx, &nibdaemon.NodeOutcomeReport{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    resumed.Epoch,
		LeaseID:  resumed.LeaseID,
		Outcome: nibexecutor.NodeOutcome{
			Status:     nibexecutor.StatusSucceeded,
			CommitSHA:  lifecycleSHA2,
			ResultJSON: json.RawMessage(`{"brief":"ok"}`),
		},
	})
	require.NoError(t, err)
	require.True(t, finished.Accepted)
	require.Equal(t, nibnode.StatusSucceeded, finished.Status)

	finalState, err := actor.GetState(ctx, &nibnode.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, nibnode.StatusSucceeded, finalState.Status)
	assert.NotEmpty(t, finalState.Conversation)
	assert.Len(t, finalState.Checkpoints, 1)
	assert.Equal(t, "lease-"+runID+"/"+nodeAddr+"/e1/c1", start.LeaseID)
}
