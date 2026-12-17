package merge_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

const (
	testRepo      = "https://example.com/org/repo.git"
	testRunID     = "run-1"
	testMergeNode = "merge.int"
	testSHA1      = "1111111111111111111111111111111111111111"
	testSHA2      = "2222222222222222222222222222222222222222"
)

var fixedNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type memoryStateManager struct {
	mu        sync.Mutex
	persisted map[string][]byte
	staged    map[string]stagedEntry
	saveCount int
}

type stagedEntry struct {
	remove bool
	data   []byte
}

func newMemoryStateManager() *memoryStateManager {
	return &memoryStateManager{persisted: make(map[string][]byte), staged: make(map[string]stagedEntry)}
}

func (m *memoryStateManager) Add(_ context.Context, stateName string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged[stateName] = stagedEntry{data: raw}
	return nil
}

func (m *memoryStateManager) Get(_ context.Context, stateName string, reply any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry, ok := m.staged[stateName]; ok {
		if entry.remove {
			return fmt.Errorf("state %q marked for removal", stateName)
		}
		return json.Unmarshal(entry.data, reply)
	}
	raw, ok := m.persisted[stateName]
	if !ok {
		return fmt.Errorf("state %q not found", stateName)
	}
	return json.Unmarshal(raw, reply)
}

func (m *memoryStateManager) Set(_ context.Context, stateName string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged[stateName] = stagedEntry{data: raw}
	return nil
}

func (m *memoryStateManager) SetWithTTL(ctx context.Context, stateName string, value any, _ time.Duration) error {
	return m.Set(ctx, stateName, value)
}

func (m *memoryStateManager) Remove(_ context.Context, stateName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged[stateName] = stagedEntry{remove: true}
	return nil
}

func (m *memoryStateManager) Contains(_ context.Context, stateName string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry, ok := m.staged[stateName]; ok {
		return !entry.remove, nil
	}
	_, ok := m.persisted[stateName]
	return ok, nil
}

func (m *memoryStateManager) Save(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, entry := range m.staged {
		if entry.remove {
			delete(m.persisted, k)
		} else {
			m.persisted[k] = append([]byte(nil), entry.data...)
		}
	}
	m.staged = make(map[string]stagedEntry)
	m.saveCount++
	return nil
}

func (m *memoryStateManager) Flush(_ context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = make(map[string]stagedEntry)
}

func (m *memoryStateManager) Keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.persisted))
	for k := range m.persisted {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (m *memoryStateManager) Raw(name string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, ok := m.persisted[name]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), raw...), true
}

func (m *memoryStateManager) SetRaw(name string, raw []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.persisted[name] = append([]byte(nil), raw...)
}

type fakeTaskClient struct {
	mu         sync.Mutex
	calls      []string
	submitted  []model.TaskSpec
	submitOpts []nibclient.SubmitTaskOptions
	submitFn   func(context.Context, model.TaskSpec, nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error)
	getReqs    []taskLookup
	getByIDFn  func(string, uint64) (*task.GetTaskResp, error)
	ackReqs    []task.AckTaskTerminalReq
	cancelReqs []task.CancelTaskReq
	lastSpec   model.TaskSpec
	getFn      func(model.TaskSpec) (*task.GetTaskResp, error)
	ackFn      func(task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error)
	cancelFn   func(task.CancelTaskReq) (*task.CancelTaskResp, error)
	onAck      func(task.AckTaskTerminalReq)
}

type taskLookup struct {
	TaskID     string
	Generation uint64
}

func (c *fakeTaskClient) SubmitTask(ctx context.Context, spec model.TaskSpec, opts nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	c.mu.Lock()
	c.calls = append(c.calls, "submit")
	c.submitted = append(c.submitted, spec)
	c.submitOpts = append(c.submitOpts, opts)
	c.lastSpec = spec
	fn := c.submitFn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, spec, opts)
	}
	return &task.SubmitTaskResp{Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation, Status: model.TaskStatusQueued}, nil
}

func (c *fakeTaskClient) GetTask(_ context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	c.mu.Lock()
	c.calls = append(c.calls, "get")
	c.getReqs = append(c.getReqs, taskLookup{TaskID: taskID, Generation: generation})
	byID, fn, spec := c.getByIDFn, c.getFn, c.lastSpec
	c.mu.Unlock()
	if byID != nil {
		return byID(taskID, generation)
	}
	if fn != nil {
		return fn(spec)
	}
	return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
}

