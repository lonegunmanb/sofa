package run

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/conformance"
	"github.com/lonegunmanb/sofa/nib/model"
)

const runConformanceNodeAddr = "worker.conformance"

func TestRunActorNibTerminalNotifierConformance(t *testing.T) {
	conformance.VerifyTerminalNotifier(t, newRunNotifierFixture)
}

type runNotifierActor struct {
	runID     string
	canonAddr string
	state     *probeStateManager
	client    *nibTerminalTestClient
	actor     *RunActor
	clock     func() time.Time
	issuedAt  time.Time
	t         *testing.T

	mu       sync.Mutex
	receipts map[string]task.TerminalReceipt
	acks     map[string]int
}

func (a *runNotifierActor) receive(receipt task.TerminalReceipt) {
	a.mu.Lock()
	a.receipts[ackObservationKey(receipt.TaskID, receipt.Generation)] = receipt
	a.mu.Unlock()
}

func (a *runNotifierActor) lookupReceipt(taskID string, generation uint64) (task.TerminalReceipt, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	receipt, ok := a.receipts[ackObservationKey(taskID, generation)]
	return receipt, ok
}

func (a *runNotifierActor) recordAck(req task.AckTaskTerminalReq) {
	a.mu.Lock()
	a.acks[ackObservationKey(req.TaskID, req.Generation)]++
	a.mu.Unlock()
}

func (a *runNotifierActor) ackCount(taskID string, generation uint64) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.acks[ackObservationKey(taskID, generation)]
}

func (a *runNotifierActor) ackSnapshot() map[string]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return maps.Clone(a.acks)
}

// loadCurrentRecord reads the persisted node record directly from durable state.
// It never reconstructs identity or status from fixture bookkeeping.
func (a *runNotifierActor) loadCurrentRecord() (*nodeStateRecord, bool, error) {
	a.actor.mu.Lock()
	defer a.actor.mu.Unlock()
	st, ok, err := a.actor.loadStateLocked(context.Background())
	if err != nil || !ok {
		return nil, false, err
	}
	rec := st.Nodes[a.canonAddr]
	if rec == nil {
		return nil, false, nil
	}
	copied := *rec
	return &copied, true, nil
}

type runNotifierFixture struct {
	t        *testing.T
	mu       sync.Mutex
	actors   map[model.OwnerRef]*runNotifierActor
	enrolled map[model.OwnerRef]map[string]uint64
	current  map[model.OwnerRef]string
	history  map[model.OwnerRef]map[string]conformance.TaskObservation
	clock    func() time.Time
}

func newRunNotifierFixture(t *testing.T) conformance.NotifierFixture {
	return newRunNotifierFixtureState(t).fixture()
}

func newRunNotifierFixtureState(t *testing.T) *runNotifierFixture {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	f := &runNotifierFixture{
		t:        t,
		actors:   make(map[model.OwnerRef]*runNotifierActor),
		enrolled: make(map[model.OwnerRef]map[string]uint64),
		current:  make(map[model.OwnerRef]string),
		history:  make(map[model.OwnerRef]map[string]conformance.TaskObservation),
		clock:    func() time.Time { return now },
	}
	return f
}

func (f *runNotifierFixture) fixture() conformance.NotifierFixture {
	return conformance.NotifierFixture{
		Notify:   f.notify,
		Activate: f.activate,
		Snapshot: f.snapshot,
	}
}

func (f *runNotifierFixture) actorFor(owner model.OwnerRef) *runNotifierActor {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.actors[owner]
}

