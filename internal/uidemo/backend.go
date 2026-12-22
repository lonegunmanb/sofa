package uidemo

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

// EventPublisher receives JSON-encoded PubSub payloads to fan out over the server's WSHub.
type EventPublisher func(ctx context.Context, topic string, payload []byte) error

type storedConfigVar struct {
	Value     json.RawMessage
	Sensitive bool
	UpdatedAt time.Time
}

// DemoBackend is a thread-safe in-memory implementation of server.Backend supporting interactive
// mutations and WebSocket event notifications for local Web UI inspection.
type DemoBackend struct {
	mu      sync.Mutex
	now     func() time.Time
	blobs   *MemBlobStore
	publish EventPublisher

	runs         map[string]*run.GetRunStateResp
	runOrder     []string
	systemPause  *run.SystemPauseState
	nodes        map[string]*run.GetNodeStateResp // key: runID + "\x00" + canonicalNodeAddr
	envs         map[string]config.EnvEntry       // key: scope|ns|runID|name
	secrets      map[string]config.SecretMeta     // key: scope|ns|runID|name
	vars         map[string]storedConfigVar       // key: scope|ns|runID|name
	nextMsgSeq   uint64
	nextEventSeq uint64
}

// NewDemoBackend creates an empty DemoBackend wired to blobs.
func NewDemoBackend(blobs *MemBlobStore, now func() time.Time) *DemoBackend {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &DemoBackend{
		now:        now,
		blobs:      blobs,
		runs:       make(map[string]*run.GetRunStateResp),
		nodes:      make(map[string]*run.GetNodeStateResp),
		envs:       make(map[string]config.EnvEntry),
		secrets:    make(map[string]config.SecretMeta),
		vars:       make(map[string]storedConfigVar),
		nextMsgSeq: 100,
	}
}

// SetPublisher attaches the WebSocket event publisher (typically Server.HandlePubSubEvent).
func (b *DemoBackend) SetPublisher(pub EventPublisher) {
	b.mu.Lock()
	b.publish = pub
	b.mu.Unlock()
}

func nodeKey(runID, addr string) string {
	return runID + "\x00" + addr
}

func scopeKey(scope config.Scope, ns, runID, name string) string {
	return string(scope) + "|" + config.NormalizeNamespace(ns) + "|" + runID + "|" + name
}

func cloneJSON[T any](src *T) (*T, error) {
	raw, err := json.Marshal(src)
	if err != nil {
		return nil, err
	}
	var dst T
	if err := json.Unmarshal(raw, &dst); err != nil {
		return nil, err
	}
	return &dst, nil
}

func (b *DemoBackend) emitRunEvent(ctx context.Context, evType, runID, nodeAddr string, epoch uint64, extra map[string]any) {
	b.mu.Lock()
	pub := b.publish
	b.nextEventSeq++
	now := b.now()
	b.mu.Unlock()
	if pub == nil {
		return
	}
	payload := map[string]any{
		"type":      evType,
		"run_id":    runID,
		"node_addr": nodeAddr,
		"epoch":     epoch,
		"timestamp": now,
	}
	for k, v := range extra {
		payload[k] = v
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = pub(ctx, run.DefaultRunEventsTopic, raw)
}

func (b *DemoBackend) ListRuns(_ context.Context, req *run.ListRunsReq) (*run.ListRunsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	out := make([]run.RunSummary, 0, len(b.runOrder))
	for _, id := range b.runOrder {
		st, ok := b.runs[id]
		if !ok {
			continue
		}
		if req != nil {
			if ns := strings.TrimSpace(req.Namespace); ns != "" && st.Namespace != ns {
				continue
			}
			if req.Status != "" && st.Status != req.Status {
				continue
			}
		}
		out = append(out, run.RunSummary{
			RunID:        st.RunID,
			Namespace:    st.Namespace,
			Status:       st.Status,
			PlanBlobKey:  st.PlanBlobKey,
			PlanSHA256:   st.PlanSHA256,
			ErrorMessage: st.ErrorMessage,
			CreatedAt:    st.CreatedAt,
			UpdatedAt:    st.UpdatedAt,
			ManualPaused: st.ManualPaused,
			PauseSource:  demoEffectivePauseSource(st),
		})
	}
	return &run.ListRunsResp{Runs: out}, nil
}

func (b *DemoBackend) StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: start request is nil", run.ErrRunConflict)
	}
	b.mu.Lock()
	now := b.now()
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		runID = fmt.Sprintf("demo-run-%d", now.UnixNano())
	}
	ns := config.NormalizeNamespace(req.Namespace)
	st := &run.GetRunStateResp{
		RunID:       runID,
		Namespace:   ns,
		Status:      run.RunStatusRunning,
		PlanBlobKey: req.PlanBlobKey,
		PlanSHA256:  req.PlanSHA256,
		CreatedAt:   now,
		UpdatedAt:   now,
		Nodes: []run.NodeRunSummary{
			{
				Address:          "worker.submitted_entry",
				CanonicalAddress: "worker.submitted_entry",
				Kind:             "worker",
				Status:           run.StatusRunning,
				CurrentEpoch:     1,
			},
		},
	}
	b.runs[runID] = st
	b.runOrder = append([]string{runID}, b.runOrder...)
	b.nodes[nodeKey(runID, "worker.submitted_entry")] = &run.GetNodeStateResp{
		RunID:        runID,
		NodeAddr:     "worker.submitted_entry",
		CurrentEpoch: 1,
		Status:       run.StatusRunning,
	}
	b.mu.Unlock()

	b.emitRunEvent(ctx, "run.started", runID, "", 0, map[string]any{"status": run.RunStatusRunning})
	return &run.StartRunResp{
		Accepted: true,
		RunID:    runID,
		Status:   run.RunStatusRunning,
	}, nil
}