func (c *fakeTaskClient) CancelTask(_ context.Context, req task.CancelTaskReq) (*task.CancelTaskResp, error) {
	c.mu.Lock()
	c.calls = append(c.calls, "cancel")
	c.cancelReqs = append(c.cancelReqs, req)
	fn := c.cancelFn
	c.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return &task.CancelTaskResp{Accepted: true}, nil
}

func (c *fakeTaskClient) AckTaskTerminal(_ context.Context, req task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	c.mu.Lock()
	c.calls = append(c.calls, "ack")
	c.ackReqs = append(c.ackReqs, req)
	fn, onAck := c.ackFn, c.onAck
	c.mu.Unlock()
	if onAck != nil {
		onAck(req)
	}
	if fn != nil {
		return fn(req)
	}
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (c *fakeTaskClient) counts(kind string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, call := range c.calls {
		if call == kind {
			n++
		}
	}
	return n
}

func (c *fakeTaskClient) callLog() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

func (c *fakeTaskClient) submittedSpecs() []model.TaskSpec {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]model.TaskSpec(nil), c.submitted...)
}

func (c *fakeTaskClient) lookups() []taskLookup {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]taskLookup(nil), c.getReqs...)
}

type recordingPinner struct {
	mu        sync.Mutex
	pins      []task.ArtifactPin
	attempts  int
	successes int
	err       error
}

func (p *recordingPinner) PinArtifacts(_ context.Context, pin task.ArtifactPin) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts++
	if p.err != nil {
		return p.err
	}
	p.pins = append(p.pins, pin)
	p.successes++
	return nil
}

func (p *recordingPinner) UnpinArtifacts(context.Context, string) error { return nil }

func (p *recordingPinner) stats() (attempts, successes int, pins []task.ArtifactPin) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.attempts, p.successes, append([]task.ArtifactPin(nil), p.pins...)
}

type fakeRunNotifier struct {
	mu      sync.Mutex
	ledger  []mergetypes.RegisterManagedBranchReq
	notices []mergetypes.MergeCandidateNotification
}

func (n *fakeRunNotifier) RegisterManagedBranch(_ context.Context, req mergetypes.RegisterManagedBranchReq) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ledger = append(n.ledger, req)
	return nil
}

func (n *fakeRunNotifier) OnMergeCandidateResult(_ context.Context, notice mergetypes.MergeCandidateNotification) (*mergetypes.MergeAckResult, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.notices = append(n.notices, notice)
	return &mergetypes.MergeAckResult{Accepted: true}, nil
}

func (n *fakeRunNotifier) noticeList() []mergetypes.MergeCandidateNotification {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]mergetypes.MergeCandidateNotification(nil), n.notices...)
}

type fakeReminderScheduler struct {
	mu           sync.Mutex
	registered   []string
	unregistered []string
	active       map[string]bool
	registerFn   func(string) error
	unregisterFn func(string) error
}

func (r *fakeReminderScheduler) RegisterSlotRetryReminder(_ context.Context, _, _, name string, _, _ time.Duration) error {
	r.mu.Lock()
	r.registered = append(r.registered, name)
	fn := r.registerFn
	r.mu.Unlock()
	if fn != nil {
		if err := fn(name); err != nil {
			return err
		}
	}
	r.mu.Lock()
	if r.active == nil {
		r.active = make(map[string]bool)
	}
	r.active[name] = true
	r.mu.Unlock()
	return nil
}

func (r *fakeReminderScheduler) UnregisterSlotRetryReminder(_ context.Context, _, _, name string) error {
	r.mu.Lock()
	r.unregistered = append(r.unregistered, name)
	fn := r.unregisterFn
	r.mu.Unlock()
	if fn != nil {
		if err := fn(name); err != nil {
			return err
		}
	}
	r.mu.Lock()
	delete(r.active, name)
	r.mu.Unlock()
	return nil
}

func (r *fakeReminderScheduler) activeNames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.active))
	for name := range r.active {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func (r *fakeReminderScheduler) registeredNames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.registered...)
}