func (f *runNotifierFixture) getOrCreateActor(owner model.OwnerRef) *runNotifierActor {
	f.mu.Lock()
	defer f.mu.Unlock()
	if existing := f.actors[owner]; existing != nil {
		return existing
	}
	runID := "run-conformance-" + sanitizeRunConformanceID(owner)
	state := newProbeStateManager()
	clock := f.clock
	actor := &runNotifierActor{
		runID:     runID,
		canonAddr: runConformanceNodeAddr,
		state:     state,
		clock:     clock,
		issuedAt:  clock().Add(-time.Minute),
		t:         f.t,
		receipts:  make(map[string]task.TerminalReceipt),
		acks:      make(map[string]int),
	}
	actor.client = &nibTerminalTestClient{
		getFn: func(taskID string, generation uint64) (*task.GetTaskResp, error) {
			receipt, ok := actor.lookupReceipt(taskID, generation)
			if !ok {
				return &task.GetTaskResp{Found: false}, nil
			}
			return &task.GetTaskResp{
				Found:    true,
				Status:   receipt.Status,
				Terminal: &receipt,
			}, nil
		},
		ackFn: func(req task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
			actor.recordAck(req)
			return &task.AckTaskTerminalResp{Accepted: true}, nil
		},
	}
	bridge := NewNibTaskBridge(actor.client, clock)
	actor.actor = newProbeRunActor(f.t, runID, state, RunOptions{
		NibBridge: bridge,
		Clock:     clock,
	})
	f.actors[owner] = actor
	return actor
}

func (f *runNotifierFixture) activate(owner model.OwnerRef, taskID string, generation uint64) {
	actor := f.getOrCreateActor(owner)

	f.mu.Lock()
	previousTaskID := f.current[owner]
	previousGeneration := f.enrolled[owner][previousTaskID]
	f.mu.Unlock()
	if previousTaskID != "" && previousTaskID != taskID {
		f.recordSupersededObservation(actor, owner, previousTaskID, previousGeneration)
	}

	f.mu.Lock()
	if f.enrolled[owner] == nil {
		f.enrolled[owner] = make(map[string]uint64)
	}
	f.enrolled[owner][taskID] = generation
	f.current[owner] = taskID
	f.mu.Unlock()

	st := persistedRunState{
		RunID:  actor.runID,
		Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			actor.canonAddr: {
				Address:          actor.canonAddr,
				CanonicalAddress: actor.canonAddr,
				Kind:             "worker",
				Status:           StatusRunning,
				CurrentEpoch:     1,
				TaskID:           taskID,
				Generation:       generation,
				IssuedAt:         actor.issuedAt,
			},
		},
	}
	ctx := context.Background()
	if err := actor.state.Set(ctx, runStateKey, st); err != nil {
		f.t.Fatalf("activate conformance task %q: persist state: %v", taskID, err)
	}
	if err := actor.state.Save(ctx); err != nil {
		f.t.Fatalf("activate conformance task %q: save state: %v", taskID, err)
	}
}

// recordSupersededObservation preserves only the superseded task's history;
// the newer task is always observed directly from persisted state.
func (f *runNotifierFixture) recordSupersededObservation(
	actor *runNotifierActor,
	owner model.OwnerRef,
	taskID string,
	generation uint64,
) {
	rec, found, err := actor.loadCurrentRecord()
	if err != nil {
		f.t.Errorf("supersede conformance task %q: load persisted state: %v", taskID, err)
	}
	var status model.TaskStatus
	switch {
	case err != nil:
		status = model.TaskStatus("storage_error")
	case !found || rec == nil:
		status = model.TaskStatus("missing")
	case rec.TaskID != taskID || rec.Generation != generation:
		status = model.TaskStatus("superseded_unobserved")
	default:
		status = conformanceNodeStatus(rec.Status)
	}
	f.mu.Lock()
	if f.history[owner] == nil {
		f.history[owner] = make(map[string]conformance.TaskObservation)
	}
	f.history[owner][taskID] = conformance.TaskObservation{
		Generation: generation,
		Status:     status,
	}
	f.mu.Unlock()
}

func (f *runNotifierFixture) notify(receipt task.TerminalReceipt, owner model.OwnerRef) {
	actor := f.actorFor(owner)
	if actor == nil {
		return
	}
	actor.receive(receipt)
	check := nibTerminalCheck{
		canonAddr:  actor.canonAddr,
		taskID:     receipt.TaskID,
		generation: receipt.Generation,
		issuedAt:   actor.issuedAt,
	}
	if _, err := actor.actor.reconcileNibTerminalCheck(context.Background(), actor.actor.nibBridge(), check); err != nil {
		f.t.Errorf("conformance notifier reconcile %s/%d: %v", receipt.TaskID, receipt.Generation, err)
	}
}