func (b *DemoBackend) GetRunState(_ context.Context, runID string) (*run.GetRunStateResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.runs[runID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", run.ErrRunNotFound, runID)
	}
	return cloneJSON(st)
}

func demoNormalizePauseSource(source string) string {
	if strings.EqualFold(strings.TrimSpace(source), run.PauseSourceGlobal) {
		return run.PauseSourceGlobal
	}
	return run.PauseSourceManual
}

func demoEffectivePauseSource(st *run.GetRunStateResp) string {
	if st == nil {
		return ""
	}
	if st.PauseSource != "" {
		return st.PauseSource
	}
	if st.ManualPaused {
		return run.PauseSourceManual
	}
	return ""
}

func demoIsTerminalStatus(status run.RunStatus) bool {
	return status == run.RunStatusSucceeded || status == run.RunStatusFailed ||
		status == run.RunStatusDeleting || status == run.RunStatusDeleted
}

func demoCanGlobalPause(st *run.GetRunStateResp) bool {
	if st == nil || demoIsTerminalStatus(st.Status) {
		return false
	}
	if st.ManualPaused && st.PauseSource != run.PauseSourceGlobal {
		return false
	}
	if (st.PauseSource == run.PauseSourceGlobal || st.PauseSource == run.PauseSourceEstop) &&
		(st.Status == run.RunStatusPaused || st.Status == run.RunStatusPausing) {
		return false
	}
	return true
}

func demoCanGlobalResume(st *run.GetRunStateResp) bool {
	if st == nil || demoIsTerminalStatus(st.Status) {
		return false
	}
	if st.ManualPaused && st.PauseSource != run.PauseSourceGlobal && st.PauseSource != run.PauseSourceEstop {
		return false
	}
	return st.PauseSource == run.PauseSourceGlobal || st.PauseSource == run.PauseSourceEstop
}

func (b *DemoBackend) PauseRun(ctx context.Context, runID string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	source := run.PauseSourceManual
	if req != nil {
		source = demoNormalizePauseSource(req.PauseSource)
	}
	b.mu.Lock()
	st, ok := b.runs[runID]
	if !ok {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", run.ErrRunNotFound, runID)
	}
	if source == run.PauseSourceGlobal && !demoCanGlobalPause(st) {
		status := st.Status
		effective := demoEffectivePauseSource(st)
		b.mu.Unlock()
		return &run.PauseRunResp{Paused: false, RunID: runID, Status: status, PauseSource: effective, Skipped: true}, nil
	}
	st.ManualPaused = true
	st.PauseSource = source
	st.Status = run.RunStatusPaused
	st.UpdatedAt = b.now()
	b.mu.Unlock()

	b.emitRunEvent(ctx, "run.paused", runID, "", 0, map[string]any{"status": run.RunStatusPaused})
	return &run.PauseRunResp{Paused: true, RunID: runID, Status: run.RunStatusPaused, PauseSource: source}, nil
}

func (b *DemoBackend) ResumeRun(ctx context.Context, runID string) (*run.ResumeRunResp, error) {
	return b.resumeRunWithSource(ctx, runID, run.PauseSourceManual)
}

func (b *DemoBackend) resumeRunWithSource(ctx context.Context, runID, source string) (*run.ResumeRunResp, error) {
	b.mu.Lock()
	st, ok := b.runs[runID]
	if !ok {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", run.ErrRunNotFound, runID)
	}
	effective := demoEffectivePauseSource(st)
	if source == run.PauseSourceGlobal && !demoCanGlobalResume(st) {
		status := st.Status
		b.mu.Unlock()
		return &run.ResumeRunResp{Resumed: false, RunID: runID, Status: status, PauseSource: effective, Skipped: true}, nil
	}
	st.ManualPaused = false
	st.PauseSource = ""
	nextStatus := b.recomputeRunStatusLocked(st)
	st.Status = nextStatus
	st.UpdatedAt = b.now()
	b.mu.Unlock()

	b.emitRunEvent(ctx, "run.resumed", runID, "", 0, map[string]any{"status": nextStatus})
	return &run.ResumeRunResp{Resumed: true, RunID: runID, Status: nextStatus}, nil
}

func (b *DemoBackend) GetSystemPauseStatus(_ context.Context) (*run.SystemPauseResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buildSystemPauseRespLocked(nil, nil), nil
}