type persistedView struct {
	Control struct {
		Queue         []string          `json:"queue"`
		TicketRuns    map[string]string `json:"ticket_runs"`
		DispatchPhase string            `json:"dispatch_phase"`
		InFlight      string            `json:"in_flight"`
		PendingAcks   []string          `json:"pending_acks"`
		LatestEpoch   uint64            `json:"latest_epoch"`
	} `json:"control"`
	Domain struct {
		AckObligations  map[string]json.RawMessage `json:"ack_obligations"`
		ArtifactPins    map[string]json.RawMessage `json:"artifact_pins"`
		History         []json.RawMessage          `json:"history"`
		Tickets         map[string]json.RawMessage `json:"tickets"`
		LatestTargetSHA string                     `json:"latest_target_sha"`
		LatestEpoch     uint64                     `json:"latest_target_epoch"`
	} `json:"domain"`
	Outbox        []protocol.OutboxEnvelope `json:"outbox"`
	NextOutboxSeq uint64                    `json:"next_outbox_seq"`
}

type mergeRig struct {
	t         *testing.T
	ctx       context.Context
	actorID   string
	actor     *genmerge.MergeActor
	sm        *memoryStateManager
	client    *fakeTaskClient
	pinner    *recordingPinner
	notifier  *fakeRunNotifier
	reminders *fakeReminderScheduler
	store     blob.Store
	clockMu   sync.Mutex
	now       time.Time
}

func newMergeRig(t *testing.T) *mergeRig {
	t.Helper()
	actorID, err := mergetypes.MergeActorID(testRepo, git.WorkBranchName(testRunID, testMergeNode))
	require.NoError(t, err)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	rig := &mergeRig{
		t:         t,
		ctx:       context.Background(),
		actorID:   actorID,
		sm:        newMemoryStateManager(),
		client:    &fakeTaskClient{},
		pinner:    &recordingPinner{},
		notifier:  &fakeRunNotifier{},
		reminders: &fakeReminderScheduler{},
		store:     store,
		now:       fixedNow,
	}
	rig.actor = rig.newActor()
	return rig
}

func (r *mergeRig) newActor() *genmerge.MergeActor {
	actor := genmerge.NewMergeActor(genmerge.Options{
		TaskClient:        r.client,
		ArtifactPinner:    r.pinner,
		BlobStore:         r.store,
		RunNotifier:       r.notifier,
		ReminderScheduler: r.reminders,
		Clock:             r.currentTime,
	})
	actor.SetID(r.actorID)
	actor.SetStateManager(r.sm)
	return actor
}

func (r *mergeRig) currentTime() time.Time {
	r.clockMu.Lock()
	defer r.clockMu.Unlock()
	return r.now
}

func (r *mergeRig) setNow(now time.Time) {
	r.clockMu.Lock()
	r.now = now
	r.clockMu.Unlock()
}

func (r *mergeRig) enqueue(source string, tolerations ...string) *mergetypes.EnqueueCandidateResp {
	r.t.Helper()
	req := &mergetypes.EnqueueCandidateReq{
		RunID:              testRunID,
		MergeNodeAddr:      testMergeNode,
		MergeEpoch:         2,
		SourceNodeAddr:     source,
		SourceEpoch:        1,
		RepoURL:            testRepo,
		BasedSource:        "main",
		BaseSHA:            testSHA1,
		CandidateBranch:    git.CandidateBranchName(testRunID, source, 1),
		CandidateCommitSHA: testSHA2,
		Strategy:           "merge",
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "none",
		},
		Tolerations: tolerations,
	}
	resp, err := r.actor.EnqueueCandidate(r.ctx, req)
	require.NoError(r.t, err)
	require.NotNil(r.t, resp)
	require.True(r.t, resp.Accepted)
	return resp
}

func (r *mergeRig) envelope() persistedView {
	r.t.Helper()
	keys := r.sm.Keys()
	require.Len(r.t, keys, 1)
	raw, ok := r.sm.Raw(keys[0])
	require.True(r.t, ok)
	var view persistedView
	require.NoError(r.t, json.Unmarshal(raw, &view))
	return view
}

func (r *mergeRig) rawEnvelope() (string, []byte) {
	r.t.Helper()
	keys := r.sm.Keys()
	require.Len(r.t, keys, 1)
	raw, ok := r.sm.Raw(keys[0])
	require.True(r.t, ok)
	return keys[0], raw
}