func (f *runNotifierFixture) snapshot(owner model.OwnerRef) map[string]conformance.TaskObservation {
	actor := f.actorFor(owner)
	if actor == nil {
		return map[string]conformance.TaskObservation{}
	}
	f.mu.Lock()
	enrolled := make(map[string]uint64, len(f.enrolled[owner]))
	for taskID, generation := range f.enrolled[owner] {
		enrolled[taskID] = generation
	}
	currentTaskID := f.current[owner]
	history := make(map[string]conformance.TaskObservation, len(f.history[owner]))
	for taskID, obs := range f.history[owner] {
		history[taskID] = obs
	}
	f.mu.Unlock()

	rec, found, loadErr := actor.loadCurrentRecord()
	if loadErr != nil {
		f.t.Errorf("conformance snapshot %s: load persisted state: %v", owner, loadErr)
	}

	out := make(map[string]conformance.TaskObservation, len(enrolled))
	accounted := make(map[string]struct{}, len(enrolled))
	for taskID, generation := range enrolled {
		if taskID == currentTaskID {
			obs, key := observeCurrentConformanceTask(actor, rec, found, loadErr, taskID, generation)
			out[taskID] = obs
			accounted[key] = struct{}{}
			continue
		}
		obs, ok := history[taskID]
		if !ok {
			obs = conformance.TaskObservation{Status: model.TaskStatusRunning}
		}
		obs.Generation = generation
		obs.TerminalEffects = actor.ackCount(taskID, generation)
		out[taskID] = obs
		accounted[ackObservationKey(taskID, generation)] = struct{}{}
	}

	// ACKs outside the enrolled identities must never be masked by the fixture.
	for key, count := range actor.ackSnapshot() {
		if count == 0 {
			continue
		}
		if _, ok := accounted[key]; ok {
			continue
		}
		taskID, generation := splitAckObservationKey(key)
		out[fmt.Sprintf("%s#gen%d", taskID, generation)] = conformance.TaskObservation{
			Generation:      generation,
			Status:          model.TaskStatus("unexpected_ack"),
			TerminalEffects: count,
		}
	}
	return out
}

// observeCurrentConformanceTask derives the current task observation from the
// persisted node record so deletions, rekeys, unsupported states, and
// generation changes are all visible to the verifier.
func observeCurrentConformanceTask(
	actor *runNotifierActor,
	rec *nodeStateRecord,
	found bool,
	loadErr error,
	taskID string,
	enrolledGeneration uint64,
) (conformance.TaskObservation, string) {
	enrolledKey := ackObservationKey(taskID, enrolledGeneration)
	switch {
	case loadErr != nil:
		return conformance.TaskObservation{
			Generation:      enrolledGeneration,
			Status:          model.TaskStatus("storage_error"),
			TerminalEffects: actor.ackCount(taskID, enrolledGeneration),
		}, enrolledKey
	case !found || rec == nil:
		return conformance.TaskObservation{
			Generation:      0,
			Status:          model.TaskStatus("missing"),
			TerminalEffects: actor.ackCount(taskID, enrolledGeneration),
		}, enrolledKey
	case rec.TaskID != taskID:
		recordGeneration := rec.Generation
		return conformance.TaskObservation{
			Generation:      recordGeneration,
			Status:          model.TaskStatus("rekeyed:" + rec.TaskID),
			TerminalEffects: actor.ackCount(rec.TaskID, recordGeneration),
		}, ackObservationKey(rec.TaskID, recordGeneration)
	}
	recordGeneration := rec.Generation
	return conformance.TaskObservation{
		Generation:      recordGeneration,
		Status:          conformanceNodeStatus(rec.Status),
		TerminalEffects: actor.ackCount(taskID, recordGeneration),
	}, ackObservationKey(taskID, recordGeneration)
}