func (b *DemoBackend) SystemPause(_ context.Context, req *run.SystemPauseReq) (*run.SystemPauseResp, error) {
	if req == nil {
		req = &run.SystemPauseReq{}
	}
	if req.Immediate && req.GraceSeconds != nil {
		return &run.SystemPauseResp{ErrorCode: run.ErrCodeInvalidInput, ErrorMessage: "immediate and grace_seconds are mutually exclusive"}, nil
	}
	if req.GraceSeconds != nil && *req.GraceSeconds <= 0 {
		return &run.SystemPauseResp{
			ErrorCode:    run.ErrCodeInvalidInput,
			ErrorMessage: fmt.Sprintf("invalid grace_seconds %d (must be > 0)", *req.GraceSeconds),
		}, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	lock := &run.SystemPauseState{
		Paused:       true,
		Reason:       strings.TrimSpace(req.Reason),
		GraceSeconds: cloneDemoIntPtr(req.GraceSeconds),
		Immediate:    req.Immediate,
		PausedAt:     now,
		UpdatedAt:    now,
	}
	if prev := b.systemPause; prev != nil && prev.Paused && !prev.PausedAt.IsZero() {
		lock.PausedAt = prev.PausedAt
	}
	b.systemPause = lock
	affected := make([]string, 0)
	for _, id := range b.runOrder {
		st, ok := b.runs[id]
		if !ok || !demoCanGlobalPause(st) {
			continue
		}
		st.ManualPaused = true
		st.PauseSource = run.PauseSourceGlobal
		st.Status = run.RunStatusPaused
		st.UpdatedAt = now
		affected = append(affected, id)
	}
	sort.Strings(affected)
	return b.buildSystemPauseRespLocked(affected, nil), nil
}

func (b *DemoBackend) SystemEmergencyStop(_ context.Context, req *run.SystemEmergencyStopReq) (*run.SystemPauseResp, error) {
	if req == nil {
		req = &run.SystemEmergencyStopReq{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	lock := &run.SystemPauseState{
		Paused:    true,
		EStop:     true,
		Reason:    strings.TrimSpace(req.Reason),
		Immediate: true,
		PausedAt:  now,
		UpdatedAt: now,
	}
	if prev := b.systemPause; prev != nil && prev.Paused && !prev.PausedAt.IsZero() {
		lock.PausedAt = prev.PausedAt
	}
	b.systemPause = lock
	affected := make([]string, 0)
	for _, id := range b.runOrder {
		st, ok := b.runs[id]
		if !ok || demoIsTerminalStatus(st.Status) {
			continue
		}
		if st.ManualPaused && st.PauseSource != run.PauseSourceGlobal && st.PauseSource != run.PauseSourceEstop {
			continue
		}
		st.ManualPaused = true
		st.PauseSource = run.PauseSourceEstop
		st.Status = run.RunStatusPaused
		st.UpdatedAt = now
		affected = append(affected, id)
	}
	sort.Strings(affected)
	return b.buildSystemPauseRespLocked(affected, nil), nil
}

func (b *DemoBackend) SystemResume(_ context.Context, _ *run.SystemResumeReq) (*run.SystemPauseResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	b.systemPause = nil
	resumed := make([]string, 0)
	for _, id := range b.runOrder {
		st, ok := b.runs[id]
		if !ok || !demoCanGlobalResume(st) {
			continue
		}
		st.ManualPaused = false
		st.PauseSource = ""
		st.Status = b.recomputeRunStatusLocked(st)
		st.UpdatedAt = now
		resumed = append(resumed, id)
	}
	sort.Strings(resumed)
	return b.buildSystemPauseRespLocked(resumed, resumed), nil
}

func (b *DemoBackend) buildSystemPauseRespLocked(affected, resumed []string) *run.SystemPauseResp {
	resp := &run.SystemPauseResp{AffectedRunIDs: affected, ResumedRunIDs: resumed}
	if sp := b.systemPause; sp != nil && sp.Paused {
		resp.Paused = true
		resp.EStop = sp.EStop
		if sp.EStop {
			resp.PauseSource = run.PauseSourceEstop
		}
		resp.Reason = sp.Reason
		resp.GraceSeconds = cloneDemoIntPtr(sp.GraceSeconds)
		resp.Immediate = sp.Immediate
		resp.UpdatedAt = sp.UpdatedAt
		if !sp.PausedAt.IsZero() {
			at := sp.PausedAt
			resp.PausedAt = &at
		}
	}
	for _, st := range b.runs {
		if demoIsTerminalStatus(st.Status) {
			continue
		}
		parked := st.ManualPaused || st.Status == run.RunStatusPaused || st.Status == run.RunStatusPausing
		switch demoEffectivePauseSource(st) {
		case run.PauseSourceGlobal, run.PauseSourceEstop:
			if parked {
				resp.GlobalPausedCount++
			}
		case run.PauseSourceManual:
			if parked {
				resp.ManualPausedCount++
			}
		}
	}
	return resp
}

func cloneDemoIntPtr(in *int) *int {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

func (b *DemoBackend) DeleteRun(ctx context.Context, runID string, _ bool) (*run.DeleteRunResp, error) {
	b.mu.Lock()
	if _, ok := b.runs[runID]; !ok {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", run.ErrRunNotFound, runID)
	}
	delete(b.runs, runID)
	filtered := make([]string, 0, len(b.runOrder))
	for _, id := range b.runOrder {
		if id != runID {
			filtered = append(filtered, id)
		}
	}
	b.runOrder = filtered
	for k := range b.nodes {
		if strings.HasPrefix(k, runID+"\x00") {
			delete(b.nodes, k)
		}
	}
	b.mu.Unlock()

	b.emitRunEvent(ctx, "run.deleted", runID, "", 0, map[string]any{"status": run.RunStatusDeleted})
	return &run.DeleteRunResp{Deleted: true, Status: run.RunStatusDeleted}, nil
}

func (b *DemoBackend) RerunNode(ctx context.Context, runID string, req *run.RerunNodeReq) (*run.RerunNodeResp, error) {
	if req == nil || strings.TrimSpace(req.NodeAddr) == "" {
		return nil, fmt.Errorf("%w: node_addr is required", run.ErrNodeNotFound)
	}
	b.mu.Lock()
	st, ok := b.runs[runID]
	if !ok {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", run.ErrRunNotFound, runID)
	}
	idx, canonical := rerunNodeIndex(st, req.NodeAddr)
	if idx < 0 {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", run.ErrNodeNotFound, req.NodeAddr)
	}
	now := b.now()
	newEpoch := st.Nodes[idx].CurrentEpoch + 1
	b.applyRerunToRunStateLocked(st, idx, now, newEpoch)
	b.applyRerunToNodeStateLocked(runID, canonical, req, now, newEpoch)
	runStatus := st.Status
	b.mu.Unlock()

	b.writeRerunLogShard(runID, canonical, req.Reason, now, newEpoch)

	b.emitRunEvent(ctx, "node.rerun", runID, canonical, newEpoch, map[string]any{"status": run.StatusRunning})
	return &run.RerunNodeResp{
		Accepted:  true,
		RunStatus: runStatus,
	}, nil
}

func (b *DemoBackend) ForceSucceedNode(_ context.Context, _ string, req *run.ForceSucceedNodeReq) (*run.ForceSucceedNodeResp, error) {
	if req == nil || strings.TrimSpace(req.NodeAddr) == "" {
		return nil, fmt.Errorf("%w: node_addr is required", run.ErrNodeNotFound)
	}
	if strings.TrimSpace(req.Reason) == "" {
		return nil, fmt.Errorf("%w: reason is required", run.ErrInvalidInput)
	}
	return nil, fmt.Errorf("%w: force succeed is not supported by the demo backend", run.ErrRunConflict)
}

func (b *DemoBackend) ResumeFailedNode(ctx context.Context, runID string, req *run.ResumeFailedNodeReq) (*run.ResumeFailedNodeResp, error) {
	if req == nil || strings.TrimSpace(req.NodeAddr) == "" {
		return nil, fmt.Errorf("%w: node_addr is required", run.ErrNodeNotFound)
	}
	if req.ExtraQCRounds < 0 {
		return nil, fmt.Errorf("%w: extra_qc_rounds must be >= 0", run.ErrInvalidInput)
	}
	b.mu.Lock()
	st, ok := b.runs[runID]
	if !ok {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", run.ErrRunNotFound, runID)
	}
	idx, canonical := rerunNodeIndex(st, req.NodeAddr)
	if idx < 0 {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", run.ErrNodeNotFound, req.NodeAddr)
	}
	ns, hasNode := b.nodes[nodeKey(runID, canonical)]
	if st.Nodes[idx].Status != run.StatusFailed {
		status := st.Nodes[idx].Status
		b.mu.Unlock()
		return &run.ResumeFailedNodeResp{
			Accepted: false, RunStatus: st.Status, Status: status,
			ErrorCode:    run.ErrCodeConflict,
			ErrorMessage: fmt.Sprintf("node %s is %s, only FAILED nodes can be resumed", canonical, status),
		}, nil
	}
	if !hasNode || len(ns.Checkpoints) == 0 {
		status := st.Nodes[idx].Status
		b.mu.Unlock()
		return &run.ResumeFailedNodeResp{
			Accepted: false, RunStatus: st.Status, Status: status,
			ErrorCode:    run.ErrCodeNoCheckpoint,
			ErrorMessage: fmt.Sprintf("node %s has no valid checkpoint to resume from; use full rerun instead", canonical),
		}, nil
	}
	now := b.now()
	newEpoch := st.Nodes[idx].CurrentEpoch + 1
	st.Nodes[idx].CurrentEpoch = newEpoch
	st.Nodes[idx].Status = run.StatusQueuedSlot
	st.Nodes[idx].ErrorMessage = ""
	st.Status = run.RunStatusRunning
	st.UpdatedAt = now
	ns.CurrentEpoch = newEpoch
	ns.Status = run.StatusQueuedSlot
	ns.LastError = ""
	msg := strings.TrimSpace(req.Message)
	if msg != "" {
		b.nextMsgSeq++
		ns.Conversation = append(ns.Conversation, session.ConversationEntry{
			ID:          fmt.Sprintf("resume-%d", b.nextMsgSeq),
			TimelineSeq: nextTimelineSeq(ns.Conversation),
			Epoch:       newEpoch,
			Kind:        session.ConversationKindHumanMessage,
			Text:        msg,
			CreatedAt:   now,
			Source:      session.CallerSource{Kind: session.CallerKindHuman},
		})
	}
	cp := ns.Checkpoints[len(ns.Checkpoints)-1]
	b.mu.Unlock()

	b.emitRunEvent(ctx, "node.status", runID, canonical, newEpoch, map[string]any{"status": run.StatusQueuedSlot})
	return &run.ResumeFailedNodeResp{
		Accepted:      true,
		RunID:         runID,
		NodeAddr:      canonical,
		Status:        run.StatusQueuedSlot,
		Generation:    newEpoch,
		QCRoundBudget: 8 + req.ExtraQCRounds,
		CheckpointRef: cp.Branch,
		RunStatus:     run.RunStatusRunning,
	}, nil
}

// rerunNodeIndex locates nodeAddr in st.Nodes and returns its index plus canonical address
// (empty canonical addresses fall back to the requested address).
func rerunNodeIndex(st *run.GetRunStateResp, nodeAddr string) (int, string) {
	for i := range st.Nodes {
		if st.Nodes[i].CanonicalAddress != nodeAddr && st.Nodes[i].Address != nodeAddr {
			continue
		}
		canonical := nodeAddr
		if st.Nodes[i].CanonicalAddress != "" {
			canonical = st.Nodes[i].CanonicalAddress
		}
		return i, canonical
	}
	return -1, nodeAddr
}

func (b *DemoBackend) applyRerunToRunStateLocked(st *run.GetRunStateResp, idx int, now time.Time, newEpoch uint64) {
	st.Nodes[idx].CurrentEpoch = newEpoch
	st.Nodes[idx].Status = run.StatusRunning
	st.Nodes[idx].ErrorMessage = ""
	if !st.ManualPaused {
		st.Status = b.recomputeRunStatusLocked(st)
	}
	st.UpdatedAt = now
}

func (b *DemoBackend) applyRerunToNodeStateLocked(runID, canonical string, req *run.RerunNodeReq, now time.Time, newEpoch uint64) {
	ns, ok := b.nodes[nodeKey(runID, canonical)]
	if !ok {
		ns = &run.GetNodeStateResp{RunID: runID, NodeAddr: canonical}
		b.nodes[nodeKey(runID, canonical)] = ns
	}
	ns.CurrentEpoch = newEpoch
	ns.Status = run.StatusRunning
	ns.LastError = ""
	if req.ClearConversation {
		ns.Conversation = nil
		ns.PendingUnrepliedHumanCount = 0
		return
	}
	b.nextMsgSeq++
	ns.Conversation = append(ns.Conversation, session.ConversationEntry{
		ID:          fmt.Sprintf("rerun-%d", b.nextMsgSeq),
		TimelineSeq: nextTimelineSeq(ns.Conversation),
		Epoch:       newEpoch,
		Kind:        session.ConversationKindRerunDivider,
		Text:        fmt.Sprintf("Operator triggered rerun (epoch %d): %s", newEpoch, strings.TrimSpace(req.Reason)),
		CreatedAt:   now,
	})
}

// writeRerunLogShard writes an initial log shard for the new epoch so the cross-epoch log view
// shows the transition.
func (b *DemoBackend) writeRerunLogShard(runID, canonical, reason string, now time.Time, newEpoch uint64) {
	if b.blobs == nil {
		return
	}
	ev := runner.LogEvent{
		Timestamp:   now,
		RunID:       runID,
		NodeAddr:    canonical,
		Epoch:       newEpoch,
		ProcessID:   "worker-gpu-h100-01",
		EventID:     fmt.Sprintf("rerun-start-%d", newEpoch),
		Kind:        "system",
		Text:        fmt.Sprintf("Started rerun epoch %d (reason: %s)", newEpoch, strings.TrimSpace(reason)),
		SessionRole: "worker",
		Round:       1,
	}
	if line, err := json.Marshal(ev); err == nil {
		_ = b.blobs.AppendBytes(runner.NodeLogBlobKey(runID, canonical, newEpoch), append(line, '\n'))
	}
}

func (b *DemoBackend) ListDecisions(_ context.Context, runID string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.runs[runID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", run.ErrRunNotFound, runID)
	}
	var out []run.DecisionCard
	collect := func(cards []run.DecisionCard) {
		for _, c := range cards {
			if req != nil {
				if req.NodeAddr != "" && c.NodeAddr != req.NodeAddr {
					continue
				}
				if req.Status != "" && c.Status != req.Status {
					continue
				}
			}
			cp, err := cloneJSON(&c)
			if err == nil && cp != nil {
				out = append(out, *cp)
			}
		}
	}
	collect(st.TrapDecisions)
	for _, n := range st.Nodes {
		canonical := n.CanonicalAddress
		if canonical == "" {
			canonical = n.Address
		}
		if ns, ok := b.nodes[nodeKey(runID, canonical)]; ok {
			collect(ns.DecisionCards)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return &run.ListDecisionsResp{RunID: runID, Decisions: out}, nil
}

func (b *DemoBackend) ListNodeTrapDecisions(ctx context.Context, runID, nodeAddr string) (*run.ListDecisionsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.runs[runID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", run.ErrRunNotFound, runID)
	}
	var out []run.DecisionCard
	for _, c := range st.TrapDecisions {
		if c.NodeAddr == nodeAddr {
			if cp, err := cloneJSON(&c); err == nil && cp != nil {
				out = append(out, *cp)
			}
		}
	}
	return &run.ListDecisionsResp{RunID: runID, Decisions: out}, nil
}

// SubmitTrapDecision answers a RunActor-owned trap card (for example a `trap "human"` gate).
func (b *DemoBackend) SubmitTrapDecision(ctx context.Context, runID string, req *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: trap decision request is nil", run.ErrInvalidDecision)
	}
	b.mu.Lock()
	st, ok := b.runs[runID]
	if !ok {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", run.ErrRunNotFound, runID)
	}
	now := b.now()
	var updated *run.DecisionCard
	var epoch uint64 = 1
	for i := range st.TrapDecisions {
		c := &st.TrapDecisions[i]
		if c.Status != run.DecisionStatusPending {
			continue
		}
		if req.CardID != "" && c.CardID != req.CardID {
			continue
		}
		c.Status = run.DecisionStatusAnswered
		c.SelectedOption = req.SelectedOption
		c.AnswerText = req.AnswerText
		c.UpdatedAt = now
		tCopy := now
		c.AnsweredAt = &tCopy
		epoch = c.Epoch
		cp, err := cloneJSON(c)
		if err != nil {
			b.mu.Unlock()
			return nil, err
		}
		updated = cp
		b.setSummaryStatusLocked(st, c.NodeAddr, run.StatusSucceeded)
		break
	}
	if updated == nil {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: no matching pending trap decision card", run.ErrInvalidDecision)
	}
	if !st.ManualPaused {
		st.Status = b.recomputeRunStatusLocked(st)
	}
	st.UpdatedAt = now
	runStatus := st.Status
	b.mu.Unlock()

	b.emitRunEvent(ctx, "decision.answered", runID, updated.NodeAddr, epoch, map[string]any{
		"card_id": updated.CardID,
		"status":  run.StatusSucceeded,
	})
	return &run.SubmitTrapDecisionResp{
		Accepted:  true,
		Card:      *updated,
		RunStatus: runStatus,
	}, nil
}

func (b *DemoBackend) GetNodeState(_ context.Context, runID, nodeAddr string) (*run.GetNodeStateResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.runs[runID]; !ok {
		return nil, fmt.Errorf("%w: %s", run.ErrRunNotFound, runID)
	}
	ns, ok := b.nodes[nodeKey(runID, nodeAddr)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", run.ErrNodeNotFound, nodeAddr)
	}
	return cloneJSON(ns)
}

// SidecarGet reports the demo backend's lack of a forkable harness session. uidemo simulates node
// state, so it can never own a live harness worker session to fork from.
func (b *DemoBackend) SidecarGet(_ context.Context, _ string, _ runner.SidecarGetRequest) (runner.SidecarGetResponse, error) {
	return runner.SidecarGetResponse{
		Running:   false,
		Supported: false,
		Roles:     []runner.SidecarSessionStatus{},
		Turns:     []runner.SidecarTurnRecord{},
	}, nil
}

// SidecarAsk rejects the request with the frozen UNSUPPORTED_CAPABILITY business code so the UI
// renders the same "harness cannot fork" state it shows for a real capability rejection.
func (b *DemoBackend) SidecarAsk(_ context.Context, _ string, _ runner.SidecarAskRequest) (runner.SidecarAskResponse, error) {
	return runner.SidecarAskResponse{}, &runner.SidecarRPCError{
		Code:    runner.SidecarErrorUnsupported,
		Message: "sidecar ask is not available in uidemo",
	}
}

// SidecarReset is the idempotent no-op of a node without a live sidecar session.
func (b *DemoBackend) SidecarReset(_ context.Context, _ string, _ runner.SidecarResetRequest) (runner.SidecarResetResponse, error) {
	return runner.SidecarResetResponse{Closed: false}, nil
}

func (b *DemoBackend) EnqueueInterjection(ctx context.Context, runID, nodeAddr string, req *run.EnqueueInterjectionReq) (*run.EnqueueInterjectionResp, error) {
	if req == nil || strings.TrimSpace(req.Message) == "" {
		return nil, fmt.Errorf("%w: message is required", run.ErrInvalidInput)
	}
	target, err := session.NormalizeInterjectionTarget(req.Target)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", run.ErrInvalidInput, err)
	}
	b.mu.Lock()
	st, ok := b.runs[runID]
	if !ok {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", run.ErrRunNotFound, runID)
	}
	ns, ok := b.nodes[nodeKey(runID, nodeAddr)]
	if !ok {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", run.ErrNodeNotFound, nodeAddr)
	}
	now := b.now()
	b.nextMsgSeq++
	humanID := strings.TrimSpace(req.ID)
	if humanID == "" {
		humanID = fmt.Sprintf("msg-human-%d", b.nextMsgSeq)
	}
	seq := nextTimelineSeq(ns.Conversation)
	ns.Conversation = append(ns.Conversation, session.ConversationEntry{
		ID:                  humanID,
		TimelineSeq:         seq,
		Epoch:               ns.CurrentEpoch,
		Kind:                session.ConversationKindHumanMessage,
		Text:                strings.TrimSpace(req.Message),
		Target:              target,
		WaitForConfirmation: req.WaitForConfirmation,
		CreatedAt:           now,
	})

	// Append a simulated agent reply so the operator can verify bidirectional board UX immediately.
	b.nextMsgSeq++
	ns.Conversation = append(ns.Conversation, session.ConversationEntry{
		ID:          fmt.Sprintf("msg-agent-%d", b.nextMsgSeq),
		TimelineSeq: seq + 1,
		Epoch:       ns.CurrentEpoch,
		Kind:        session.ConversationKindAgentReply,
		Text:        fmt.Sprintf("Acknowledged (%s). I have incorporated your note into epoch %d and will validate it in the next checkpoint.", nodeAddr, ns.CurrentEpoch),
		CreatedAt:   now.Add(150 * time.Millisecond),
	})
	ns.PendingUnrepliedHumanCount = 0
	st.UpdatedAt = now
	epoch := ns.CurrentEpoch
	b.mu.Unlock()

	b.emitRunEvent(ctx, "node.board.message", runID, nodeAddr, epoch, map[string]any{
		"message_id": humanID,
	})
	return &run.EnqueueInterjectionResp{
		ID:                  humanID,
		Target:              target,
		WaitForConfirmation: req.WaitForConfirmation,
		Status:              run.InterjectionStatusConfirmed,
		QueuedCount:         0,
		Epoch:               epoch,
		AutoResumed:         false,
	}, nil
}

func (b *DemoBackend) SubmitDecision(ctx context.Context, runID, nodeAddr string, req *run.SubmitDecisionReq) (*run.SubmitDecisionResp, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: decision request is nil", run.ErrInvalidDecision)
	}
	b.mu.Lock()
	st, ok := b.runs[runID]
	if !ok {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", run.ErrRunNotFound, runID)
	}
	now := b.now()
	// NodeActor-owned decision cards take precedence over RunActor-owned trap cards.
	updated, epoch, nextNodeStatus, found := b.answerNodeDecisionLocked(st, runID, nodeAddr, req, now)
	if !found {
		updated, epoch, nextNodeStatus, found = b.answerTrapDecisionLocked(st, nodeAddr, req, now)
	}

	if !found {
		b.mu.Unlock()
		return nil, fmt.Errorf("%w: no matching pending decision card", run.ErrInvalidDecision)
	}
	if !st.ManualPaused {
		st.Status = b.recomputeRunStatusLocked(st)
	}
	st.UpdatedAt = now
	b.mu.Unlock()

	b.emitRunEvent(ctx, "decision.answered", runID, nodeAddr, epoch, map[string]any{
		"card_id": updated.CardID,
		"status":  nextNodeStatus,
	})
	return &run.SubmitDecisionResp{
		Accepted:    true,
		Card:        updated,
		Epoch:       epoch,
		Status:      nextNodeStatus,
		AutoResumed: !req.RunPaused,
	}, nil
}

func applyDecisionAnswer(c *run.DecisionCard, req *run.SubmitDecisionReq, now time.Time) {
	c.Status = run.DecisionStatusAnswered
	c.SelectedOption = req.SelectedOption
	c.AnswerText = req.AnswerText
	c.Answers = req.Answers
	c.UpdatedAt = now
	tCopy := now
	c.AnsweredAt = &tCopy
}

func (b *DemoBackend) answerNodeDecisionLocked(st *run.GetRunStateResp, runID, nodeAddr string, req *run.SubmitDecisionReq, now time.Time) (*run.DecisionCard, uint64, run.NodeStatus, bool) {
	ns, ok := b.nodes[nodeKey(runID, nodeAddr)]
	if !ok {
		return nil, 0, "", false
	}
	for i := range ns.DecisionCards {
		c := &ns.DecisionCards[i]
		if c.Status != run.DecisionStatusPending {
			continue
		}
		if req.CardID != "" && c.CardID != req.CardID {
			continue
		}
		applyDecisionAnswer(c, req, now)
		updated, _ := cloneJSON(c)

		// Record the answer in the board conversation too.
		ns.Conversation = append(ns.Conversation, session.ConversationEntry{
			ID:             fmt.Sprintf("dec-ans-%s", c.CardID),
			TimelineSeq:    nextTimelineSeq(ns.Conversation),
			Epoch:          ns.CurrentEpoch,
			Kind:           session.ConversationKindDecisionResponse,
			CardID:         c.CardID,
			SelectedOption: req.SelectedOption,
			Text:           req.AnswerText,
			CreatedAt:      now,
		})

		nextNodeStatus := ns.Status
		if !hasPendingCard(ns.DecisionCards) && !req.RunPaused {
			ns.Status = run.StatusRunning
			nextNodeStatus = run.StatusRunning
			b.setSummaryStatusLocked(st, nodeAddr, run.StatusRunning)
		}
		return updated, ns.CurrentEpoch, nextNodeStatus, true
	}
	return nil, 0, "", false
}

func (b *DemoBackend) answerTrapDecisionLocked(st *run.GetRunStateResp, nodeAddr string, req *run.SubmitDecisionReq, now time.Time) (*run.DecisionCard, uint64, run.NodeStatus, bool) {
	for i := range st.TrapDecisions {
		c := &st.TrapDecisions[i]
		if c.Status != run.DecisionStatusPending {
			continue
		}
		if req.CardID != "" && c.CardID != req.CardID {
			continue
		}
		if nodeAddr != "" && c.NodeAddr != nodeAddr {
			continue
		}
		applyDecisionAnswer(c, req, now)
		updated, _ := cloneJSON(c)
		b.setSummaryStatusLocked(st, c.NodeAddr, run.StatusSucceeded)
		return updated, 1, run.StatusSucceeded, true
	}
	return nil, 0, "", false
}

func (b *DemoBackend) setSummaryStatusLocked(st *run.GetRunStateResp, nodeAddr string, status run.NodeStatus) {
	for i := range st.Nodes {
		if st.Nodes[i].CanonicalAddress == nodeAddr || st.Nodes[i].Address == nodeAddr {
			st.Nodes[i].Status = status
			return
		}
	}
}

func (b *DemoBackend) recomputeRunStatusLocked(st *run.GetRunStateResp) run.RunStatus {
	hasWaiting := false
	hasRunning := false
	hasFailed := false
	for _, n := range st.Nodes {
		switch n.Status {
		case run.StatusWaitingHuman:
			hasWaiting = true
		case run.StatusRunning, run.StatusQueuedSlot, run.StatusArmed, run.StatusPending:
			hasRunning = true
		case run.StatusFailed:
			hasFailed = true
		}
	}
	if hasWaiting {
		return run.RunStatusWaitingHuman
	}
	if hasRunning {
		return run.RunStatusRunning
	}
	if hasFailed {
		return run.RunStatusFailed
	}
	return run.RunStatusSucceeded
}

func hasPendingCard(cards []run.DecisionCard) bool {
	for _, c := range cards {
		if c.Status == run.DecisionStatusPending {
			return true
		}
	}
	return false
}

func nextTimelineSeq(entries []session.ConversationEntry) uint64 {
	var maxSeq uint64
	for _, e := range entries {
		if e.TimelineSeq > maxSeq {
			maxSeq = e.TimelineSeq
		}
	}
	return maxSeq + 1
}

// --- ConfigActor methods (Envs, Secrets, Vars) ---

func (b *DemoBackend) PreflightCheck(_ context.Context, _ *config.PreflightCheckReq) (*config.PreflightCheckResp, error) {
	return &config.PreflightCheckResp{OK: true}, nil
}

func (b *DemoBackend) UpsertConfig(_ context.Context, req *config.UpsertEntriesReq) (*config.UpsertEntriesResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	var updated []string
	for _, e := range req.Entries {
		k := scopeKey(req.Scope, req.Namespace, req.RunID, e.Name)
		if e.IsSecret {
			delete(b.envs, k)
			b.secrets[k] = config.SecretMeta{
				Name:      e.Name,
				Scope:     req.Scope,
				Namespace: config.NormalizeNamespace(req.Namespace),
				RunID:     req.RunID,
				UpdatedAt: now,
			}
		} else {
			delete(b.secrets, k)
			b.envs[k] = config.EnvEntry{
				Name:      e.Name,
				Value:     e.Value,
				Scope:     req.Scope,
				Namespace: config.NormalizeNamespace(req.Namespace),
				RunID:     req.RunID,
				UpdatedAt: now,
			}
		}
		updated = append(updated, e.Name)
	}
	sort.Strings(updated)
	return &config.UpsertEntriesResp{Updated: updated}, nil
}

func (b *DemoBackend) DeleteConfig(_ context.Context, req *config.DeleteEntryReq) (*config.DeleteEntryResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := scopeKey(req.Scope, req.Namespace, req.RunID, req.Name)
	_, okEnv := b.envs[k]
	_, okSec := b.secrets[k]
	delete(b.envs, k)
	delete(b.secrets, k)
	return &config.DeleteEntryResp{Deleted: okEnv || okSec}, nil
}

func (b *DemoBackend) ListConfig(_ context.Context, req *config.ListMetadataReq) (*config.ListMetadataResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ns := config.NormalizeNamespace(req.Namespace)
	envs := make([]config.EnvEntry, 0)
	secrets := make([]config.SecretMeta, 0)
	for _, e := range b.envs {
		if e.Scope == req.Scope && (req.Scope == config.ScopeGlobal || e.Namespace == ns) && e.RunID == req.RunID {
			envs = append(envs, e)
		}
	}
	for _, s := range b.secrets {
		if s.Scope == req.Scope && (req.Scope == config.ScopeGlobal || s.Namespace == ns) && s.RunID == req.RunID {
			secrets = append(secrets, s)
		}
	}
	sort.Slice(envs, func(i, j int) bool { return envs[i].Name < envs[j].Name })
	sort.Slice(secrets, func(i, j int) bool { return secrets[i].Name < secrets[j].Name })
	return &config.ListMetadataResp{
		Scope:     req.Scope,
		Namespace: ns,
		RunID:     req.RunID,
		Envs:      envs,
		Secrets:   secrets,
	}, nil
}

func (b *DemoBackend) DeleteRunScope(_ context.Context, runID string) (*config.DeleteRunScopeResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	deleted := 0
	for k, e := range b.envs {
		if e.Scope == config.ScopeRun && e.RunID == runID {
			delete(b.envs, k)
			deleted++
		}
	}
	for k, s := range b.secrets {
		if s.Scope == config.ScopeRun && s.RunID == runID {
			delete(b.secrets, k)
			deleted++
		}
	}
	return &config.DeleteRunScopeResp{DeletedCount: deleted}, nil
}

func (b *DemoBackend) ListVars(_ context.Context, req *config.ListVarsReq) (*config.ListVarsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ns := config.NormalizeNamespace(req.Namespace)
	prefix := string(req.Scope) + "|" + ns + "|" + req.RunID + "|"
	out := make([]config.VarEntryView, 0)
	for k, v := range b.vars {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		name := strings.TrimPrefix(k, prefix)
		var val json.RawMessage
		if !v.Sensitive {
			val = append(json.RawMessage(nil), v.Value...)
		}
		out = append(out, config.VarEntryView{
			Name:      name,
			Value:     val,
			Sensitive: v.Sensitive,
			IsSet:     true,
			Scope:     req.Scope,
			Namespace: ns,
			RunID:     req.RunID,
			UpdatedAt: v.UpdatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return &config.ListVarsResp{
		Scope:     req.Scope,
		Namespace: ns,
		RunID:     req.RunID,
		Vars:      out,
	}, nil
}

func (b *DemoBackend) UpsertVars(_ context.Context, req *config.UpsertVarsReq) (*config.UpsertVarsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	updated := make([]string, 0, len(req.Entries))
	for _, e := range req.Entries {
		k := scopeKey(req.Scope, req.Namespace, req.RunID, e.Name)
		b.vars[k] = storedConfigVar{
			Value:     append(json.RawMessage(nil), e.Value...),
			Sensitive: e.Sensitive,
			UpdatedAt: now,
		}
		updated = append(updated, e.Name)
	}
	sort.Strings(updated)
	return &config.UpsertVarsResp{Updated: updated}, nil
}

func (b *DemoBackend) DeleteVar(_ context.Context, req *config.DeleteVarReq) (*config.DeleteVarResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := scopeKey(req.Scope, req.Namespace, req.RunID, req.Name)
	_, ok := b.vars[k]
	delete(b.vars, k)
	return &config.DeleteVarResp{Deleted: ok}, nil
}

func (b *DemoBackend) ResolveVarsForPlan(_ context.Context, req *config.ResolveVarsForPlanReq) (*config.ResolveVarsForPlanResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	values := make(map[string]json.RawMessage)
	sources := make(map[string]config.Scope)
	sensSet := make(map[string]struct{})
	ns := config.NormalizeNamespace(req.Namespace)

	applyPrefix := func(scope config.Scope, prefix string) {
		for k, v := range b.vars {
			if !strings.HasPrefix(k, prefix) {
				continue
			}
			name := strings.TrimPrefix(k, prefix)
			values[name] = append(json.RawMessage(nil), v.Value...)
			sources[name] = scope
			if v.Sensitive {
				sensSet[name] = struct{}{}
			}
		}
	}
	applyPrefix(config.ScopeGlobal, string(config.ScopeGlobal)+"|"+config.DefaultNamespace+"||")
	applyPrefix(config.ScopeNamespace, string(config.ScopeNamespace)+"|"+ns+"||")
	if req.RunID != "" {
		applyPrefix(config.ScopeRun, string(config.ScopeRun)+"|"+ns+"|"+req.RunID+"|")
	}
	sens := make([]string, 0, len(sensSet))
	for name := range sensSet {
		sens = append(sens, name)
	}
	sort.Strings(sens)
	return &config.ResolveVarsForPlanResp{
		Values:         values,
		SensitiveNames: sens,
		SourceScopes:   sources,
	}, nil
}

// ActiveRunningTargets returns (runID, nodeAddr, epoch) pairs for currently RUNNING nodes so the
// live-log ticker can emit realistic incremental WebSocket frames.
func (b *DemoBackend) ActiveRunningTargets() []runningLogTarget {
	b.mu.Lock()
	defer b.mu.Unlock()
	var targets []runningLogTarget
	for _, st := range b.runs {
		if st.ManualPaused || st.Status == run.RunStatusPaused {
			continue
		}
		for _, n := range st.Nodes {
			if n.Status == run.StatusRunning {
				addr := n.CanonicalAddress
				if addr == "" {
					addr = n.Address
				}
				targets = append(targets, runningLogTarget{
					RunID:    st.RunID,
					NodeAddr: addr,
					Epoch:    n.CurrentEpoch,
				})
			}
		}
	}
	return targets
}

type runningLogTarget struct {
	RunID    string
	NodeAddr string
	Epoch    uint64
}