func (r *mergeRig) terminalGetFn(mergeStatus string, refs []model.ArtifactRef) func(model.TaskSpec) (*task.GetTaskResp, error) {
	return func(spec model.TaskSpec) (*task.GetTaskResp, error) {
		key := fmt.Sprintf("runs/%s/checkpoints/%s/g%d-a1/merge.json", testRunID, testMergeNode, spec.Generation)
		checkpoint := mergetypes.MergeCheckpoint{
			Kind:               "sofa.merge.outcome",
			TaskID:             spec.TaskID,
			Generation:         spec.Generation,
			Status:             model.TaskStatusSucceeded,
			MergeStatus:        mergeStatus,
			TargetBranch:       git.WorkBranchName(testRunID, testMergeNode),
			LatestTargetSHA:    testSHA2,
			MergedCommitSHA:    testSHA2,
			CandidateBranch:    git.CandidateBranchName(testRunID, "worker.a", 1),
			CandidateCommitSHA: testSHA1,
		}
		raw, err := json.Marshal(checkpoint)
		if err != nil {
			return nil, err
		}
		if _, err := r.store.Put(r.ctx, key, bytes.NewReader(raw), ""); err != nil {
			return nil, err
		}
		return &task.GetTaskResp{
			Found:             true,
			Status:            model.TaskStatusSucceeded,
			CheckpointBlobKey: key,
			Terminal: &task.TerminalReceipt{
				TaskID:        spec.TaskID,
				Generation:    spec.Generation,
				Status:        model.TaskStatusSucceeded,
				OutcomeDigest: "outcome-digest",
				ArtifactRefs:  refs,
				FinishedAt:    fixedNow,
			},
		}, nil
	}
}

func (r *mergeRig) pendingGetFn() func(model.TaskSpec) (*task.GetTaskResp, error) {
	return func(model.TaskSpec) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
	}
}

func TestGeneratedMergeActor_SubmitsTracksAdoptsAndAcksLast(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	refs := []model.ArtifactRef{{Name: "merged", BlobKey: "artifacts/merged.patch", Digest: "sha"}}
	rig.client.getFn = rig.terminalGetFn("succeeded", refs)
	ackedState := false
	rig.client.onAck = func(task.AckTaskTerminalReq) {
		view := rig.envelope()
		_, successes, pins := rig.pinner.stats()
		assert.Equal(t, 1, successes)
		assert.Len(t, pins, 1)
		assert.Len(t, view.Control.PendingAcks, 1)
		assert.Len(t, view.Domain.AckObligations, 1)
		assert.Len(t, view.Domain.ArtifactPins, 1)
		ackedState = true
	}

	resp := rig.enqueue("worker.a", "merge-zone")
	assert.Equal(t, testSHA2, resp.Ticket.CandidateCommitSHA)
	require.True(t, ackedState, "AckTaskTerminal must run after pin and persisted adoption")

	calls := rig.client.callLog()
	require.NotEmpty(t, calls)
	assert.Equal(t, "submit", calls[0])
	assert.Equal(t, "ack", calls[len(calls)-1])
	assert.Equal(t, 1, rig.client.counts("submit"))
	assert.Equal(t, 1, rig.client.counts("ack"))

	spec := rig.client.submitted[0]
	assert.Equal(t, "sofa.merge.v1", spec.Executor)
	assert.Equal(t, model.TaskID(spec.Owner, spec.Generation), spec.TaskID)
	assert.Equal(t, []string{"merge-zone"}, spec.Resources.Tolerations)
	assert.Equal(t, fixedNow, rig.client.submitOpts[0].IssuedAt)
	assert.Equal(t, fixedNow.Add(task.MaxSubmitLifetime), rig.client.submitOpts[0].SubmitDeadline)
	payload, err := runner.DecodeSofaMergeTaskPayload(spec.Payload)
	require.NoError(t, err)
	assert.Equal(t, testSHA2, payload.CandidateCommitSHA)

	view := rig.envelope()
	assert.Empty(t, view.Control.PendingAcks)
	assert.Empty(t, view.Domain.AckObligations)
	assert.Empty(t, view.Control.Queue)
	assert.Equal(t, "none", view.Control.InFlight)
	assert.Equal(t, testSHA2, view.Domain.LatestTargetSHA)
	notices := rig.notifier.noticeList()
	require.Len(t, notices, 1)
	assert.Equal(t, testSHA2, notices[0].Result.LatestTargetSHA)
}