func conformanceNodeStatus(status NodeStatus) model.TaskStatus {
	switch status {
	case StatusPending:
		return model.TaskStatus(StatusPending)
	case StatusQueuedSlot:
		return model.TaskStatus(StatusQueuedSlot)
	case StatusRunning:
		return model.TaskStatusRunning
	case StatusWaitingHuman:
		return model.TaskStatusWaitingHuman
	case StatusArmed:
		return model.TaskStatus(StatusArmed)
	case StatusSucceeded:
		return model.TaskStatusSucceeded
	case StatusFallbackTriggered:
		return model.TaskStatus(StatusFallbackTriggered)
	case StatusFailed:
		return model.TaskStatusFailed
	case StatusPaused:
		return model.TaskStatusPaused
	default:
		return model.TaskStatus("unsupported:" + string(status))
	}
}

func ackObservationKey(taskID string, generation uint64) string {
	return taskID + "|" + fmt.Sprintf("%d", generation)
}

func splitAckObservationKey(key string) (string, uint64) {
	taskID, rawGeneration, ok := strings.Cut(key, "|")
	if !ok {
		return key, 0
	}
	var generation uint64
	if _, err := fmt.Sscanf(rawGeneration, "%d", &generation); err != nil {
		return taskID, 0
	}
	return taskID, generation
}

func sanitizeRunConformanceID(owner model.OwnerRef) string {
	parts := []string{owner.Namespace, owner.Kind, owner.ID, owner.SubID}
	for i, part := range parts {
		parts[i] = strings.NewReplacer("/", "-", ":", "-", " ", "-").Replace(part)
	}
	return strings.Join(parts, "-")
}

// TestSofaNotifierConformanceObservationsReflectPersistedState locks in the
// fixture's ability to observe independent mutations of durable state instead
// of returning activation defaults or cached settlements.
func TestSofaNotifierConformanceObservationsReflectPersistedState(t *testing.T) {
	type scenario struct {
		fixture *runNotifierFixture
		actor   *runNotifierActor
		owner   model.OwnerRef
		taskID  string
	}
	newScenario := func(t *testing.T) scenario {
		t.Helper()
		f := newRunNotifierFixtureState(t)
		owner := model.OwnerRef{Namespace: "regression", Kind: "fixture", ID: "owner"}
		taskID := model.TaskID(owner, 1)
		f.activate(owner, taskID, 1)
		return scenario{fixture: f, actor: f.actorFor(owner), owner: owner, taskID: taskID}
	}
	mutate := func(t *testing.T, s scenario, fn func(*persistedRunState)) {
		t.Helper()
		s.actor.actor.mu.Lock()
		defer s.actor.actor.mu.Unlock()
		st, ok, err := s.actor.actor.loadStateLocked(context.Background())
		if err != nil || !ok {
			t.Fatalf("load persisted run state: ok=%t err=%v", ok, err)
		}
		fn(&st)
		if err := s.actor.state.Set(context.Background(), runStateKey, st); err != nil {
			t.Fatalf("persist mutated run state: %v", err)
		}
		if err := s.actor.state.Save(context.Background()); err != nil {
			t.Fatalf("save mutated run state: %v", err)
		}
	}
	active := conformance.TaskObservation{Generation: 1, Status: model.TaskStatusRunning}

	t.Run("deleted_node_detectable", func(t *testing.T) {
		s := newScenario(t)
		before := s.fixture.snapshot(s.owner)
		if before[s.taskID] != active {
			t.Fatalf("seeded observation = %+v, want %+v", before[s.taskID], active)
		}
		mutate(t, s, func(st *persistedRunState) { delete(st.Nodes, s.actor.canonAddr) })
		after := s.fixture.snapshot(s.owner)
		if maps.Equal(before, after) {
			t.Fatal("deleted current node was masked by fixture observations")
		}
		if after[s.taskID] == active {
			t.Fatal("deleted current node still reported as running")
		}
	})

	t.Run("pending_status_detectable", func(t *testing.T) {
		s := newScenario(t)
		before := s.fixture.snapshot(s.owner)
		mutate(t, s, func(st *persistedRunState) {
			st.Nodes[s.actor.canonAddr].Status = StatusPending
		})
		after := s.fixture.snapshot(s.owner)
		if maps.Equal(before, after) {
			t.Fatal("pending status mutation was masked by fixture observations")
		}
		if after[s.taskID].Status == model.TaskStatusRunning {
			t.Fatal("pending node still reported as running")
		}
	})

	t.Run("rekeyed_node_detectable", func(t *testing.T) {
		s := newScenario(t)
		before := s.fixture.snapshot(s.owner)
		mutate(t, s, func(st *persistedRunState) {
			st.Nodes[s.actor.canonAddr].TaskID = "rekeyed-conformance-task"
		})
		after := s.fixture.snapshot(s.owner)
		if maps.Equal(before, after) {
			t.Fatal("rekeyed current node was masked by fixture observations")
		}
		if after[s.taskID].Status == model.TaskStatusRunning {
			t.Fatal("rekeyed node still reported as running")
		}
	})

	t.Run("unsupported_status_detectable", func(t *testing.T) {
		s := newScenario(t)
		before := s.fixture.snapshot(s.owner)
		mutate(t, s, func(st *persistedRunState) {
			st.Nodes[s.actor.canonAddr].Status = NodeStatus("EXOTIC_STATE")
		})
		after := s.fixture.snapshot(s.owner)
		if maps.Equal(before, after) {
			t.Fatal("unsupported current status was masked by fixture observations")
		}
		if after[s.taskID].Status == model.TaskStatusRunning {
			t.Fatal("unsupported node status still reported as running")
		}
	})

	t.Run("generation_change_detectable", func(t *testing.T) {
		s := newScenario(t)
		before := s.fixture.snapshot(s.owner)
		mutate(t, s, func(st *persistedRunState) {
			st.Nodes[s.actor.canonAddr].Generation = 7
		})
		after := s.fixture.snapshot(s.owner)
		if maps.Equal(before, after) {
			t.Fatal("generation mutation was masked by fixture observations")
		}
		if after[s.taskID].Generation != 7 {
			t.Fatalf("generation observation = %d, want 7", after[s.taskID].Generation)
		}
	})

	t.Run("unknown_ack_detectable", func(t *testing.T) {
		s := newScenario(t)
		before := s.fixture.snapshot(s.owner)
		s.actor.recordAck(task.AckTaskTerminalReq{TaskID: "unknown-task", Generation: 9})
		after := s.fixture.snapshot(s.owner)
		if maps.Equal(before, after) {
			t.Fatal("ACK outside enrolled keys was invisible to snapshots")
		}
		if _, ok := after["unknown-task#gen9"]; !ok {
			t.Fatalf("unexpected ACK observation missing: %+v", after)
		}
	})

	t.Run("post_settlement_mutation_not_masked", func(t *testing.T) {
		s := newScenario(t)
		s.fixture.notify(task.TerminalReceipt{
			TaskID:     s.taskID,
			Generation: 1,
			Status:     model.TaskStatusSucceeded,
			FinishedAt: time.Unix(100, 0).UTC(),
		}, s.owner)
		settled := s.fixture.snapshot(s.owner)
		want := conformance.TaskObservation{
			Generation:      1,
			Status:          model.TaskStatusSucceeded,
			TerminalEffects: 1,
		}
		if settled[s.taskID] != want {
			t.Fatalf("settled observation = %+v, want %+v", settled[s.taskID], want)
		}
		mutate(t, s, func(st *persistedRunState) {
			st.Nodes[s.actor.canonAddr].Status = StatusPending
		})
		after := s.fixture.snapshot(s.owner)
		if maps.Equal(settled, after) {
			t.Fatal("cached settlement masked subsequent persisted state mutation")
		}
		if after[s.taskID].Status == model.TaskStatusSucceeded {
			t.Fatal("snapshot still reported cached success after mutation")
		}
	})
}