func TestGeneratedMergeActor_AckRetryDoesNotResubmit(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	rig.client.getFn = rig.terminalGetFn("succeeded", nil)
	rig.client.ackFn = func(task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
		return &task.AckTaskTerminalResp{Accepted: false, Reason: "temporary"}, nil
	}
	rig.enqueue("worker.a")
	assert.Equal(t, 1, rig.client.counts("submit"))
	view := rig.envelope()
	require.Len(t, view.Control.PendingAcks, 1)
	require.Len(t, view.Domain.AckObligations, 1)
	assert.Contains(t, rig.reminders.registered, genmerge.TaskAckRetryReminderName)

	rig.client.mu.Lock()
	rig.client.ackFn = nil
	rig.client.mu.Unlock()
	ack, err := rig.actor.AckTerminal(rig.ctx, genmerge.AckTerminalRequest{})
	require.NoError(t, err)
	require.NotNil(t, ack)
	assert.Equal(t, 1, rig.client.counts("submit"), "ACK retry must never resubmit the task")
	view = rig.envelope()
	assert.Empty(t, view.Control.PendingAcks)
	assert.Empty(t, view.Domain.AckObligations)
}

func TestGeneratedMergeActor_AdoptFailureBlocksAck(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	rig.client.getFn = rig.pendingGetFn()
	rig.enqueue("worker.a")
	assert.Equal(t, 1, rig.client.counts("get"))
	assert.Empty(t, rig.client.ackReqs)
	require.True(t, rig.envelope().Control.InFlight != "none")

	rig.client.getFn = rig.terminalGetFn("succeeded", []model.ArtifactRef{{Name: "a", BlobKey: "k"}})
	rig.pinner.err = errors.New("pin store unavailable")
	_, err := rig.actor.TrackTask(rig.ctx, genmerge.TrackTaskRequest{})
	require.NoError(t, err)
	assert.Empty(t, rig.client.ackReqs, "failed artifact pin must block AckTaskTerminal")
	assert.Empty(t, rig.notifier.noticeList())
	assert.Equal(t, "ADOPTING", rig.envelope().Control.DispatchPhase)
	assert.Contains(t, rig.reminders.registered, genmerge.AdoptRetryReminderName)

	rig.pinner.mu.Lock()
	rig.pinner.err = nil
	rig.pinner.mu.Unlock()
	_, err = rig.actor.AdoptTerminal(rig.ctx, genmerge.AdoptTerminalRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, rig.client.counts("ack"))
	attempts, successes, pins := rig.pinner.stats()
	assert.Equal(t, 2, attempts)
	assert.Equal(t, 1, successes)
	assert.Len(t, pins, 1)
	assert.Len(t, rig.notifier.noticeList(), 1)
	assert.Empty(t, rig.envelope().Control.PendingAcks)
}

func TestGeneratedMergeActor_CancelInFlightUsesNibCancelTask(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	rig.client.getFn = rig.pendingGetFn()
	ticket := rig.enqueue("worker.a")
	require.Len(t, rig.client.submitted, 1)
	spec := rig.client.submitted[0]

	_, err := rig.actor.CancelByRun(rig.ctx, &mergetypes.CancelByRunReq{RunID: testRunID, Reason: "human cancel"})
	require.NoError(t, err)
	require.Len(t, rig.client.cancelReqs, 1)
	cancelReq := rig.client.cancelReqs[0]
	assert.Equal(t, spec.TaskID, cancelReq.TaskID)
	assert.Equal(t, spec.Generation, cancelReq.Generation)
	assert.Equal(t, uint64(1), cancelReq.ControlVersion)
	assert.Equal(t, "human cancel", cancelReq.Reason)
	assert.Empty(t, rig.client.ackReqs)
	assert.Equal(t, "CANCELING", rig.envelope().Control.DispatchPhase)

	rig.client.getFn = func(spec model.TaskSpec) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{
			Found:  true,
			Status: model.TaskStatusCanceled,
			Terminal: &task.TerminalReceipt{
				TaskID:     spec.TaskID,
				Generation: spec.Generation,
				Status:     model.TaskStatusCanceled,
				FinishedAt: fixedNow,
			},
		}, nil
	}
	_, err = rig.actor.TrackTask(rig.ctx, genmerge.TrackTaskRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, rig.client.counts("ack"))
	assert.Empty(t, rig.notifier.noticeList())
	state, err := rig.actor.GetState(rig.ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.History, 1)
	assert.Equal(t, mergetypes.TicketStatusCancelled, state.History[0].Status)
	assert.Equal(t, ticket.Ticket.RequestID, state.History[0].RequestID)
}

func TestGeneratedMergeActor_RecoverRebuildsPendingAcksAndRetries(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	rig.client.getFn = rig.terminalGetFn("succeeded", nil)
	rig.client.ackFn = func(task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
		return nil, errors.New("nib unavailable")
	}
	rig.enqueue("worker.a")
	assert.Equal(t, 1, rig.client.counts("submit"))
	initialAcks := rig.client.counts("ack")

	key, raw := rig.rawEnvelope()
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	control, ok := doc["control"].(map[string]any)
	require.True(t, ok)
	control["pending_acks"] = []any{}
	drifted, err := json.Marshal(doc)
	require.NoError(t, err)
	rig.sm.SetRaw(key, drifted)

	rig.client.mu.Lock()
	rig.client.ackFn = nil
	rig.client.mu.Unlock()
	restarted := rig.newActor()
	resp, err := restarted.Recover(rig.ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Repaired)
	assert.Equal(t, 1, rig.client.counts("submit"), "recovery must never resubmit an adopted task")
	assert.Equal(t, initialAcks+1, rig.client.counts("ack"))
	view := rig.envelope()
	assert.Empty(t, view.Control.PendingAcks)
	assert.Empty(t, view.Domain.AckObligations)
}

func TestGeneratedMergeActor_RecoverDrainsAcksAndKeepsDispatchIdle(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	rig.client.getFn = rig.terminalGetFn("succeeded", nil)
	rig.client.ackFn = func(task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
		return nil, errors.New("nib unavailable")
	}
	rig.enqueue("worker.a")
	require.Equal(t, 1, rig.client.counts("submit"))
	require.Len(t, rig.envelope().Control.PendingAcks, 1)

	rig.client.mu.Lock()
	rig.client.ackFn = nil
	rig.client.mu.Unlock()
	restarted := rig.newActor()
	_, err := restarted.Recover(rig.ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)
	view := rig.envelope()
	assert.Empty(t, view.Control.PendingAcks)
	assert.Equal(t, "IDLE", view.Control.DispatchPhase)
	assert.Equal(t, "none", view.Control.InFlight)

	rig.actor = restarted
	rig.enqueue("worker.b")
	assert.Equal(t, 2, rig.client.counts("submit"), "recovered actor must dispatch new tickets after draining acks")
}

func TestGeneratedMergeActor_EnqueueValidationAndCompatibilityReport(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	_, err := rig.actor.EnqueueCandidate(rig.ctx, &mergetypes.EnqueueCandidateReq{RunID: testRunID})
	require.Error(t, err)
	_, err = rig.actor.EnqueueCandidate(rig.ctx, &mergetypes.EnqueueCandidateReq{
		RunID: testRunID, MergeNodeAddr: testMergeNode, SourceNodeAddr: "worker.a", SourceEpoch: 1,
		RepoURL: testRepo, CandidateBranch: "candidate", CandidateCommitSHA: "not-a-sha",
	})
	require.Error(t, err)

	rig.client.getFn = rig.terminalGetFn("succeeded", nil)
	resp := rig.enqueue("worker.a")
	ack, err := rig.actor.ReportCandidateResult(rig.ctx, &daemon.MergeOutcomeReport{RequestID: resp.Ticket.RequestID})
	require.NoError(t, err)
	require.NotNil(t, ack)
	assert.True(t, ack.Accepted)
	assert.Equal(t, mergetypes.TicketStatusCompleted, ack.Status)
	assert.Equal(t, testSHA2, ack.LatestTargetSHA)

	stale, err := rig.actor.ReportCandidateResult(rig.ctx, &daemon.MergeOutcomeReport{RequestID: "unknown"})
	require.NoError(t, err)
	assert.False(t, stale.Accepted)
	assert.True(t, stale.IgnoredStale)
}
