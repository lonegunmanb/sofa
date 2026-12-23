package run_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/golden"
	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/diverge"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const (
	shaBase   = "1111111111111111111111111111111111111111"
	shaW1     = "2222222222222222222222222222222222222222"
	shaW2     = "3333333333333333333333333333333333333333"
	shaW3     = "4444444444444444444444444444444444444444"
	shaMerge  = "5555555555555555555555555555555555555555"
	shaRew    = "6666666666666666666666666666666666666666"
	shaMerge2 = "7777777777777777777777777777777777777777"
	// shaPR is the commit a trap merges a PR into: a real SHA because a pinned baseline is
	// anchored in the git.Ledger, which rejects anything that is not 40 lowercase hex characters.
	shaPR = "8888888888888888888888888888888888888888"
)

type memoryStateManager struct {
	mu        sync.Mutex
	persisted map[string][]byte
	staged    map[string]stagedEntry
	// getHook, when set, observes each successfully decoded reply (including the hydrated pointer the
	// caller supplied), so tests can prove a record was never mutated in memory.
	getHook func(stateName string, reply any)
	// saveHook, when set, can reject a staged write to reproduce a transient state-store failure.
	saveHook func(stateName string, data []byte) error
	// postSaveHook, when set, observes a committed write and may still return an error to
	// reproduce a store whose response failed after the transaction became durable.
	postSaveHook func(stateName string, data []byte) error
}

type stagedEntry struct {
	remove bool
	data   []byte
}

func newMemoryStateManager() *memoryStateManager {
	return &memoryStateManager{
		persisted: make(map[string][]byte),
		staged:    make(map[string]stagedEntry),
	}
}

func (m *memoryStateManager) Add(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.staged[stateName]; ok {
		return fmt.Errorf("duplicate staged key %q", stateName)
	}
	if _, ok := m.persisted[stateName]; ok {
		return fmt.Errorf("duplicate persisted key %q", stateName)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.staged[stateName] = stagedEntry{data: raw}
	return nil
}

func (m *memoryStateManager) Get(_ context.Context, stateName string, reply any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var err error
	if entry, ok := m.staged[stateName]; ok {
		if entry.remove {
			return fmt.Errorf("state %q marked for removal", stateName)
		}
		err = json.Unmarshal(entry.data, reply)
	} else {
		raw, ok := m.persisted[stateName]
		if !ok {
			return fmt.Errorf("state %q not found", stateName)
		}
		err = json.Unmarshal(raw, reply)
	}
	if err == nil && m.getHook != nil {
		m.getHook(stateName, reply)
	}
	return err
}

func (m *memoryStateManager) Set(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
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
	if m.saveHook != nil {
		for k, entry := range m.staged {
			if entry.remove {
				continue
			}
			if err := m.saveHook(k, append([]byte(nil), entry.data...)); err != nil {
				// Mirror the production cached state manager: a rejected Save leaves the staged
				// value readable through Get until Flush or a later successful Save.
				return err
			}
		}
	}
	committed := make(map[string][]byte, len(m.staged))
	for k, entry := range m.staged {
		if entry.remove {
			delete(m.persisted, k)
		} else {
			m.persisted[k] = append([]byte(nil), entry.data...)
			committed[k] = append([]byte(nil), entry.data...)
		}
	}
	m.staged = make(map[string]stagedEntry)
	if m.postSaveHook != nil {
		for k, data := range committed {
			if err := m.postSaveHook(k, data); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *memoryStateManager) Flush(_ context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = make(map[string]stagedEntry)
}

type fakeNodeRecord struct {
	epoch        uint64
	status       run.NodeStatus
	lastReq      *run.StartOrResumeReq
	startCalls   int
	startEpochs  []uint64
	pauseCalls   []run.PauseNodeReq
	advanceCalls []run.AdvanceForReworkReq
	resetCalls   []run.ResetForRerunReq
	cards        []run.DecisionCard
	seedCalls    []run.SeedReusedNodeReq
	afterSteps   []run.NodeAfterStepRecord
}

type fakeNodeController struct {
	mu              sync.Mutex
	records         map[string]*fakeNodeRecord
	startStatus     run.NodeStatus
	advanceFailures int
	// seedHook injects SeedReusedNode behaviour per attempt: a non-nil error simulates an RPC
	// failure and a non-nil response simulates a refusal (Accepted=false at a given epoch).
	seedHook     func(runID, addr string, attempt int) (*run.SeedReusedNodeResp, error)
	seedAttempts map[string]int
	// onResetForRerun observes RunActor-persisted state at the moment ResetForRerun is called,
	// i.e. after the cascade reset and before the follow-up Reconcile can re-derive any field.
	onResetForRerun func(runID, addr string)
}

func newFakeNodeController() *fakeNodeController {
	return &fakeNodeController{records: make(map[string]*fakeNodeRecord)}
}

func (f *fakeNodeController) key(runID, addr string) string {
	return runID + "::" + addr
}

func (f *fakeNodeController) getOrInit(runID, addr string) *fakeNodeRecord {
	k := f.key(runID, addr)
	rec, ok := f.records[k]
	if !ok {
		rec = &fakeNodeRecord{epoch: 1, status: run.StatusPending}
		f.records[k] = rec
	}
	return rec
}

func (f *fakeNodeController) StartOrResume(_ context.Context, runID, canonicalNodeAddr string, req *run.StartOrResumeReq) (*run.StartOrResumeResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	if rec.status == run.StatusPaused || rec.status == run.StatusFailed || rec.status == run.StatusWaitingHuman {
		rec.epoch++
	}
	status := run.StatusRunning
	if f.startStatus != "" {
		status = f.startStatus
	}
	rec.status = status
	rec.lastReq = req
	rec.startCalls++
	rec.startEpochs = append(rec.startEpochs, rec.epoch)
	return &run.StartOrResumeResp{
		Accepted: true,
		Epoch:    rec.epoch,
		Status:   status,
	}, nil
}

func (f *fakeNodeController) SeedReusedNode(_ context.Context, runID, canonicalNodeAddr string, req *run.SeedReusedNodeReq) (*run.SeedReusedNodeResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seedAttempts == nil {
		f.seedAttempts = make(map[string]int)
	}
	attemptKey := f.key(runID, canonicalNodeAddr)
	f.seedAttempts[attemptKey]++
	if f.seedHook != nil {
		resp, err := f.seedHook(runID, canonicalNodeAddr, f.seedAttempts[attemptKey])
		if err != nil {
			return nil, err
		}
		if resp != nil {
			return resp, nil
		}
	}
	rec := f.getOrInit(runID, canonicalNodeAddr)
	if len(rec.seedCalls) > 0 {
		return &run.SeedReusedNodeResp{AlreadySeeded: true, Epoch: rec.epoch, Status: rec.status}, nil
	}
	rec.seedCalls = append(rec.seedCalls, *req)
	rec.status = run.StatusSucceeded
	return &run.SeedReusedNodeResp{Seeded: true, Epoch: rec.epoch, Status: run.StatusSucceeded}, nil
}

// seedAttemptCount reports how many SeedReusedNode RPCs reached a node.
func (f *fakeNodeController) seedAttemptCount(runID, addr string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seedAttempts[f.key(runID, addr)]
}

func (f *fakeNodeController) PauseNode(_ context.Context, runID, canonicalNodeAddr string, req *run.PauseNodeReq) (*run.PauseNodeResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	rec.pauseCalls = append(rec.pauseCalls, *req)
	if req.Force {
		if rec.status == run.StatusRunning || rec.status == run.StatusQueuedSlot {
			rec.epoch++
		}
		rec.status = run.StatusPaused
		return &run.PauseNodeResp{
			Paused:        true,
			Epoch:         rec.epoch,
			Status:        rec.status,
			AbortedWorker: true,
		}, nil
	}
	if rec.status == run.StatusRunning {
		// Slice 162: a non-forced pause on a RUNNING node keeps the worker alive and reports a
		// pending cooperative pause instead of flipping the node to PAUSED.
		return &run.PauseNodeResp{
			Paused:       false,
			PausePending: true,
			Epoch:        rec.epoch,
			Status:       rec.status,
		}, nil
	}
	if rec.status == run.StatusQueuedSlot || rec.status == run.StatusPending {
		rec.status = run.StatusPaused
	}
	return &run.PauseNodeResp{
		Paused: true,
		Epoch:  rec.epoch,
		Status: rec.status,
	}, nil
}

func (f *fakeNodeController) AdvanceForRework(_ context.Context, runID, canonicalNodeAddr string, req *run.AdvanceForReworkReq) (*run.AdvanceForReworkResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	rec.advanceCalls = append(rec.advanceCalls, *req)
	if f.advanceFailures > 0 {
		f.advanceFailures--
		return nil, errors.New("injected advance failure")
	}
	rec.epoch++
	rec.status = run.StatusPending
	return &run.AdvanceForReworkResp{
		Epoch:  rec.epoch,
		Status: run.StatusPending,
	}, nil
}

func (f *fakeNodeController) ResetForRerun(_ context.Context, runID, canonicalNodeAddr string, req *run.ResetForRerunReq) (*run.ResetForRerunResp, error) {
	f.mu.Lock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	rec.epoch++
	rec.status = run.StatusPending
	rec.resetCalls = append(rec.resetCalls, *req)
	epoch, hook := rec.epoch, f.onResetForRerun
	f.mu.Unlock()
	if hook != nil {
		hook(runID, canonicalNodeAddr)
	}
	return &run.ResetForRerunResp{
		Epoch:  epoch,
		Status: run.StatusPending,
	}, nil
}

func (f *fakeNodeController) GetNodeState(_ context.Context, runID, canonicalNodeAddr string) (*run.GetNodeStateResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	return &run.GetNodeStateResp{
		RunID:         runID,
		NodeAddr:      canonicalNodeAddr,
		CurrentEpoch:  rec.epoch,
		Status:        rec.status,
		DecisionCards: slices.Clone(rec.cards),
	}, nil
}

func (f *fakeNodeController) RecordAfterSteps(_ context.Context, runID, canonicalNodeAddr string, req *run.RecordAfterStepsReq) (*run.RecordAfterStepsResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	rec.afterSteps = slices.Clone(req.AfterSteps)
	return &run.RecordAfterStepsResp{Recorded: len(rec.afterSteps), Status: rec.status}, nil
}

func (f *fakeNodeController) RaiseTrapDecision(_ context.Context, runID, canonicalNodeAddr string, req *run.RaiseTrapDecisionReq) (*run.RaiseTrapDecisionResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	for i := range rec.cards {
		if rec.cards[i].CardID == req.CardID && rec.cards[i].Status == run.DecisionStatusPending {
			return &run.RaiseTrapDecisionResp{
				Accepted: true,
				Card:     rec.cards[i],
				Epoch:    rec.epoch,
				Status:   rec.status,
			}, nil
		}
	}
	card := run.DecisionCard{
		CardID:      req.CardID,
		Kind:        run.DecisionKindTrapHuman,
		Status:      run.DecisionStatusPending,
		Question:    req.Prompt,
		Context:     req.Context,
		TrapType:    req.TrapType,
		TrapName:    req.TrapName,
		CommitSHA:   req.CommitSHA,
		Artifacts:   slices.Clone(req.Artifacts),
		ArtifactIDs: slices.Clone(req.ArtifactIDs),
		TrapOptions: slices.Clone(req.TrapOptions),
		Epoch:       rec.epoch,
	}
	rec.cards = append(rec.cards, card)
	rec.status = run.StatusWaitingHuman
	return &run.RaiseTrapDecisionResp{
		Accepted: true,
		Card:     card,
		Epoch:    rec.epoch,
		Status:   run.StatusWaitingHuman,
	}, nil
}

// afterStepsMirror returns the read-model mirror recorded for one node.
func (f *fakeNodeController) afterStepsMirror(runID, addr string) []run.NodeAfterStepRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, addr)
	return slices.Clone(rec.afterSteps)
}

func (f *fakeNodeController) snapshot(runID, addr string) fakeNodeRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, addr)
	cp := *rec
	cp.pauseCalls = slices.Clone(rec.pauseCalls)
	cp.startEpochs = slices.Clone(rec.startEpochs)
	cp.advanceCalls = slices.Clone(rec.advanceCalls)
	cp.resetCalls = slices.Clone(rec.resetCalls)
	cp.seedCalls = slices.Clone(rec.seedCalls)
	cp.afterSteps = slices.Clone(rec.afterSteps)
	cp.cards = slices.Clone(rec.cards)
	return cp
}

// fakeNibTaskClient is a test-boundary adapter that keeps the legacy behavior tests meaningful
// after RunActor routes every task control through nib/client. It translates TaskSpecs back to
// the fake NodeController surface instead of reintroducing a production legacy switch.
type fakeNibTaskClient struct {
	ctrl run.NodeController
	mu   sync.Mutex
	reqs map[string]*run.StartOrResumeReq
	stat map[string]model.TaskStatus
}

var compatNibClients sync.Map

func newCompatNibClient(ctrl run.NodeController) run.NibTaskClient {
	if ctrl == nil {
		return &fakeNibTaskClient{reqs: make(map[string]*run.StartOrResumeReq), stat: make(map[string]model.TaskStatus)}
	}
	client := &fakeNibTaskClient{ctrl: ctrl, reqs: make(map[string]*run.StartOrResumeReq), stat: make(map[string]model.TaskStatus)}
	actual, _ := compatNibClients.LoadOrStore(ctrl, client)
	return actual.(*fakeNibTaskClient)
}

func withCompatNibClient(opts run.RunOptions) run.RunOptions {
	if opts.NibClient == nil && opts.NibBridge == nil && opts.NodeController != nil {
		opts.NibClient = newCompatNibClient(opts.NodeController)
	}
	return opts
}

func (f *fakeNibTaskClient) SubmitTask(ctx context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	req, err := startReqFromTaskSpec(spec)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.reqs[spec.TaskID] = req
	f.mu.Unlock()
	resp, err := f.ctrl.StartOrResume(ctx, req.RunID, req.NodeAddr, req)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}
	respTask := &task.SubmitTaskResp{
		Accepted:   resp.Accepted,
		TaskID:     spec.TaskID,
		Generation: spec.Generation,
		Status:     taskStatusFromNode(resp.Status),
		Reason:     resp.ErrorMessage,
	}
	f.mu.Lock()
	f.stat[spec.TaskID] = respTask.Status
	f.mu.Unlock()
	return respTask, nil
}

func (f *fakeNibTaskClient) GetTask(_ context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	status, ok := f.stat[taskID]
	if !ok {
		return &task.GetTaskResp{Found: false, Reason: "NOT_FOUND"}, nil
	}
	return &task.GetTaskResp{Found: true, Generation: generation, Status: status}, nil
}

func (f *fakeNibTaskClient) PauseTask(ctx context.Context, req task.PauseTaskReq) (*task.PauseTaskResp, error) {
	startReq, ok := f.lookupReq(req.TaskID)
	if !ok {
		return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused}, nil
	}
	resp, err := f.ctrl.PauseNode(ctx, startReq.RunID, startReq.NodeAddr, &run.PauseNodeReq{
		Reason: req.Reason,
		Force:  false,
	})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused}, nil
	}
	status := taskStatusFromNode(resp.Status)
	if resp.PausePending {
		status = model.TaskStatusPausing
	} else if resp.Paused {
		status = model.TaskStatusPaused
	}
	f.mu.Lock()
	f.stat[req.TaskID] = status
	f.mu.Unlock()
	return &task.PauseTaskResp{Accepted: true, Status: status}, nil
}

func (f *fakeNibTaskClient) ResumeTask(ctx context.Context, req task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	startReq, ok := f.lookupReq(req.TaskID)
	if !ok {
		return &task.ResumeTaskResp{Accepted: false, Status: model.TaskStatusPaused, Reason: "task not found"}, nil
	}
	resp, err := f.ctrl.StartOrResume(ctx, startReq.RunID, startReq.NodeAddr, startReq)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return &task.ResumeTaskResp{Accepted: false}, nil
	}
	resumeResp := &task.ResumeTaskResp{
		Accepted: resp.Accepted,
		Status:   taskStatusFromNode(resp.Status),
		Reason:   resp.ErrorMessage,
	}
	f.mu.Lock()
	f.stat[req.TaskID] = resumeResp.Status
	f.mu.Unlock()
	return resumeResp, nil
}

func (f *fakeNibTaskClient) CancelTask(ctx context.Context, req task.CancelTaskReq) (*task.CancelTaskResp, error) {
	startReq, ok := f.lookupReq(req.TaskID)
	if !ok {
		return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
	}
	_, err := f.ctrl.PauseNode(ctx, startReq.RunID, startReq.NodeAddr, &run.PauseNodeReq{
		Reason: req.Reason,
		Force:  true,
	})
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.stat[req.TaskID] = model.TaskStatusCanceled
	f.mu.Unlock()
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (f *fakeNibTaskClient) lookupReq(taskID string) (*run.StartOrResumeReq, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req, ok := f.reqs[taskID]
	return req, ok
}

func startReqFromTaskSpec(spec model.TaskSpec) (*run.StartOrResumeReq, error) {
	payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
	if err != nil {
		return nil, err
	}
	workerRaw, err := json.Marshal(payload.Worker)
	if err != nil {
		return nil, err
	}
	envKeys := make([]string, 0, len(spec.SecretRefs))
	for _, ref := range spec.SecretRefs {
		envKeys = append(envKeys, ref.Name)
	}
	planKey, planSHA := taskSpecPlanArchive(spec.Inputs)
	return &run.StartOrResumeReq{
		RunID:           payload.RunID,
		NodeAddr:        payload.NodeAddr,
		RequiredEnvKeys: envKeys,
		Auth: git.AuthConfig{
			TokenRef:  payload.Auth.TokenRef,
			SSHKeyRef: payload.Auth.SSHKeyRef,
		},
		RepoURL:        payload.RepoURL,
		BasedSource:    payload.BasedSource,
		BaseAnchorRef:  git.BaseBranchName(payload.RunID, payload.NodeAddr),
		BaseSHA:        payload.BaseSHA,
		Worker:         workerRaw,
		SystemPrompt:   payload.SystemPrompt,
		Prompt:         payload.Prompt,
		QCPrompt:       payload.QCPrompt,
		Sandboxes:      payload.Sandboxes,
		Harnesses:      payload.Harnesses,
		ModelProviders: payload.ModelProviders,
		MCPServers:     payload.MCPServers,
		MCPResources:   payload.MCPResources,
		Tools:          payload.Tools,
		ToolEnvs:       payload.ToolEnvs,
		Imports:        payload.Imports,
		PlanBlobKey:    planKey,
		PlanSHA256:     planSHA,
		BundlePath:     payload.BundleDir,
	}, nil
}

func taskSpecPlanArchive(inputs []model.ArtifactRef) (string, string) {
	for _, input := range inputs {
		if strings.TrimSpace(input.Name) == "plan" {
			return strings.TrimSpace(input.BlobKey), strings.TrimSpace(input.Digest)
		}
	}
	return "", ""
}

func taskStatusFromNode(status run.NodeStatus) model.TaskStatus {
	switch status {
	case run.StatusQueuedSlot:
		return model.TaskStatusQueued
	case run.StatusRunning:
		return model.TaskStatusRunning
	case run.StatusPaused:
		return model.TaskStatusPaused
	case run.StatusWaitingHuman:
		return model.TaskStatusWaitingHuman
	case run.StatusSucceeded:
		return model.TaskStatusSucceeded
	case run.StatusFailed:
		return model.TaskStatusFailed
	default:
		return model.TaskStatusQueued
	}
}

type fakeMergeController struct {
	mu            sync.Mutex
	enqueued      []merge.EnqueueCandidateReq
	cancelCalls   []merge.CancelByRunReq
	recoverCalls  []mergeRecoverCall
	targetStates  map[string]*merge.GetMergeStateResp
	enqueueHook   func(req merge.EnqueueCandidateReq) (*merge.EnqueueCandidateResp, error, bool)
	enqueueCalls  int
	getStateCalls int
	getStateHook  func()
}

type mergeRecoverCall struct {
	repoURL      string
	targetBranch string
	req          merge.RecoverReq
}

func newFakeMergeController() *fakeMergeController {
	return &fakeMergeController{targetStates: make(map[string]*merge.GetMergeStateResp)}
}

func (f *fakeMergeController) EnqueueCandidate(_ context.Context, repoURL, effectiveTargetBranch string, req *merge.EnqueueCandidateReq) (*merge.EnqueueCandidateResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enqueueCalls++
	if f.enqueueHook != nil {
		if resp, err, handled := f.enqueueHook(*req); handled {
			return resp, err
		}
	}
	for _, prev := range f.enqueued {
		if prev.RunID == req.RunID &&
			prev.MergeNodeAddr == req.MergeNodeAddr &&
			prev.MergeEpoch == req.MergeEpoch &&
			prev.SourceNodeAddr == req.SourceNodeAddr &&
			prev.SourceEpoch == req.SourceEpoch {
			return &merge.EnqueueCandidateResp{
				Accepted:     true,
				Deduplicated: true,
				Ticket: merge.CandidateTicket{
					RequestID:       fmt.Sprintf("req-%s-e%d", req.SourceNodeAddr, req.SourceEpoch),
					RunID:           req.RunID,
					MergeNodeAddr:   req.MergeNodeAddr,
					MergeEpoch:      req.MergeEpoch,
					SourceNodeAddr:  req.SourceNodeAddr,
					SourceEpoch:     req.SourceEpoch,
					TargetBranch:    effectiveTargetBranch,
					CandidateBranch: req.CandidateBranch,
					Status:          merge.TicketStatusPending,
				},
			}, nil
		}
	}
	f.enqueued = append(f.enqueued, *req)
	return &merge.EnqueueCandidateResp{
		Accepted: true,
		Ticket: merge.CandidateTicket{
			RequestID:       fmt.Sprintf("req-%s-e%d", req.SourceNodeAddr, req.SourceEpoch),
			RunID:           req.RunID,
			MergeNodeAddr:   req.MergeNodeAddr,
			MergeEpoch:      req.MergeEpoch,
			SourceNodeAddr:  req.SourceNodeAddr,
			SourceEpoch:     req.SourceEpoch,
			TargetBranch:    effectiveTargetBranch,
			CandidateBranch: req.CandidateBranch,
			Status:          merge.TicketStatusPending,
		},
	}, nil
}

func (f *fakeMergeController) CancelByRun(_ context.Context, _, _ string, req *merge.CancelByRunReq) (*merge.CancelByRunResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelCalls = append(f.cancelCalls, *req)
	return &merge.CancelByRunResp{CancelledPending: 1}, nil
}

func (f *fakeMergeController) Recover(_ context.Context, repoURL, effectiveTargetBranch string, req *merge.RecoverReq) (*merge.RecoverResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recoverCalls = append(f.recoverCalls, mergeRecoverCall{repoURL: repoURL, targetBranch: effectiveTargetBranch, req: *req})
	return &merge.RecoverResp{Repaired: true}, nil
}

func (f *fakeMergeController) GetMergeState(_ context.Context, repoURL, effectiveTargetBranch string) (*merge.GetMergeStateResp, error) {
	var hook func()
	func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.getStateCalls++
		hook = f.getStateHook
	}()

	if hook != nil {
		hook()
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	k := git.NormalizeRepoURL(repoURL) + "\x00" + effectiveTargetBranch
	if st, ok := f.targetStates[k]; ok {
		return st, nil
	}
	return &merge.GetMergeStateResp{RepoURL: repoURL, TargetBranch: effectiveTargetBranch}, nil
}

func (f *fakeMergeController) enqueueCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enqueueCalls
}

func (f *fakeMergeController) getStateCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getStateCalls
}

func (f *fakeMergeController) setGetStateHook(hook func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getStateHook = hook
}

func (f *fakeMergeController) enqueuedSnapshots() []merge.EnqueueCandidateReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.enqueued)
}

func (f *fakeMergeController) cancelSnapshots() []merge.CancelByRunReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cancelCalls)
}

func (f *fakeMergeController) recoverSnapshots() []mergeRecoverCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.recoverCalls)
}

type fakeGitAdapter struct {
	mu              sync.Mutex
	branchSHAs      map[string]string
	resolveFailures map[string]int
	anchorFailures  map[string]int
	deletedBranches []git.BranchTarget
	pushedCommits   []string
	resolvedRefs    []string
	anchors         []string
	anchorAuths     []git.AuthConfig
	anchorExpected  []string
	anchorErr       error
	anchorGate      chan struct{}
	// anchorHold lets a test block one specific publication (by target commit and/or branch) while
	// every other publication proceeds, so a crash window can be reproduced without stalling the
	// publications the fixture needs first.
	anchorHold func(commitSHA, targetBranch string) (chan struct{}, bool)
	// deleteGate blocks DeleteRemoteBranch until closed, so an async delete can be observed while
	// cleanup is still in flight. deleteAttempts counts every attempt (including failed ones) and
	// deleteFailures makes the next N attempts fail without deleting anything.
	deleteGate     chan struct{}
	deleteAttempts int
	deleteFailures int
	// readErr makes BranchContainsSHA fail, modelling an unreadable remote during
	// a publication confirmation window.
	readErr error
}

func newFakeGitAdapter() *fakeGitAdapter {
	return &fakeGitAdapter{
		branchSHAs:      make(map[string]string),
		resolveFailures: make(map[string]int),
		anchorFailures:  make(map[string]int),
	}
}

func (g *fakeGitAdapter) ResolveBranchSHA(_ context.Context, repoURL, branch string, _ git.AuthConfig) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.resolvedRefs = append(g.resolvedRefs, repoURL+" "+branch)
	if g.consumeFailureLocked(g.resolveFailures, repoURL+"\x00"+branch) {
		return "", errors.New("remote ref temporarily unavailable")
	}
	if sha, ok := g.branchSHAs[repoURL+"\x00"+branch]; ok {
		return sha, nil
	}
	if sha, ok := g.branchSHAs[branch]; ok {
		return sha, nil
	}
	return shaBase, nil
}

func (g *fakeGitAdapter) consumeFailureLocked(failures map[string]int, key string) bool {
	n := failures[key]
	if n <= 0 {
		return false
	}
	if n == 1 {
		delete(failures, key)
	} else {
		failures[key] = n - 1
	}
	return true
}

func (g *fakeGitAdapter) failResolveOnce(repoURL, branch string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.resolveFailures[repoURL+"\x00"+branch] = 1
}

func (g *fakeGitAdapter) failAnchorOnce(repoURL, targetBranch string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.anchorFailures[repoURL+"\x00"+targetBranch] = 1
}

func (g *fakeGitAdapter) PrepareWorkspace(_ context.Context, _, _, _, destDir string, _ git.AuthConfig) error {
	return os.MkdirAll(destDir, 0o755)
}
func (g *fakeGitAdapter) HeadSHA(_ context.Context, _ string) (string, error) { return shaBase, nil }
func (g *fakeGitAdapter) StatusPaths(_ context.Context, _ string) ([]git.ChangedPath, error) {
	return nil, nil
}
func (g *fakeGitAdapter) RevertPaths(_ context.Context, _ string, _ []string) error { return nil }
func (g *fakeGitAdapter) CommitAllAndPush(_ context.Context, _, _, _, _ string, _ git.AuthConfig) (string, bool, error) {
	return shaBase, false, nil
}
func (g *fakeGitAdapter) PushCommit(_ context.Context, _, _, remoteBranch, commitSHA, _ string, _ git.AuthConfig) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pushedCommits = append(g.pushedCommits, remoteBranch+"@"+commitSHA)
	return nil
}
func (g *fakeGitAdapter) BranchContainsSHA(_ context.Context, repoURL, remoteBranch, targetSHA string, _ git.AuthConfig) (string, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.readErr != nil {
		return "", false, g.readErr
	}
	sha := g.branchSHAs[repoURL+"\x00"+remoteBranch]
	return sha, sha != "" && sha == targetSHA, nil
}

func (g *fakeGitAdapter) setReadErr(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.readErr = err
}
func (g *fakeGitAdapter) SquashCommitsSinceBase(_ context.Context, _, baseSHA, headSHA, _ string) (string, bool, error) {
	if baseSHA == headSHA {
		return baseSHA, false, nil
	}
	return headSHA, true, nil
}
func (g *fakeGitAdapter) DeleteRemoteBranch(ctx context.Context, repoURL, remoteBranch string, _ git.AuthConfig) error {
	var (
		gate       chan struct{}
		shouldFail bool
	)
	func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		gate = g.deleteGate
		g.deleteAttempts++
		shouldFail = g.deleteFailures > 0
		if shouldFail {
			g.deleteFailures--
		}
	}()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if shouldFail {
		return errors.New("fake remote branch deletion failure")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deletedBranches = append(g.deletedBranches, git.BranchTarget{RepoURL: repoURL, Branch: remoteBranch})
	delete(g.branchSHAs, repoURL+"\x00"+remoteBranch)
	delete(g.branchSHAs, remoteBranch)
	return nil
}

// setDeleteGate makes every following remote branch deletion block until the gate is closed.
func (g *fakeGitAdapter) setDeleteGate(gate chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deleteGate = gate
}

// setDeleteFailures makes the next n remote branch deletions fail.
func (g *fakeGitAdapter) setDeleteFailures(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deleteFailures = n
}

// deleteAttemptCount reports how many remote branch deletions were attempted.
func (g *fakeGitAdapter) deleteAttemptCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.deleteAttempts
}

// setBranchSHA publishes a branch on the fake remote.
func (g *fakeGitAdapter) setBranchSHA(repoURL, branch, sha string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.branchSHAs[repoURL+"\x00"+branch] = sha
}

// knownBranch reports whether the fake remote still carries (repoURL, branch).
func (g *fakeGitAdapter) knownBranch(repoURL, branch string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sha, ok := g.branchSHAs[repoURL+"\x00"+branch]; ok {
		return sha, true
	}
	sha, ok := g.branchSHAs[branch]
	return sha, ok
}

// restartRemote returns an independent adapter that observes the same remote state but records its
// own calls, so a rebuilt RunActor can be given a clean boundary without losing the published tips.
func (g *fakeGitAdapter) restartRemote() *fakeGitAdapter {
	g.mu.Lock()
	defer g.mu.Unlock()
	fresh := newFakeGitAdapter()
	for k, v := range g.branchSHAs {
		fresh.branchSHAs[k] = v
	}
	return fresh
}

func (g *fakeGitAdapter) RebaseCandidate(_ context.Context, _, _, _, _ string, _ git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{}, nil
}

func (g *fakeGitAdapter) IntegrateCandidate(_ context.Context, _, _, _, _ string, _ git.MergeStrategy, _ string, _ git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{}, nil
}

// AnchorBranchAtCommit publishes a `sofa/base/...` anchor exactly like the CLI adapter: the ref
// then serves the pinned commit for every later fetch, even after the source branch is rewritten.
// A non-fast-forward move is only allowed with the lease the RunActor derived from the ledger,
// mirroring `git push --force-with-lease` on a real remote.
func (g *fakeGitAdapter) AnchorBranchAtCommit(_ context.Context, repoURL, commitSHA, targetBranch, expectedOldSHA string, auth git.AuthConfig) error {
	var (
		gate chan struct{}
		hold func(string, string) (chan struct{}, bool)
	)
	func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		gate = g.anchorGate
		hold = g.anchorHold
	}()
	if hold != nil {
		if ch, ok := hold(commitSHA, targetBranch); ok && ch != nil {
			<-ch
		}
	}
	if gate != nil {
		<-gate
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.anchorErr != nil {
		return g.anchorErr
	}
	if g.consumeFailureLocked(g.anchorFailures, repoURL+"\x00"+targetBranch) {
		return errors.New("remote push temporarily unavailable")
	}
	if tip := g.branchSHAs[repoURL+"\x00"+targetBranch]; tip != "" && tip != commitSHA {
		if expectedOldSHA == "" {
			return errors.New("non-fast-forward")
		}
		if expectedOldSHA != tip {
			return errors.New("stale info: remote ref moved")
		}
	}
	g.anchors = append(g.anchors, repoURL+"\x00"+targetBranch+"\x00"+commitSHA)
	g.anchorAuths = append(g.anchorAuths, auth)
	g.anchorExpected = append(g.anchorExpected, expectedOldSHA)
	g.branchSHAs[repoURL+"\x00"+targetBranch] = commitSHA
	g.branchSHAs[targetBranch] = commitSHA
	return nil
}

func (g *fakeGitAdapter) anchorCredentials() []git.AuthConfig {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.anchorAuths)
}

func (g *fakeGitAdapter) anchorLeases() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.anchorExpected)
}

func (g *fakeGitAdapter) anchored() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.anchors)
}

func (g *fakeGitAdapter) resolved() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.resolvedRefs)
}

func (g *fakeGitAdapter) deleted() []git.BranchTarget {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.deletedBranches)
}

type fakeConfigManager struct {
	mu           sync.Mutex
	values       map[string]string
	deletedRuns  []string
	resolveCalls []actorcfg.ResolveForNodeReq
}

func newFakeConfigManager() *fakeConfigManager {
	return &fakeConfigManager{values: make(map[string]string)}
}

func (c *fakeConfigManager) ResolveForNode(_ context.Context, req *actorcfg.ResolveForNodeReq) (*actorcfg.ResolveForNodeResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resolveCalls = append(c.resolveCalls, *req)
	out := make(map[string]string, len(req.Keys))
	var missing []string
	for _, k := range req.Keys {
		if v, ok := req.RunOverrides[k]; ok {
			out[k] = v
		} else if v, ok := c.values[k]; ok {
			out[k] = v
		} else {
			missing = append(missing, k)
		}
	}
	return &actorcfg.ResolveForNodeResp{Values: out, MissingKeys: missing}, nil
}

func (c *fakeConfigManager) DeleteRunScope(_ context.Context, req *actorcfg.DeleteRunScopeReq) (*actorcfg.DeleteRunScopeResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deletedRuns = append(c.deletedRuns, req.RunID)
	return &actorcfg.DeleteRunScopeResp{DeletedCount: 1}, nil
}

type fakeReminderScheduler struct {
	mu              sync.Mutex
	registered      map[string]bool
	dueTimes        []time.Duration
	periods         []time.Duration
	unregCalls      int
	stepReminders   []string
	stepUnregisters []string
	// periodic records every periodic step reminder registration as (name, due, period).
	periodic []periodicReminderCall
	// failPeriodic makes every EnsurePeriodicStepReminder fail without registering anything, which
	// lets a test reproduce a scheduler outage across several reconciles.
	failPeriodic bool

	// deleteEnsureGate blocks EnsureDeleteReminder until it is closed, and deleteEnsureEntered
	// signals that the registration attempt started. Together they let a test cancel the caller
	// context in the middle of the async acknowledgement deterministically.
	deleteEnsureGate    chan struct{}
	deleteEnsureEntered chan struct{}
	// deleteEnsureCtxErrs records the context error seen at registration time: a non-nil value
	// proves the reminder was armed on a context the caller could cancel.
	deleteEnsureCtxErrs []error
	// failDeleteEnsure injects a scheduler outage for the delete reminder only.
	failDeleteEnsure error
}

// errPeriodicReminderUnavailable is the injected scheduler outage of the periodic reminder fake.
var errPeriodicReminderUnavailable = errors.New("dapr scheduler unavailable")

// periodicReminderCall is one recorded EnsurePeriodicStepReminder invocation.
type periodicReminderCall struct {
	name   string
	due    time.Duration
	period time.Duration
}

// testClock is a manually advanced clock shared with the RunActor under test.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock forward by d.
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newFakeReminderScheduler() *fakeReminderScheduler {
	return &fakeReminderScheduler{registered: make(map[string]bool)}
}

func (r *fakeReminderScheduler) EnsureReconcileReminder(_ context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registered[actorType+"/"+actorID+"/"+reminderName] = true
	r.dueTimes = append(r.dueTimes, dueTime)
	r.periods = append(r.periods, period)
	return nil
}

func (r *fakeReminderScheduler) UnregisterReconcileReminder(_ context.Context, actorType, actorID, reminderName string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.registered, actorType+"/"+actorID+"/"+reminderName)
	r.unregCalls++
	return nil
}

func (r *fakeReminderScheduler) EnsureStepReminder(_ context.Context, actorType, actorID, reminderName string, dueTime time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registered[actorType+"/"+actorID+"/"+reminderName] = true
	r.dueTimes = append(r.dueTimes, dueTime)
	r.stepReminders = append(r.stepReminders, reminderName)
	return nil
}

func (r *fakeReminderScheduler) UnregisterStepReminder(_ context.Context, actorType, actorID, reminderName string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.registered, actorType+"/"+actorID+"/"+reminderName)
	r.stepUnregisters = append(r.stepUnregisters, reminderName)
	return nil
}

func (r *fakeReminderScheduler) EnsureDeleteReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	var (
		gate    chan struct{}
		entered chan struct{}
		fail    error
	)
	func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		gate = r.deleteEnsureGate
		entered = r.deleteEnsureEntered
		fail = r.failDeleteEnsure
	}()

	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			func() {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.deleteEnsureCtxErrs = append(r.deleteEnsureCtxErrs, ctx.Err())
			}()
			return ctx.Err()
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleteEnsureCtxErrs = append(r.deleteEnsureCtxErrs, ctx.Err())
	if fail != nil {
		return fail
	}
	r.registered[actorType+"/"+actorID+"/"+reminderName] = true
	r.dueTimes = append(r.dueTimes, dueTime)
	r.periods = append(r.periods, period)
	return nil
}

func (r *fakeReminderScheduler) UnregisterDeleteReminder(_ context.Context, actorType, actorID, reminderName string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.registered, actorType+"/"+actorID+"/"+reminderName)
	return nil
}

func (r *fakeReminderScheduler) EnsurePeriodicStepReminder(_ context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failPeriodic {
		return errPeriodicReminderUnavailable
	}
	r.registered[actorType+"/"+actorID+"/"+reminderName] = true
	r.dueTimes = append(r.dueTimes, dueTime)
	r.periods = append(r.periods, period)
	r.stepReminders = append(r.stepReminders, reminderName)
	r.periodic = append(r.periodic, periodicReminderCall{name: reminderName, due: dueTime, period: period})
	return nil
}

// periodicSnapshot returns the recorded periodic step reminder registrations.
func (r *fakeReminderScheduler) periodicSnapshot() []periodicReminderCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.periodic)
}

// clear drops every registration without recording an unregister call, simulating a cold actor
// activation where the scheduler lost the reminder (or a crash before it was registered).
func (r *fakeReminderScheduler) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registered = make(map[string]bool)
	r.periodic = nil
}

// failEnsures makes every periodic registration fail without registering anything.
func (r *fakeReminderScheduler) failEnsures() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failPeriodic = true
}

// allowEnsures stops failing periodic registrations.
func (r *fakeReminderScheduler) allowEnsures() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failPeriodic = false
}

// reconcileUnregisters reports how many reconcile reminders were torn down.
func (r *fakeReminderScheduler) reconcileUnregisters() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unregCalls
}

// isRegistered reports whether any reminder with this exact name is currently armed.
func (r *fakeReminderScheduler) isRegistered(reminderName string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.registered {
		if strings.HasSuffix(key, "/"+reminderName) {
			return true
		}
	}
	return false
}

// setDeleteEnsureGate makes the next EnsureDeleteReminder block until the returned gate is closed,
// signalling started before it blocks so a test can cancel the caller context mid-registration.
func (r *fakeReminderScheduler) setDeleteEnsureGate(gate chan struct{}, started chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleteEnsureGate = gate
	r.deleteEnsureEntered = started
}

// setDeleteEnsureFailure makes every EnsureDeleteReminder fail without registering anything.
func (r *fakeReminderScheduler) setDeleteEnsureFailure(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failDeleteEnsure = err
}

// deleteReminderCtxErrors returns the context error observed by every delete reminder registration.
func (r *fakeReminderScheduler) deleteReminderCtxErrors() []error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.deleteEnsureCtxErrs)
}

type fakeEventPublisher struct {
	mu       sync.Mutex
	events   []any
	failHook func(data any) error
}

func (p *fakeEventPublisher) PublishEvent(_ context.Context, _, _ string, data any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failHook != nil {
		if err := p.failHook(data); err != nil {
			return err
		}
	}
	p.events = append(p.events, data)
	return nil
}

type operatorAdapter struct {
	op *run.OperatorActor
}

func (o *operatorAdapter) UpsertRun(ctx context.Context, req *run.UpsertRunReq) (*run.UpsertRunResp, error) {
	return o.op.UpsertRun(ctx, req)
}

func (o *operatorAdapter) RemoveRun(ctx context.Context, req *run.RemoveRunReq) (*run.RemoveRunResp, error) {
	return o.op.RemoveRun(ctx, req)
}

func buildAndStoreSofaPlan(
	t *testing.T,
	ctx context.Context,
	store blob.Store,
	runID string,
	files map[string]string,
) (blob.ObjectMeta, *plan.Plan) {
	t.Helper()
	return buildAndStoreMutatedSofaPlan(t, ctx, store, runID, files, nil)
}

func buildAndStoreMutatedSofaPlan(
	t *testing.T,
	ctx context.Context,
	store blob.Store,
	runID string,
	files map[string]string,
	mutate func([]plan.NodeSpec),
) (blob.ObjectMeta, *plan.Plan) {
	t.Helper()
	configDir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(configDir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(strings.TrimLeft(content, "\n")), 0o600))
	}

	loaded, diags, err := appcfg.LoadDirectoryContext(ctx, configDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:    ctx,
		Directory:  configDir,
		BundlePath: "config",
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	planned, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	if mutate != nil {
		nodes := planned.Nodes()
		mutate(nodes)
		planned, err = plan.New(plan.Args{
			Directory:           planned.Directory(),
			BundlePath:          planned.BundlePath(),
			Nodes:               nodes,
			Outputs:             planned.Outputs(),
			Context:             planned.Context(),
			LocalExpressions:    planned.LocalExpressions(),
			DeferredValidations: planned.DeferredValidations(),
			Tools:               planned.Tools(),
			PluginLock:          planned.PluginLock(),
		})
		require.NoError(t, err)
	}

	archivePath := filepath.Join(t.TempDir(), "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{
		ConfigDir: configDir,
	}))

	f, err := os.Open(archivePath)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	meta, err := store.Put(ctx, fmt.Sprintf("runs/%s/plan/plan.sofaplan", runID), f, "")
	require.NoError(t, err)
	return meta, planned
}

type runHarness struct {
	ctx                context.Context
	runID              string
	blobStore          *blob.LocalStore
	nodeCtrl           *fakeNodeController
	mergeCtrl          *fakeMergeController
	gitAdapter         *fakeGitAdapter
	cfgMgr             *fakeConfigManager
	remSched           *fakeReminderScheduler
	events             *fakeEventPublisher
	procLister         *fakeProcessLister
	actionDisp         *fakeWorkerActionDispatcher
	slotMgr            run.AfterSlotManager
	clock              *testClock
	opActor            *run.OperatorActor
	runActor           *run.RunActor
	runSM              *memoryStateManager
	runClient          run.RunClient
	publicationFactory run.PublicationControllerFactory
}

// sharedRunDeps lets several RunActors act on the same remote repository and blob store, which is
// exactly what a forked Run does: deleting the parent must not take the child's refs or objects
// with it.
type sharedRunDeps struct {
	blobStore  *blob.LocalStore
	gitAdapter *fakeGitAdapter
}

func newRunHarness(t *testing.T, runID string) *runHarness {
	t.Helper()
	return newRunHarnessWithDeps(t, runID, nil)
}

func newRunHarnessWithDeps(t *testing.T, runID string, deps *sharedRunDeps) *runHarness {
	t.Helper()
	return newRunHarnessTunedWithDeps(t, runID, deps, nil)
}

// newRunHarnessTunedWithDeps is newRunHarnessWithDeps with a hook that can tweak the actor
// options before the RunActor is built, which is how a test injects an after-slot manager.
func newRunHarnessTunedWithDeps(t *testing.T, runID string, deps *sharedRunDeps, tune func(*run.RunOptions)) *runHarness {
	t.Helper()
	ctx := context.Background()
	var bs *blob.LocalStore
	var gitAdapter *fakeGitAdapter
	if deps != nil && deps.blobStore != nil && deps.gitAdapter != nil {
		bs = deps.blobStore
		gitAdapter = deps.gitAdapter
	} else {
		var err error
		bs, err = blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		gitAdapter = newFakeGitAdapter()
	}

	nodeCtrl := newFakeNodeController()
	mergeCtrl := newFakeMergeController()
	cfgMgr := newFakeConfigManager()
	remSched := newFakeReminderScheduler()
	events := &fakeEventPublisher{}
	procLister := &fakeProcessLister{processes: []registry.ProcessRecord{
		{ProcessID: "proc-1", AppID: "sofa-worker-1", Status: registry.StatusHealthy},
	}}
	actionDisp := &fakeWorkerActionDispatcher{}
	clock := newTestClock()

	var runActorRef *run.RunActor
	opActor := run.NewOperatorActor(run.OperatorOptions{
		RunReconciler: &funcReconciler{fn: func(ctx context.Context, id string, req *run.ReconcileReq) (*run.ReconcileResp, error) {
			if runActorRef != nil && id == runID {
				return runActorRef.Reconcile(ctx, req)
			}
			return &run.ReconcileResp{RunID: id}, nil
		}},
	})
	opActor.SetID(run.GlobalOperatorActorID)
	opActor.SetStateManager(newMemoryStateManager())

	bundleRoot := filepath.Join(t.TempDir(), "bundles")
	runSM := newMemoryStateManager()
	runOpts := run.RunOptions{
		BlobStore:         bs,
		BundleCacheRoot:   bundleRoot,
		NodeController:    nodeCtrl,
		MergeController:   mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: opActor},
		ConfigManager:     cfgMgr,
		EventPublisher:    events,
		ReminderScheduler: remSched,
		GitAdapter:        gitAdapter,
		ProcessLister:     procLister,
		ActionDispatcher:  actionDisp,
		Clock:             clock.Now,
		Hooks:             sofahooks.SofaRunHooks{},
	}
	if tune != nil {
		tune(&runOpts)
	}
	if runOpts.NibClient == nil && runOpts.NibBridge == nil && runOpts.NodeController != nil {
		runOpts.NibClient = newCompatNibClient(runOpts.NodeController)
	}
	runActor := run.NewRunActor(runOpts)
	runActor.SetID(runID)
	runActor.SetStateManager(runSM)
	runActorRef = runActor

	return &runHarness{
		ctx:                ctx,
		runID:              runID,
		blobStore:          bs,
		nodeCtrl:           nodeCtrl,
		mergeCtrl:          mergeCtrl,
		gitAdapter:         gitAdapter,
		cfgMgr:             cfgMgr,
		remSched:           remSched,
		events:             events,
		procLister:         procLister,
		actionDisp:         actionDisp,
		slotMgr:            runOpts.SlotManager,
		clock:              clock,
		opActor:            opActor,
		runActor:           runActor,
		runSM:              runSM,
		runClient:          run.NewDirectRunClient(runActor),
		publicationFactory: runOpts.PublicationFactory,
	}
}

type funcReconciler struct {
	fn func(context.Context, string, *run.ReconcileReq) (*run.ReconcileResp, error)
}

func (f *funcReconciler) Reconcile(ctx context.Context, runID string, req *run.ReconcileReq) (*run.ReconcileResp, error) {
	return f.fn(ctx, runID, req)
}

func (h *runHarness) rebuildColdRunActor(t *testing.T) {
	t.Helper()
	// Simulate cold actor activation using the exact same persisted Actor state & BlobStore (new BundleCacheRoot!).
	fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
		BlobStore:          h.blobStore,
		BundleCacheRoot:    filepath.Join(t.TempDir(), "cold-bundles"),
		NodeController:     h.nodeCtrl,
		MergeController:    h.mergeCtrl,
		OperatorIndex:      &operatorAdapter{op: h.opActor},
		ConfigManager:      h.cfgMgr,
		EventPublisher:     h.events,
		ReminderScheduler:  h.remSched,
		GitAdapter:         h.gitAdapter,
		ProcessLister:      h.procLister,
		ActionDispatcher:   h.actionDisp,
		SlotManager:        h.slotMgr,
		Clock:              h.clock.Now,
		PublicationFactory: h.publicationFactory,
		Hooks:              sofahooks.SofaRunHooks{},
	}))
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
}

// pumpReconcile plays the reconcile reminder tick that the actor schedules after a merge
// notification. The handler never reconciles inline (issue #16 / FR-001), so the direct-mode harness
// drains the pending reminder explicitly, exactly like a Dapr reminder invocation would.
func (h *runHarness) pumpReconcile(t *testing.T) {
	t.Helper()
	key := run.RunActorType + "/" + h.runID + "/" + run.DefaultReconcileReminderName
	h.remSched.mu.Lock()
	pending := h.remSched.registered[key]
	h.remSched.mu.Unlock()
	if !pending {
		return
	}
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "merge_result"})
	require.NoError(t, err)
}

func (h *runHarness) useDaprRelayMode(t *testing.T) {
	t.Helper()
	fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
		ClientProvider:     func() daprclient.Client { return nil },
		BlobStore:          h.blobStore,
		BundleCacheRoot:    filepath.Join(t.TempDir(), "dapr-relay-bundles"),
		NodeController:     h.nodeCtrl,
		MergeController:    h.mergeCtrl,
		OperatorIndex:      &operatorAdapter{op: h.opActor},
		ConfigManager:      h.cfgMgr,
		EventPublisher:     h.events,
		ReminderScheduler:  h.remSched,
		GitAdapter:         h.gitAdapter,
		ProcessLister:      h.procLister,
		ActionDispatcher:   h.actionDisp,
		Clock:              h.clock.Now,
		PublicationFactory: h.publicationFactory,
		Hooks:              sofahooks.SofaRunHooks{},
	}))
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
}

func (h *runHarness) completeNode(t *testing.T, canonAddr, workBranch, commitSHA string, resultJSON []byte, arts ...artifact.PublishedArtifact) {
	t.Helper()
	rec := h.nodeCtrl.snapshot(h.runID, canonAddr)
	h.nodeCtrl.mu.Lock()
	h.nodeCtrl.getOrInit(h.runID, canonAddr).status = run.StatusSucceeded
	h.nodeCtrl.mu.Unlock()

	_, err := h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: canonAddr,
		Epoch:    rec.epoch,
		Status:   run.StatusSucceeded,
		Outcome: &runner.NodeOutcome{
			Status:     runner.StatusSucceeded,
			WorkBranch: workBranch,
			CommitSHA:  commitSHA,
			ResultJSON: resultJSON,
			Artifacts:  arts,
		},
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
}

func TestOperatorActor_IndexAndRecoverActiveRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var mu sync.Mutex
	var woken []string
	op := run.NewOperatorActor(run.OperatorOptions{
		RunReconciler: &funcReconciler{fn: func(_ context.Context, runID string, _ *run.ReconcileReq) (*run.ReconcileResp, error) {
			mu.Lock()
			woken = append(woken, runID)
			mu.Unlock()
			return &run.ReconcileResp{RunID: runID}, nil
		}},
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(newMemoryStateManager())

	now := time.Now().UTC()
	for _, item := range []run.RunSummary{
		{RunID: "run-running", Namespace: "prod", Status: run.RunStatusRunning, CreatedAt: now.Add(-4 * time.Minute)},
		{RunID: "run-pausing", Namespace: "prod", Status: run.RunStatusPausing, CreatedAt: now.Add(-3 * time.Minute)},
		{RunID: "run-paused", Namespace: "prod", Status: run.RunStatusPaused, CreatedAt: now.Add(-2 * time.Minute)},
		{RunID: "run-done", Namespace: "dev", Status: run.RunStatusSucceeded, CreatedAt: now.Add(-1 * time.Minute)},
		{RunID: "run-failed", Namespace: "dev", Status: run.RunStatusFailed, CreatedAt: now},
	} {
		_, err := op.UpsertRun(ctx, &run.UpsertRunReq{Summary: item})
		require.NoError(t, err)
	}

	got, err := op.GetRunSummary(ctx, &run.GetRunSummaryReq{RunID: "run-running"})
	require.NoError(t, err)
	assert.True(t, got.Found)
	assert.Equal(t, run.RunStatusRunning, got.Summary.Status)

	prodList, err := op.ListRuns(ctx, &run.ListRunsReq{Namespace: "prod"})
	require.NoError(t, err)
	require.Len(t, prodList.Runs, 3)

	recResp, err := op.RecoverActiveRuns(ctx, &run.RecoverActiveRunsReq{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"run-running", "run-pausing"}, recResp.RecoveredRunIDs)
	assert.ElementsMatch(t, []string{"run-running", "run-pausing"}, woken)

	_, err = op.RemoveRun(ctx, &run.RemoveRunReq{RunID: "run-paused"})
	require.NoError(t, err)
	missing, err := op.GetRunSummary(ctx, &run.GetRunSummaryReq{RunID: "run-paused"})
	require.NoError(t, err)
	assert.False(t, missing.Found)
}

func TestRunActor_StaticToDynamicWithModuleParallelismStreamingMergeAndOutputs(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-stream-001")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
variable "secret_tok" {
  type      = string
  sensitive = true
  default   = "tok-super-secret"
}

source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

go_tool "discover_checks" {
  description = "Discover checks"
  source = <<-GO
    import "context"
    type Input struct{}
    type Output struct {
      Checks map[string]string ` + "`json:\"checks\"`" + `
    }
    func Invoke(context.Context, Input) (ToolResponse[Output], error) {
      return ToolResponse[Output]{Accepted: true}, nil
    }
  GO
}

worker "discover" {
  upstream          = source.project
  model             = "gpt-5"
  system_prompt     = "Discover"
  terminate_tool_id = go_tool.discover_checks.id
}

module "verify_mod" {
  source      = "./modules/verify"
  parallelism = 2
  base_branch = worker.discover.work_branch
  tasks_json  = worker.discover.result
}

preserve "final" {
  branch = module.verify_mod.merged_branch
}

output "final_branch" {
  value = module.verify_mod.merged_branch
}

output "secret_out" {
  value     = var.secret_tok
  sensitive = true
}
`,
		"modules/verify/main.sofa.hcl": `
variable "base_branch" {
  type = string
}

variable "tasks_json" {
  type = string
}

source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

dynamic_worker "checks" {
  workers = [
    for item_key, item_value in jsondecodewithtype(var.tasks_json, object({ checks = map(string) })).checks : {
      name          = item_key
      upstream      = { source = source.project, ref = var.base_branch }
      model         = "gpt-5"
      system_prompt = "Check ${item_key}"
      prompt        = "Run ${item_value}"
    }
  ]
}

merge "integrate" {
  upstream     = { source = source.project, ref = var.base_branch }
  sources      = dynamic_worker.checks
}

output "merged_branch" {
  value = merge.integrate.work_branch
}
`,
	})

	startResp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		Namespace:   "default",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	assert.True(t, startResp.Accepted)
	assert.Equal(t, run.RunStatusRunning, startResp.Status)

	// Only worker.discover should be dispatched initially.
	discRec := h.nodeCtrl.snapshot(h.runID, "worker.discover")
	assert.Equal(t, run.StatusRunning, discRec.status)
	assert.Equal(t, shaBase, discRec.lastReq.BaseSHA)

	// Complete worker.discover -> module.verify_mod binds inputs and expands dynamic_worker.checks into 3 keys (k1, k2, k3).
	// Because module.verify_mod has parallelism = 2, ONLY 2 instances (k1, k2) may dispatch initially!
	discBranch := git.WorkBranchName(h.runID, "worker.discover")
	h.completeNode(t, "worker.discover", discBranch, shaW1, []byte(`{"checks":{"k1":"one","k2":"two","k3":"three"}}`))

	k1Addr := "module.verify_mod.dynamic_worker.checks[k1]"
	k2Addr := "module.verify_mod.dynamic_worker.checks[k2]"
	k3Addr := "module.verify_mod.dynamic_worker.checks[k3]"
	assert.Equal(t, run.StatusRunning, h.nodeCtrl.snapshot(h.runID, k1Addr).status)
	assert.Equal(t, run.StatusRunning, h.nodeCtrl.snapshot(h.runID, k2Addr).status)
	assert.Equal(t, run.StatusPending, h.nodeCtrl.snapshot(h.runID, k3Addr).status, "module.parallelism = 2 must hold k3 PENDING")

	// Simulate cold restart before k1 finishes! Verify persisted DynamicKeys survive cold re-hydration without re-evaluation.
	h.rebuildColdRunActor(t)

	// Complete ONLY k1 -> streaming merge MUST enqueue k1 immediately BEFORE k2/k3 complete, AND k3 must now dispatch!
	k1Branch := git.WorkBranchName(h.runID, k1Addr)
	h.completeNode(t, k1Addr, k1Branch, shaW1, nil)

	enq := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enq, 1, "k1 must stream into MergeActor immediately before k2/k3 finish")
	assert.Equal(t, k1Addr, enq[0].SourceNodeAddr)
	assert.Equal(t, git.CandidateBranchName(h.runID, k1Addr, 1), enq[0].CandidateBranch)
	assert.Equal(t, shaW1, enq[0].CandidateCommitSHA)
	assert.Equal(t, run.StatusRunning, h.nodeCtrl.snapshot(h.runID, k3Addr).status, "slot freed by k1 must dispatch k3")

	// Complete k2 and k3 -> both stream into MergeActor.
	k2Branch := git.WorkBranchName(h.runID, k2Addr)
	k3Branch := git.WorkBranchName(h.runID, k3Addr)
	h.completeNode(t, k2Addr, k2Branch, shaW2, nil)
	h.completeNode(t, k3Addr, k3Branch, shaW3, nil)

	enq = h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enq, 3)

	// Deliver MergeActor results for k1, k2, k3.
	mergeCanon := "module.verify_mod.merge.integrate"
	mergeBranch := git.WorkBranchName(h.runID, mergeCanon)
	for _, item := range []struct {
		src, cand string
	}{
		{k1Addr, k1Branch},
		{k2Addr, k2Branch},
		{k3Addr, k3Branch},
	} {
		_, mErr := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
			RunID:           h.runID,
			MergeNodeAddr:   mergeCanon,
			MergeEpoch:      1,
			SourceNodeAddr:  item.src,
			SourceEpoch:     1,
			CandidateBranch: item.cand,
			TargetBranch:    mergeBranch,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusSucceeded,
				TargetBranch:    mergeBranch,
				LatestTargetSHA: shaMerge,
				MergedCommitSHA: shaMerge,
			},
			OccurredAt: time.Now().UTC(),
		})
		require.NoError(t, mErr)
		h.pumpReconcile(t)
	}

	// Verify Run reached SUCCEEDED and top-level outputs (including Sensitive metadata) are evaluated.
	stateResp, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusSucceeded, stateResp.Status)

	finalOut, ok := stateResp.Outputs["final_branch"]
	require.True(t, ok)
	assert.False(t, finalOut.Sensitive)
	val, err := finalOut.DecodeValue()
	require.NoError(t, err)
	assert.Equal(t, mergeBranch, val.AsString())

	secretOut, ok := stateResp.Outputs["secret_out"]
	require.True(t, ok)
	assert.True(t, secretOut.Sensitive)
	assert.True(t, secretOut.HasMarks)
	secVal, err := secretOut.DecodeValue()
	require.NoError(t, err)
	assert.True(t, corespec.IsSensitive(secVal))
	unmarkedSec, _ := secVal.UnmarkDeep()
	assert.Equal(t, "tok-super-secret", unmarkedSec.AsString())

	// Deferred cleanup iron law: SUCCEEDED run deletes 0 branches and 0 blobs!
	assert.Empty(t, h.gitAdapter.deleted())
	_, err = h.blobStore.Stat(h.ctx, meta.Key)
	require.NoError(t, err)
}

func TestRunActor_MergeBlockReferenceSourcesStreamCandidates(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-refs")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}

merge "pre" {
  upstream = worker.a
  sources  = [worker.b]
  strategy = "merge"
}

merge "integrate" {
  upstream = worker.a
  sources  = [worker.b, merge.pre]
  strategy = "squash"
}

output "integrated" {
  value = merge.integrate.work_branch
}
`,
	})

	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		Namespace:   "default",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	assert.Empty(t, h.mergeCtrl.enqueuedSnapshots(), "no candidate may be enqueued before it completes")

	// Complete worker.a (the upstream of both merges) while worker.b is still RUNNING: the merge bases
	// must start without waiting for the candidate-only worker.b reference.
	aBranch := git.WorkBranchName(h.runID, "worker.a")
	h.completeNode(t, "worker.a", aBranch, shaW1, nil)
	assert.Empty(t, h.mergeCtrl.enqueuedSnapshots(), "worker.b is still running so no candidate is ready")

	// worker.b completing streams it as a candidate into BOTH merges, individually.
	bBranch := git.WorkBranchName(h.runID, "worker.b")
	h.completeNode(t, "worker.b", bBranch, shaW2, nil)

	enq := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enq, 2, "worker.b must stream into merge.pre and merge.integrate")
	byMerge := make(map[string]merge.EnqueueCandidateReq, len(enq))
	for _, e := range enq {
		byMerge[e.MergeNodeAddr] = e
		assert.Equal(t, "worker.b", e.SourceNodeAddr)
		assert.Equal(t, git.CandidateBranchName(h.runID, "worker.b", 1), e.CandidateBranch)
		assert.Equal(t, shaW2, e.CandidateCommitSHA)
		assert.Equal(t, git.BaseBranchName(h.runID, e.MergeNodeAddr), e.BasedSource,
			"the merge base must be the merge node's durable anti-GC anchor, never the candidate branch")
		assert.Equal(t, shaW1, e.BaseSHA, "the merge base SHA must be pinned")
	}
	require.Contains(t, byMerge, "merge.pre")
	require.Contains(t, byMerge, "merge.integrate")
	assert.Equal(t, "merge", byMerge["merge.pre"].Strategy, "merge.pre must enqueue with its configured strategy")
	assert.Equal(t, "squash", byMerge["merge.integrate"].Strategy, "merge.integrate must enqueue with its configured strategy")

	// Completing merge.pre turns it into a candidate for merge.integrate.
	preBranch := git.WorkBranchName(h.runID, "merge.pre")
	_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:           h.runID,
		MergeNodeAddr:   "merge.pre",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.b",
		SourceEpoch:     1,
		CandidateBranch: bBranch,
		TargetBranch:    preBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    preBranch,
			LatestTargetSHA: shaMerge,
			MergedCommitSHA: shaMerge,
		},
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	h.pumpReconcile(t)

	enq = h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enq, 3, "merge.pre must stream into merge.integrate as a candidate")
	var preEnqueued bool
	for _, e := range enq {
		if e.MergeNodeAddr == "merge.integrate" && e.SourceNodeAddr == "merge.pre" {
			preEnqueued = true
			assert.Equal(t, preBranch, e.CandidateBranch)
			assert.Equal(t, "squash", e.Strategy, "merge block references must carry the merge node strategy")
		}
	}
	require.True(t, preEnqueued, "merge.integrate must enqueue the merge.pre block reference")

	// Deliver merge.integrate results for its two candidates.
	integrateBranch := git.WorkBranchName(h.runID, "merge.integrate")
	for _, item := range []struct{ src, cand string }{
		{"worker.b", bBranch},
		{"merge.pre", preBranch},
	} {
		_, mErr := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
			RunID:           h.runID,
			MergeNodeAddr:   "merge.integrate",
			MergeEpoch:      1,
			SourceNodeAddr:  item.src,
			SourceEpoch:     1,
			CandidateBranch: item.cand,
			TargetBranch:    integrateBranch,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusSucceeded,
				TargetBranch:    integrateBranch,
				LatestTargetSHA: shaMerge,
				MergedCommitSHA: shaMerge,
			},
			OccurredAt: time.Now().UTC(),
		})
		require.NoError(t, mErr)
		h.pumpReconcile(t)
	}

	stateResp, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusSucceeded, stateResp.Status)
	outVal, err := stateResp.Outputs["integrated"].DecodeValue()
	require.NoError(t, err)
	assert.Equal(t, integrateBranch, outVal.AsString())
}

func TestRunActor_FallbackCascadeAndMaxCyclesExceeded(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-fallback-001")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "step1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Step 1"
}

worker "step2" {
  upstream      = worker.step1
  model         = "gpt-5"
  system_prompt = "Step 2"
}

worker "step3" {
  upstream      = worker.step2
  model         = "gpt-5"
  system_prompt = "Step 3"

  artifact "diag" {
    type        = "file"
    path        = "diag.txt"
    description = "diag"
  }

  fallback "rework_step1" {
    on          = ["qc_exhausted"]
    target      = worker.step1
    max_reworks = 1
    artifacts   = [artifact("diag")]
  }
}
`,
	})

	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	b1 := git.WorkBranchName(h.runID, "worker.step1")
	b2 := git.WorkBranchName(h.runID, "worker.step2")
	// step1's upstream is a source block whose commit_sha is unknown at plan time, so exactly one
	// branch lookup is expected; step2/step3 inherit a known commit_sha and must be pinned directly.
	assert.Equal(t, []string{"https://github.com/example/sofa.git main"}, h.gitAdapter.resolved())
	h.completeNode(t, "worker.step1", b1, shaW1, nil)
	h.completeNode(t, "worker.step2", b2, shaW2, nil)
	assert.Equal(t, run.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.step3").status)
	// No reverse branch lookup for hops whose upstream already carries a pinned commit SHA.
	assert.Equal(t, []string{"https://github.com/example/sofa.git main"}, h.gitAdapter.resolved())
	for _, ref := range h.gitAdapter.resolved() {
		assert.NotContains(t, ref, b1)
		assert.NotContains(t, ref, b2)
	}

	// First fallback from step3 -> step1 (within max_reworks = 1):
	// step1 must AdvanceForRework to epoch=2 with FallbackArtifacts; step2 & step3 must ResetForRerun to epoch=2.
	fbArt := artifact.PublishedArtifact{ID: "art_diag_1", Name: "diag", Type: "file", RelPath: "diag.txt"}
	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.step3",
		Epoch:    1,
		Status:   run.StatusFallbackTriggered,
		Outcome: &runner.NodeOutcome{
			Status:            runner.StatusFallbackTriggered,
			FallbackName:      "rework_step1",
			FallbackTarget:    "worker.step1",
			FallbackReason:    "qc_exhausted",
			FallbackArtifacts: []artifact.PublishedArtifact{fbArt},
		},
	})
	require.NoError(t, err)

	s1 := h.nodeCtrl.snapshot(h.runID, "worker.step1")
	s2 := h.nodeCtrl.snapshot(h.runID, "worker.step2")
	s3 := h.nodeCtrl.snapshot(h.runID, "worker.step3")
	assert.Equal(t, uint64(2), s1.epoch)
	assert.Equal(t, run.StatusRunning, s1.status)
	require.Len(t, s1.advanceCalls, 1)
	assert.Equal(t, "qc_exhausted", s1.advanceCalls[0].Reason)
	assert.Len(t, s1.advanceCalls[0].FallbackArtifacts, 1)

	assert.Equal(t, uint64(2), s2.epoch)
	assert.Equal(t, run.StatusPending, s2.status)
	require.Len(t, s2.resetCalls, 1)

	assert.Equal(t, uint64(2), s3.epoch)
	assert.Equal(t, run.StatusPending, s3.status)
	require.Len(t, s3.resetCalls, 1)

	// Re-complete step1 & step2 at epoch=2, then trigger fallback a SECOND time -> exceeds max_reworks=1 -> Run FAILED!
	h.completeNode(t, "worker.step1", b1, shaW1, nil)
	h.completeNode(t, "worker.step2", b2, shaW2, nil)
	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.step3",
		Epoch:    2,
		Status:   run.StatusFallbackTriggered,
		Outcome: &runner.NodeOutcome{
			Status:         runner.StatusFallbackTriggered,
			FallbackName:   "rework_step1",
			FallbackTarget: "worker.step1",
			FallbackReason: "qc_exhausted",
		},
	})
	require.NoError(t, err)

	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, st.Status)
	assert.Contains(t, st.ErrorMessage, "max_reworks")
}

func TestRunActor_DuplicateFallbackNodeEventNeverDoubleCountsOrDoubleResets(t *testing.T) {
	h := newRunHarness(t, "run-fallback-duplicate-001")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "step1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Step 1"
}

worker "step2" {
  upstream      = worker.step1
  model         = "gpt-5"
  system_prompt = "Step 2"
}

worker "step3" {
  upstream      = worker.step2
  model         = "gpt-5"
  system_prompt = "Step 3"

  artifact "diag" {
    type        = "file"
    path        = "diag.txt"
    description = "diag"
  }

  fallback "rework_step1" {
    on          = ["qc_exhausted"]
    target      = worker.step1
    max_reworks = 1
    artifacts   = [artifact("diag")]
  }
}
`,
	})

	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	b1 := git.WorkBranchName(h.runID, "worker.step1")
	b2 := git.WorkBranchName(h.runID, "worker.step2")
	h.completeNode(t, "worker.step1", b1, shaW1, nil)
	h.completeNode(t, "worker.step2", b2, shaW2, nil)

	notice := &run.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.step3",
		Epoch:    1,
		Status:   run.StatusFallbackTriggered,
		Outcome: &runner.NodeOutcome{
			Status:            runner.StatusFallbackTriggered,
			FallbackName:      "rework_step1",
			FallbackTarget:    "worker.step1",
			FallbackReason:    "qc_exhausted",
			FallbackArtifacts: []artifact.PublishedArtifact{{ID: "art_diag_1", Name: "diag", Type: "file", RelPath: "diag.txt"}},
		},
	}

	for i := 0; i < 3; i++ {
		resp, callErr := h.runActor.OnNodeEvent(h.ctx, notice)
		require.NoError(t, callErr)
		require.NotNil(t, resp)
		assert.True(t, resp.Accepted, "duplicate fallback delivery %d must be acknowledged", i+1)
	}

	state := loadPersistedRunStateMap(t, h.runSM)
	step3 := persistedNodeRecord(t, state, "worker.step3")
	counts, ok := step3["fallback_counts"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, float64(1), counts["rework_step1"])

	step1 := h.nodeCtrl.snapshot(h.runID, "worker.step1")
	assert.Equal(t, uint64(2), step1.epoch)
	require.Len(t, step1.advanceCalls, 1)
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, "worker.step2").resetCalls, 1)
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, "worker.step3").resetCalls, 1)
}

func TestRunActor_DaprModeRelaysReconcileAfterNodeEventPersistence(t *testing.T) {
	h := newRunHarness(t, "run-node-event-relay-001")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "step1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Step 1"
}

worker "step2" {
  upstream      = worker.step1
  model         = "gpt-5"
  system_prompt = "Step 2"
}
`,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	h.useDaprRelayMode(t)

	h.remSched.mu.Lock()
	dueBefore := len(h.remSched.dueTimes)
	h.remSched.mu.Unlock()
	h.completeNode(t, "worker.step1", git.WorkBranchName(h.runID, "worker.step1"), shaW1, nil)

	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, "worker.step2").startCalls,
		"Dapr mode must return acknowledgement before running Reconcile")
	h.remSched.mu.Lock()
	require.Greater(t, len(h.remSched.dueTimes), dueBefore)
	assert.Equal(t, 10*time.Millisecond, h.remSched.dueTimes[len(h.remSched.dueTimes)-1])
	assert.Equal(t, 5*time.Second, h.remSched.periods[len(h.remSched.periods)-1])
	h.remSched.mu.Unlock()

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "test relay"})
	require.NoError(t, err)
	assert.Equal(t, 1, h.nodeCtrl.snapshot(h.runID, "worker.step2").startCalls)
}

func TestRunActor_DaprFallbackRelayPersistsAdvanceAndResets(t *testing.T) {
	h := newRunHarness(t, "run-fallback-relay-001")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "step1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Step 1"
}

worker "step2" {
  upstream      = worker.step1
  model         = "gpt-5"
  system_prompt = "Step 2"
}

worker "step3" {
  upstream      = worker.step2
  model         = "gpt-5"
  system_prompt = "Step 3"

  fallback "rework_step1" {
    on          = ["qc_exhausted"]
    target      = worker.step1
    max_reworks = 1
  }
}
`,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	h.useDaprRelayMode(t)

	resp, err := h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.step3",
		Epoch:    1,
		Status:   run.StatusFallbackTriggered,
		Outcome: &runner.NodeOutcome{
			Status:         runner.StatusFallbackTriggered,
			FallbackName:   "rework_step1",
			FallbackTarget: "worker.step1",
			FallbackReason: "qc_exhausted",
		},
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.step1").advanceCalls,
		"fallback advance must be relayed to a later actor turn")
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.step2").resetCalls)
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.step3").resetCalls)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "fallback relay test"})
	require.NoError(t, err)
	step1 := h.nodeCtrl.snapshot(h.runID, "worker.step1")
	assert.Equal(t, uint64(2), step1.epoch)
	assert.Len(t, step1.advanceCalls, 1)
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, "worker.step2").resetCalls, 1)
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, "worker.step3").resetCalls, 1)

	state := loadPersistedRunStateMap(t, h.runSM)
	step3 := persistedNodeRecord(t, state, "worker.step3")
	assert.NotContains(t, step3, "fallback_advancing")
}

func TestRunActor_MergeReworkSourceSingleInstanceIsolation(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-001")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

dynamic_worker "tasks" {
  workers = [
    for item_key in toset(["a", "b"]) : {
      name          = item_key
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Do ${item_key}"
    }
  ]
}

merge "integrate" {
  upstream     = source.project
  sources      = dynamic_worker.tasks
  max_reworks  = 2
}
`,
	})

	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	aAddr := "dynamic_worker.tasks[a]"
	bAddr := "dynamic_worker.tasks[b]"
	aBranch := git.WorkBranchName(h.runID, aAddr)
	bBranch := git.WorkBranchName(h.runID, bAddr)
	h.completeNode(t, aAddr, aBranch, shaW1, nil)
	h.completeNode(t, bAddr, bBranch, shaW2, nil)

	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")

	// Sibling "a" merges cleanly.
	_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: aAddr,
		SourceEpoch:    1,
		TargetBranch:   mergeBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    mergeBranch,
			LatestTargetSHA: shaMerge,
			MergedCommitSHA: shaMerge,
		},
	})
	require.NoError(t, err)
	h.pumpReconcile(t)

	// Sibling "b" hits conflict -> ONLY "b" must advance to epoch=2 with BaseSHA = shaMerge; "a" stays untouched at epoch=1!
	_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: bAddr,
		SourceEpoch:    1,
		TargetBranch:   mergeBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusReworkSource,
			TargetBranch:    mergeBranch,
			LatestTargetSHA: shaMerge,
			FailureReport:   "rebase conflict in shared.txt",
		},
	})
	require.NoError(t, err)
	h.pumpReconcile(t)

	aRec := h.nodeCtrl.snapshot(h.runID, aAddr)
	bRec := h.nodeCtrl.snapshot(h.runID, bAddr)
	assert.Equal(t, uint64(1), aRec.epoch)
	assert.Empty(t, aRec.advanceCalls)
	assert.Equal(t, run.StatusSucceeded, aRec.status)

	assert.Equal(t, uint64(2), bRec.epoch)
	assert.Equal(t, run.StatusRunning, bRec.status)
	require.Len(t, bRec.advanceCalls, 1)
	assert.Equal(t, shaMerge, bRec.advanceCalls[0].BaseSHA)
	assert.Equal(t, mergeBranch, bRec.advanceCalls[0].BasedSource)
	assert.Equal(t, shaMerge, bRec.lastReq.BaseSHA)

	// Complete reworked "b" at epoch=2 -> re-enqueues into MergeActor and succeeds!
	h.completeNode(t, bAddr, bBranch, shaRew, nil)
	enq := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enq, 3)
	assert.Equal(t, bAddr, enq[2].SourceNodeAddr)
	assert.Equal(t, uint64(2), enq[2].SourceEpoch)

	_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: bAddr,
		SourceEpoch:    2,
		TargetBranch:   mergeBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    mergeBranch,
			LatestTargetSHA: shaRew,
			MergedCommitSHA: shaRew,
		},
	})
	require.NoError(t, err)
	h.pumpReconcile(t)

	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusSucceeded, st.Status)
}

func TestRunActor_MergeReworkLimitDefaultsToResolvedBranchCount(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-default-001")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}

worker "c" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "C"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.a, worker.b, worker.c]
}
`,
	})

	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	aBranch := git.WorkBranchName(h.runID, "worker.a")
	h.completeNode(t, "worker.a", aBranch, shaW1, nil)
	h.completeNode(t, "worker.b", git.WorkBranchName(h.runID, "worker.b"), shaW2, nil)
	h.completeNode(t, "worker.c", git.WorkBranchName(h.runID, "worker.c"), shaRew, nil)
	h.pumpReconcile(t)

	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
	for epoch := uint64(1); epoch <= 3; epoch++ {
		_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
			RunID:          h.runID,
			MergeNodeAddr:  "merge.integrate",
			MergeEpoch:     1,
			SourceNodeAddr: "worker.a",
			SourceEpoch:    epoch,
			TargetBranch:   mergeBranch,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusReworkSource,
				TargetBranch:    mergeBranch,
				LatestTargetSHA: shaMerge,
				FailureReport:   "rebase conflict",
			},
		})
		require.NoError(t, err)
		h.pumpReconcile(t)
		if epoch < 3 {
			h.completeNode(t, "worker.a", aBranch, shaRew, nil)
			h.pumpReconcile(t)
		}
	}
	stBefore := h.nodeCtrl.snapshot(h.runID, "worker.a")
	assert.Equal(t, uint64(4), stBefore.epoch, "three reworks must be allowed for a 3-branch merge default")

	h.completeNode(t, "worker.a", aBranch, shaRew, nil)
	h.pumpReconcile(t)
	_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: "worker.a",
		SourceEpoch:    4,
		TargetBranch:   mergeBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusReworkSource,
			TargetBranch:    mergeBranch,
			LatestTargetSHA: shaMerge,
			FailureReport:   "rebase conflict",
		},
	})
	require.NoError(t, err)
	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, st.Status)
	assert.Contains(t, st.ErrorMessage, "max_reworks (3)")
}

func TestRunActor_MergeReworkLimitDefaultsStreamingStaticCardinality(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-streaming-static")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}

worker "c" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "C"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.a, worker.b, worker.c]
}
`,
	})

	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	aBranch := git.WorkBranchName(h.runID, "worker.a")
	h.completeNode(t, "worker.a", aBranch, shaW1, nil)
	h.pumpReconcile(t)

	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
	deliverNotice := func(epoch uint64) {
		_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
			RunID:          h.runID,
			MergeNodeAddr:  "merge.integrate",
			MergeEpoch:     1,
			SourceNodeAddr: "worker.a",
			SourceEpoch:    epoch,
			TargetBranch:   mergeBranch,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusReworkSource,
				TargetBranch:    mergeBranch,
				LatestTargetSHA: shaMerge,
				FailureReport:   "rebase conflict",
			},
		})
		require.NoError(t, err)
		h.pumpReconcile(t)
	}
	for epoch := uint64(1); epoch <= 3; epoch++ {
		deliverNotice(epoch)
		assert.Equal(t, epoch+1, h.nodeCtrl.snapshot(h.runID, "worker.a").epoch, "streaming 3-branch merge must allow rework %d before siblings publish", epoch)
		if epoch < 3 {
			h.completeNode(t, "worker.a", aBranch, shaRew, nil)
			h.pumpReconcile(t)
		}
	}
	h.completeNode(t, "worker.a", aBranch, shaRew, nil)
	h.pumpReconcile(t)
	deliverNotice(4)
	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, st.Status)
	assert.Contains(t, st.ErrorMessage, "max_reworks (3)")
}

func TestRunActor_MergeReworkLimitDefaultsStreamingStaticSet(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sourcesExpr string
		legacy            bool
	}{
		{name: "distinct_set", sourcesExpr: "toset([worker.a, worker.b, worker.c])"},
		{name: "overlapping_set", sourcesExpr: "toset([worker.a, worker.b, worker.a, worker.c])"},
		{name: "legacy_distinct_set", sourcesExpr: "toset([worker.a, worker.b, worker.c])", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newRunHarness(t, "run-merge-rework-streaming-static-set")
			hclText := strings.Replace(mergeReworkStaticTripleHCL(""), "sources  = [worker.a, worker.b, worker.c]", "sources  = "+tc.sourcesExpr, 1)
			var mutate func([]plan.NodeSpec)
			if tc.legacy {
				mutate = func(nodes []plan.NodeSpec) {
					for i := range nodes {
						if nodes[i].Address != "merge.integrate" {
							continue
						}
						cfg := nodes[i].Config.AsValueMap()
						delete(cfg, "max_reworks")
						delete(cfg, "max_reworks_set")
						nodes[i].Config = cty.ObjectVal(cfg)
					}
				}
			}
			meta, _ := buildAndStoreMutatedSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": hclText}, mutate)
			_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
				RunID:       h.runID,
				Namespace:   "default",
				PlanBlobKey: meta.Key,
				PlanSHA256:  meta.SHA256,
			})
			require.NoError(t, err)

			aBranch := git.WorkBranchName(h.runID, "worker.a")
			h.completeNode(t, "worker.a", aBranch, shaW1, nil)
			h.pumpReconcile(t)
			mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
			deliverNotice := func(epoch uint64) {
				_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
					RunID:          h.runID,
					MergeNodeAddr:  "merge.integrate",
					MergeEpoch:     1,
					SourceNodeAddr: "worker.a",
					SourceEpoch:    epoch,
					TargetBranch:   mergeBranch,
					Result: runner.MergeCandidateResult{
						Status:          runner.MergeStatusReworkSource,
						TargetBranch:    mergeBranch,
						LatestTargetSHA: shaMerge,
						FailureReport:   "rebase conflict",
					},
				})
				require.NoError(t, err)
				h.pumpReconcile(t)
			}
			for epoch := uint64(1); epoch <= 3; epoch++ {
				deliverNotice(epoch)
				assert.Equal(t, epoch+1, h.nodeCtrl.snapshot(h.runID, "worker.a").epoch, "streaming static set must allow rework %d before siblings publish", epoch)
				if epoch < 3 {
					h.completeNode(t, "worker.a", aBranch, shaRew, nil)
					h.pumpReconcile(t)
				}
			}
			h.completeNode(t, "worker.a", aBranch, shaRew, nil)
			h.pumpReconcile(t)
			deliverNotice(4)
			st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
			require.NoError(t, err)
			assert.Equal(t, run.RunStatusFailed, st.Status)
			assert.Contains(t, st.ErrorMessage, "max_reworks (3)")
		})
	}
}

func TestRunActor_MergeReworkLimitDefaultsStreamingDynamicCardinality(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-streaming-dynamic")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": mergeReworkBasepairHCLWithMaxReworks("", "d1", "d2", "d3"),
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		Namespace:   "default",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	planBranch := git.WorkBranchName(h.runID, "worker.plan_slices")
	h.completeNode(t, "worker.plan_slices", planBranch, shaBase, nil)
	d1Addr := implementInstanceAddr("d1")
	d1Branch := git.WorkBranchName(h.runID, d1Addr)
	h.completeNode(t, d1Addr, d1Branch, shaW1, nil)
	h.pumpReconcile(t)

	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
	deliverNotice := func(epoch uint64) {
		_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
			RunID:          h.runID,
			MergeNodeAddr:  "merge.integrate",
			MergeEpoch:     1,
			SourceNodeAddr: d1Addr,
			SourceEpoch:    epoch,
			TargetBranch:   mergeBranch,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusReworkSource,
				TargetBranch:    mergeBranch,
				LatestTargetSHA: shaMerge,
				FailureReport:   "rebase conflict",
			},
		})
		require.NoError(t, err)
		h.pumpReconcile(t)
	}
	for epoch := uint64(1); epoch <= 3; epoch++ {
		deliverNotice(epoch)
		assert.Equal(t, epoch+1, h.nodeCtrl.snapshot(h.runID, d1Addr).epoch, "streaming expanded dynamic_worker must allow rework %d before sibling instances publish", epoch)
		if epoch < 3 {
			h.completeNode(t, d1Addr, d1Branch, shaRew, nil)
			h.pumpReconcile(t)
		}
	}
	h.completeNode(t, d1Addr, d1Branch, shaRew, nil)
	h.pumpReconcile(t)
	deliverNotice(4)
	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, st.Status)
	assert.Contains(t, st.ErrorMessage, "max_reworks (3)")
}

func TestRunActor_MergeReworkLimitDefaultsStreamingExpandedValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sourcesExpr string
		budget            uint64
	}{
		{name: "values_map", sourcesExpr: "values(dynamic_worker.implement_slices.workers)", budget: 3},
		{name: "for_comprehension", sourcesExpr: "[for _, instance in dynamic_worker.implement_slices.workers : instance]", budget: 3},
		{name: "set_duplicate_unresolved", sourcesExpr: `toset(concat(values(dynamic_worker.implement_slices.workers), [dynamic_worker.implement_slices.workers["d1"]]))`, budget: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newRunHarness(t, "run-merge-rework-streaming-values")
			hclText := strings.Replace(
				mergeReworkBasepairHCLWithMaxReworks("", "d1", "d2", "d3"),
				"sources     = dynamic_worker.implement_slices",
				"sources     = "+tc.sourcesExpr,
				1,
			)
			meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": hclText})
			_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
				RunID:       h.runID,
				Namespace:   "default",
				PlanBlobKey: meta.Key,
				PlanSHA256:  meta.SHA256,
			})
			require.NoError(t, err)
			planBranch := git.WorkBranchName(h.runID, "worker.plan_slices")
			h.completeNode(t, "worker.plan_slices", planBranch, shaBase, nil)
			d1Addr := implementInstanceAddr("d1")
			d1Branch := git.WorkBranchName(h.runID, d1Addr)
			h.completeNode(t, d1Addr, d1Branch, shaW1, nil)
			h.pumpReconcile(t)

			mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
			deliverNotice := func(epoch uint64) {
				_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
					RunID:          h.runID,
					MergeNodeAddr:  "merge.integrate",
					MergeEpoch:     1,
					SourceNodeAddr: d1Addr,
					SourceEpoch:    epoch,
					TargetBranch:   mergeBranch,
					Result: runner.MergeCandidateResult{
						Status:          runner.MergeStatusReworkSource,
						TargetBranch:    mergeBranch,
						LatestTargetSHA: shaMerge,
						FailureReport:   "rebase conflict",
					},
				})
				require.NoError(t, err)
				h.pumpReconcile(t)
			}
			for epoch := uint64(1); epoch <= tc.budget; epoch++ {
				deliverNotice(epoch)
				assert.Equal(t, epoch+1, h.nodeCtrl.snapshot(h.runID, d1Addr).epoch, "must accept rework %d while sibling items remain unknown", epoch)
				if epoch < tc.budget {
					h.completeNode(t, d1Addr, d1Branch, shaRew, nil)
					h.pumpReconcile(t)
				}
			}
			h.completeNode(t, d1Addr, d1Branch, shaRew, nil)
			h.pumpReconcile(t)
			deliverNotice(tc.budget + 1)
			st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
			require.NoError(t, err)
			assert.Equal(t, run.RunStatusFailed, st.Status)
			assert.Contains(t, st.ErrorMessage, fmt.Sprintf("max_reworks (%d)", tc.budget))
		})
	}
}

func TestRunActor_MergeReworkLimitDefaultsToDynamicResolvedBranchCount(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-dynamic-default")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": mergeReworkBasepairHCLWithMaxReworks("", "d1", "d2"),
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		Namespace:   "default",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	planBranch := git.WorkBranchName(h.runID, "worker.plan_slices")
	h.completeNode(t, "worker.plan_slices", planBranch, shaBase, nil)
	d1Addr := implementInstanceAddr("d1")
	d2Addr := implementInstanceAddr("d2")
	d1Branch := git.WorkBranchName(h.runID, d1Addr)
	h.completeNode(t, d1Addr, d1Branch, shaW1, nil)
	h.completeNode(t, d2Addr, git.WorkBranchName(h.runID, d2Addr), shaW2, nil)
	h.pumpReconcile(t)

	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
	deliverNotice := func(epoch uint64) {
		_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
			RunID:          h.runID,
			MergeNodeAddr:  "merge.integrate",
			MergeEpoch:     1,
			SourceNodeAddr: d1Addr,
			SourceEpoch:    epoch,
			TargetBranch:   mergeBranch,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusReworkSource,
				TargetBranch:    mergeBranch,
				LatestTargetSHA: shaMerge,
				FailureReport:   "rebase conflict",
			},
		})
		require.NoError(t, err)
		h.pumpReconcile(t)
	}
	for epoch := uint64(1); epoch <= 2; epoch++ {
		deliverNotice(epoch)
		h.completeNode(t, d1Addr, d1Branch, shaRew, nil)
		h.pumpReconcile(t)
	}
	assert.Equal(t, uint64(3), h.nodeCtrl.snapshot(h.runID, d1Addr).epoch, "two dynamic branches must default to two reworks")
	deliverNotice(3)
	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, st.Status)
	assert.Contains(t, st.ErrorMessage, "max_reworks (2)")
}

func TestRunActor_MergeReworkLimitLegacyArchiveExplicitBudget(t *testing.T) {
	t.Parallel()
	for _, explicit := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("explicit_%d", explicit), func(t *testing.T) {
			t.Parallel()
			h := newRunHarness(t, fmt.Sprintf("run-merge-rework-legacy-%d", explicit))
			meta, _ := buildAndStoreMutatedSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
				"main.sofa.hcl": mergeReworkStaticTripleHCL(fmt.Sprintf("  max_reworks = %d\n", explicit)),
			}, func(nodes []plan.NodeSpec) {
				for i := range nodes {
					if nodes[i].Address != "merge.integrate" {
						continue
					}
					cfg := nodes[i].Config.AsValueMap()
					delete(cfg, "max_reworks_set")
					nodes[i].Config = cty.ObjectVal(cfg)
				}
			})
			_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
				RunID:       h.runID,
				Namespace:   "default",
				PlanBlobKey: meta.Key,
				PlanSHA256:  meta.SHA256,
			})
			require.NoError(t, err)

			aBranch := git.WorkBranchName(h.runID, "worker.a")
			h.completeNode(t, "worker.a", aBranch, shaW1, nil)
			h.completeNode(t, "worker.b", git.WorkBranchName(h.runID, "worker.b"), shaW2, nil)
			h.completeNode(t, "worker.c", git.WorkBranchName(h.runID, "worker.c"), shaW3, nil)
			h.pumpReconcile(t)

			mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
			deliverNotice := func(epoch uint64) {
				_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
					RunID:          h.runID,
					MergeNodeAddr:  "merge.integrate",
					MergeEpoch:     1,
					SourceNodeAddr: "worker.a",
					SourceEpoch:    epoch,
					TargetBranch:   mergeBranch,
					Result: runner.MergeCandidateResult{
						Status:          runner.MergeStatusReworkSource,
						TargetBranch:    mergeBranch,
						LatestTargetSHA: shaMerge,
						FailureReport:   "rebase conflict",
					},
				})
				require.NoError(t, err)
				h.pumpReconcile(t)
			}
			for epoch := uint64(1); epoch <= uint64(explicit); epoch++ {
				deliverNotice(epoch)
				h.completeNode(t, "worker.a", aBranch, shaRew, nil)
				h.pumpReconcile(t)
			}
			assert.Equal(t, uint64(explicit+1), h.nodeCtrl.snapshot(h.runID, "worker.a").epoch,
				"an explicit legacy archived budget must not be replaced by the branch count")
			deliverNotice(uint64(explicit + 1))
			st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
			require.NoError(t, err)
			assert.Equal(t, run.RunStatusFailed, st.Status)
			assert.Contains(t, st.ErrorMessage, fmt.Sprintf("max_reworks (%d)", explicit))
		})
	}
}

func TestRunActor_MergeReworkNullOverrideStreaming(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-null-override")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": mergeReworkStaticTripleHCL("  max_reworks = 0\n"),
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		Namespace:   "default",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		NodeOverrides: map[string]run.PersistedNodeOverride{
			"merge.integrate": {OverlayHCL: "max_reworks = null\n", Mode: diverge.OverrideModeMerge},
		},
	})
	require.NoError(t, err)

	aBranch := git.WorkBranchName(h.runID, "worker.a")
	h.completeNode(t, "worker.a", aBranch, shaW1, nil)
	h.pumpReconcile(t)

	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
	deliverNotice := func(epoch uint64) {
		_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
			RunID:          h.runID,
			MergeNodeAddr:  "merge.integrate",
			MergeEpoch:     1,
			SourceNodeAddr: "worker.a",
			SourceEpoch:    epoch,
			TargetBranch:   mergeBranch,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusReworkSource,
				TargetBranch:    mergeBranch,
				LatestTargetSHA: shaMerge,
				FailureReport:   "rebase conflict",
			},
		})
		require.NoError(t, err)
		h.pumpReconcile(t)
	}
	for epoch := uint64(1); epoch <= 3; epoch++ {
		deliverNotice(epoch)
		h.completeNode(t, "worker.a", aBranch, shaRew, nil)
		h.pumpReconcile(t)
	}
	assert.Equal(t, uint64(4), h.nodeCtrl.snapshot(h.runID, "worker.a").epoch,
		"clearing max_reworks with null must default to the branch count while streaming")
	deliverNotice(4)
	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, st.Status)
	assert.Contains(t, st.ErrorMessage, "max_reworks (3)")
}

func mergeReworkStaticTripleHCL(maxReworksClause string) string {
	return fmt.Sprintf(`
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}

worker "c" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "C"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.a, worker.b, worker.c]
  %s}
`, maxReworksClause)
}

func TestRunActor_MergeExplicitMaxReworksOverridesBranchCount(t *testing.T) {
	t.Parallel()
	for _, explicit := range []int{0, 1} {
		t.Run(fmt.Sprintf("max_reworks_%d", explicit), func(t *testing.T) {
			t.Parallel()
			h := newRunHarness(t, fmt.Sprintf("run-merge-rework-explicit-%d", explicit))
			meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
				"main.sofa.hcl": fmt.Sprintf(`
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}

worker "c" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "C"
}

merge "integrate" {
  upstream    = source.project
  sources     = [worker.a, worker.b, worker.c]
  max_reworks = %d
}
`, explicit),
			})

			_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
				RunID:       h.runID,
				PlanBlobKey: meta.Key,
				PlanSHA256:  meta.SHA256,
			})
			require.NoError(t, err)

			aBranch := git.WorkBranchName(h.runID, "worker.a")
			h.completeNode(t, "worker.a", aBranch, shaW1, nil)
			h.completeNode(t, "worker.b", git.WorkBranchName(h.runID, "worker.b"), shaW2, nil)
			h.completeNode(t, "worker.c", git.WorkBranchName(h.runID, "worker.c"), shaRew, nil)
			h.pumpReconcile(t)

			mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
			deliverNotice := func(epoch uint64) {
				_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
					RunID:          h.runID,
					MergeNodeAddr:  "merge.integrate",
					MergeEpoch:     1,
					SourceNodeAddr: "worker.a",
					SourceEpoch:    epoch,
					TargetBranch:   mergeBranch,
					Result: runner.MergeCandidateResult{
						Status:          runner.MergeStatusReworkSource,
						TargetBranch:    mergeBranch,
						LatestTargetSHA: shaMerge,
						FailureReport:   "rebase conflict",
					},
				})
				require.NoError(t, err)
				h.pumpReconcile(t)
			}
			deliverNotice(1)
			if explicit == 1 {
				assert.Equal(t, uint64(2), h.nodeCtrl.snapshot(h.runID, "worker.a").epoch, "explicit max_reworks=1 must allow exactly one rework")
				h.completeNode(t, "worker.a", aBranch, shaRew, nil)
				h.pumpReconcile(t)
				deliverNotice(2)
			}
			st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
			require.NoError(t, err)
			assert.Equal(t, run.RunStatusFailed, st.Status)
			assert.Contains(t, st.ErrorMessage, fmt.Sprintf("max_reworks (%d)", explicit))
		})
	}
}

func TestRunActor_RerunExclusiveMergeCascade(t *testing.T) {
	t.Parallel()

	// A rerun of worker.w1 after its merge into the Run-exclusive managed branch is ACCEPTED:
	// the downstream merge node is cancelled and reset with MergeEpoch++, the worker epoch bumps,
	// and the cascade converges on a fresh integration commit. (The former explicit
	// merge.target_branch refusal is now covered by the merge schema rejection test.)
	hExcl := newRunHarness(t, "run-rerun-excl")
	metaExcl, _ := buildAndStoreSofaPlan(t, hExcl.ctx, hExcl.blobStore, hExcl.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

merge "local_int" {
  upstream     = source.project
  sources      = [worker.w1]
}
`,
	})
	_, err := hExcl.runActor.StartRun(hExcl.ctx, &run.StartRunReq{
		RunID:       hExcl.runID,
		PlanBlobKey: metaExcl.Key,
		PlanSHA256:  metaExcl.SHA256,
	})
	require.NoError(t, err)

	exclW1Branch := git.WorkBranchName(hExcl.runID, "worker.w1")
	exclMergeBranch := git.WorkBranchName(hExcl.runID, "merge.local_int")
	hExcl.completeNode(t, "worker.w1", exclW1Branch, shaW1, nil)
	_, err = hExcl.runActor.OnMergeCandidateResult(hExcl.ctx, &merge.MergeCandidateNotification{
		RunID:          hExcl.runID,
		MergeNodeAddr:  "merge.local_int",
		MergeEpoch:     1,
		SourceNodeAddr: "worker.w1",
		SourceEpoch:    1,
		TargetBranch:   exclMergeBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    exclMergeBranch,
			LatestTargetSHA: shaMerge,
			MergedCommitSHA: shaMerge,
		},
	})
	require.NoError(t, err)

	okResp, err := hExcl.runClient.RerunNode(hExcl.ctx, &run.RerunNodeReq{NodeAddr: "worker.w1"})
	require.NoError(t, err)
	assert.True(t, okResp.Accepted)
	assert.Equal(t, uint64(2), hExcl.nodeCtrl.snapshot(hExcl.runID, "worker.w1").epoch)
	assert.NotEmpty(t, hExcl.mergeCtrl.cancelSnapshots())

	hExcl.completeNode(t, "worker.w1", exclW1Branch, shaRew, nil)
	enq := hExcl.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enq, 2)
	assert.Equal(t, uint64(2), enq[1].MergeEpoch)
	assert.Equal(t, uint64(2), enq[1].SourceEpoch)
}

func TestRunActor_PauseAndPauseImmediateResumeAndDeferredDeleteCleanup(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-pause-del-001")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

worker "w2" {
  upstream      = worker.w1
  model         = "gpt-5"
  system_prompt = "W2"
}

preserve "keep_w1" {
  branch = worker.w1.work_branch
}
`,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	// A cooperative pause while w1 is RUNNING -> Run enters PAUSING; w1 hands its work in (PAUSED)
	// -> Run enters PAUSED without ever starting w2!
	pResp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPausing, pResp.Status)
	w1PauseCalls := h.nodeCtrl.snapshot(h.runID, "worker.w1").pauseCalls
	require.Len(t, w1PauseCalls, 1)
	assert.False(t, w1PauseCalls[0].Force, "a plain Pause must ask the worker to hand in, not abort it")

	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:      h.runID,
		NodeAddr:   "worker.w1",
		Epoch:      h.nodeCtrl.snapshot(h.runID, "worker.w1").epoch,
		Status:     run.StatusPaused,
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	handInState, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, handInState.Status,
		"w1 was the only worker in flight, so its hand-in settles the Run")
	assert.Equal(t, run.StatusPending, h.nodeCtrl.snapshot(h.runID, "worker.w2").status,
		"the downstream worker must never start while the Run is paused")

	w1Branch := git.WorkBranchName(h.runID, "worker.w1")
	ckpt1 := git.CheckpointBranchName(h.runID, "worker.w1", 1)
	// Register branches in RunActor ledger just like NodeActor does in production.
	_, err = h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
		RunID: h.runID, NodeAddr: "worker.w1", Epoch: 1,
		RepoURL: "https://github.com/example/sofa.git", Branch: ckpt1, BaseSHA: shaBase, Kind: git.KindCheckpointBranch,
	})
	require.NoError(t, err)
	_, err = h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
		RunID: h.runID, NodeAddr: "worker.w1", Epoch: 1,
		RepoURL: "https://github.com/example/sofa.git", Branch: w1Branch, BaseSHA: shaBase, Kind: git.KindWorkBranch,
	})
	require.NoError(t, err)

	h.completeNode(t, "worker.w1", w1Branch, shaW1, nil)
	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, st.Status)
	assert.Equal(t, run.StatusPending, h.nodeCtrl.snapshot(h.runID, "worker.w2").status)

	// ResumeRun -> dispatches w2; then Pause("immediate") -> aborts w2 & increments epoch -> ResumeRun -> w2 finishes -> SUCCEEDED!
	_, err = h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	assert.Equal(t, run.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w2").status)

	immResp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, immResp.Status)
	assert.Equal(t, uint64(2), h.nodeCtrl.snapshot(h.runID, "worker.w2").epoch)

	_, err = h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)

	w2Branch := git.WorkBranchName(h.runID, "worker.w2")
	ckpt2 := git.CheckpointBranchName(h.runID, "worker.w2", 3)
	_, err = h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
		RunID: h.runID, NodeAddr: "worker.w2", Epoch: 3,
		RepoURL: "https://github.com/example/sofa.git", Branch: ckpt2, BaseSHA: shaW1, Kind: git.KindCheckpointBranch,
	})
	require.NoError(t, err)
	_, err = h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
		RunID: h.runID, NodeAddr: "worker.w2", Epoch: 3,
		RepoURL: "https://github.com/example/sofa.git", Branch: w2Branch, BaseSHA: shaW1, Kind: git.KindWorkBranch,
	})
	require.NoError(t, err)

	h.completeNode(t, "worker.w2", w2Branch, shaW2, nil)
	st, err = h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusSucceeded, st.Status)

	// Zero deletions while SUCCEEDED!
	assert.Empty(t, h.gitAdapter.deleted())
	_, err = h.blobStore.Stat(h.ctx, meta.Key)
	require.NoError(t, err)

	// DeleteRun -> deletes ckpt1, ckpt2, w2Branch while PRESERVING main and keep_w1 (w1Branch),
	// deletes runs/<run_id>/ blobs, deletes ConfigActor run scope, and removes from OperatorActor!
	delResp, err := h.runClient.DeleteRun(h.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	assert.True(t, delResp.Deleted)

	deletedBranches := make([]string, 0, len(h.gitAdapter.deleted()))
	for _, b := range h.gitAdapter.deleted() {
		deletedBranches = append(deletedBranches, b.Branch)
	}
	assert.NotContains(t, deletedBranches, "main")
	assert.NotContains(t, deletedBranches, w1Branch, "preserve block must protect worker.w1.work_branch")
	assert.ElementsMatch(t, []string{
		ckpt1, ckpt2, w2Branch,
		git.BaseBranchName(h.runID, "worker.w1"),
		git.BaseBranchName(h.runID, "worker.w2"),
	}, deletedBranches)

	_, statErr := h.blobStore.Stat(h.ctx, meta.Key)
	assert.ErrorIs(t, statErr, blob.ErrNotFound)

	assert.Contains(t, h.cfgMgr.deletedRuns, h.runID)
	opSummary, err := h.opActor.GetRunSummary(h.ctx, &run.GetRunSummaryReq{RunID: h.runID})
	require.NoError(t, err)
	assert.False(t, opSummary.Found)
}

func TestRunActor_EmptyDynamicZeroCandidateMergeMaxReworksAndDecisions(t *testing.T) {
	t.Parallel()

	// Part 1: Empty dynamic_worker -> 0-candidate merge immediately SUCCEEDS without stalling.
	hEmpty := newRunHarness(t, "run-empty-dyn")
	metaEmpty, _ := buildAndStoreSofaPlan(t, hEmpty.ctx, hEmpty.blobStore, hEmpty.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

dynamic_worker "checks" {
  workers = [
    for item_key, item_value in tomap({}) : {
      name          = item_key
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Run ${item_key}"
    }
  ]
}

merge "integrate" {
  upstream     = source.project
  sources      = dynamic_worker.checks
}

output "merged" {
  value = merge.integrate.work_branch
}

output "merged_sha" {
  value = merge.integrate.commit_sha
}
`,
	})
	startResp, err := hEmpty.runClient.StartRun(hEmpty.ctx, &run.StartRunReq{
		RunID:       hEmpty.runID,
		PlanBlobKey: metaEmpty.Key,
		PlanSHA256:  metaEmpty.SHA256,
	})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusSucceeded, startResp.Status)
	assert.Empty(t, hEmpty.mergeCtrl.enqueuedSnapshots())

	stEmpty, err := hEmpty.runClient.GetRunState(hEmpty.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	outVal, err := stEmpty.Outputs["merged"].DecodeValue()
	require.NoError(t, err)
	assert.Equal(t, git.WorkBranchName(hEmpty.runID, "merge.integrate"), outVal.AsString())
	shaVal, err := stEmpty.Outputs["merged_sha"].DecodeValue()
	require.NoError(t, err)
	assert.Equal(t, shaBase, shaVal.AsString(), "zero-candidate merge must converge at BaseSHA")

	// Part 2: RegisterManagedBranch protects source branch, WAITING_HUMAN + ListDecisions,
	// and merge max_reworks exhaustion transitions Run to FAILED.
	hDec := newRunHarness(t, "run-dec-maxrew")
	metaDec, _ := buildAndStoreSofaPlan(t, hDec.ctx, hDec.blobStore, hDec.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

merge "integrate" {
  upstream     = source.project
  sources      = [worker.w1]
  max_reworks  = 0
}
`,
	})
	_, err = hDec.runClient.StartRun(hDec.ctx, &run.StartRunReq{
		RunID:       hDec.runID,
		PlanBlobKey: metaDec.Key,
		PlanSHA256:  metaDec.SHA256,
	})
	require.NoError(t, err)

	// Attempting to register protected source branch "main" returns lossless ErrProtectedSourceBranch.
	regResp, regErr := hDec.runActor.RegisterManagedBranch(hDec.ctx, &run.RegisterManagedBranchReq{
		RunID: hDec.runID, NodeAddr: "worker.w1", Epoch: 1,
		RepoURL: "https://github.com/example/sofa.git", Branch: "main", BaseSHA: shaBase, Kind: git.KindWorkBranch,
	})
	require.NoError(t, regErr)
	require.Equal(t, run.ErrCodeProtectedSourceBranch, regResp.ErrorCode)

	// Simulate WAITING_HUMAN + ListDecisions.
	hDec.nodeCtrl.mu.Lock()
	hDec.nodeCtrl.getOrInit(hDec.runID, "worker.w1").status = run.StatusWaitingHuman
	hDec.nodeCtrl.getOrInit(hDec.runID, "worker.w1").cards = []run.DecisionCard{
		{CardID: "card-1", RunID: hDec.runID, NodeAddr: "worker.w1", Epoch: 1, Status: run.DecisionStatusPending, Question: "Proceed?"},
	}
	hDec.nodeCtrl.mu.Unlock()
	_, err = hDec.runActor.OnNodeEvent(hDec.ctx, &run.NodeEventNotification{
		RunID: hDec.runID, NodeAddr: "worker.w1", Epoch: 1, Status: run.StatusWaitingHuman,
	})
	require.NoError(t, err)

	stDec, err := hDec.runClient.GetRunState(hDec.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusWaitingHuman, stDec.Status)

	decs, err := hDec.runClient.ListDecisions(hDec.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err)
	require.Len(t, decs.Decisions, 1)
	assert.Equal(t, "card-1", decs.Decisions[0].CardID)

	// Complete w1 and trigger MergeStatusReworkSource with max_reworks=0 -> Run FAILED!
	w1Branch := git.WorkBranchName(hDec.runID, "worker.w1")
	hDec.completeNode(t, "worker.w1", w1Branch, shaW1, nil)
	_, err = hDec.runActor.OnMergeCandidateResult(hDec.ctx, &merge.MergeCandidateNotification{
		RunID:          hDec.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: "worker.w1",
		SourceEpoch:    1,
		Result: runner.MergeCandidateResult{
			Status:        runner.MergeStatusReworkSource,
			FailureReport: "conflict",
		},
	})
	require.NoError(t, err)
	stFailed, err := hDec.runClient.GetRunState(hDec.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, stFailed.Status)
	assert.Contains(t, stFailed.ErrorMessage, "max_reworks")
}

type syncFailNodeController struct {
	*fakeNodeController
	failAddr string
	failMsg  string
}

func (s *syncFailNodeController) StartOrResume(_ context.Context, _ string, canonicalNodeAddr string, _ *run.StartOrResumeReq) (*run.StartOrResumeResp, error) {
	if canonicalNodeAddr == s.failAddr {
		return &run.StartOrResumeResp{
			Accepted:     false,
			Epoch:        1,
			Status:       run.StatusFailed,
			ErrorMessage: s.failMsg,
		}, nil
	}
	return &run.StartOrResumeResp{Accepted: true, Epoch: 1, Status: run.StatusRunning}, nil
}

type fakeProcessLister struct {
	mu        sync.Mutex
	processes []registry.ProcessRecord
	err       error
	calls     int
}

func (f *fakeProcessLister) ListProcesses(_ context.Context, _ *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return &registry.ListProcessesResp{
		Processes: slices.Clone(f.processes),
	}, nil
}

type actionDispatchCall struct {
	AppID string
	Req   runner.ExecuteActionRequest
}

// fakeWorkerActionDispatcher records `execute_action` invocations and replays queued
// responses so after-chain tests stay deterministic.
type fakeWorkerActionDispatcher struct {
	mu     sync.Mutex
	calls  []actionDispatchCall
	queued []runner.ExecuteActionResponse
	err    error
	onCall func(appID string, req runner.ExecuteActionRequest) (runner.ExecuteActionResponse, error)
	// pollCalls records every `poll_trap` invocation; pollQueued replays canned poll outcomes.
	pollCalls  []pollTrapCall
	pollQueued []runner.PollTrapResponse
	pollErr    error
	onPoll     func(appID string, req runner.PollTrapRequest) (runner.PollTrapResponse, error)
	// pollMutate corrupts an already stamped reply so a test can replay a reply that violates
	// one fencing rule. It runs in the dispatch goroutine, outside the actor lock.
	pollMutate func(req runner.PollTrapRequest, resp *runner.PollTrapResponse)
}

// pollTrapCall is one recorded `poll_trap` dispatch.
type pollTrapCall struct {
	AppID string
	Req   runner.PollTrapRequest
}

// PollTrap records the dispatch and replays the queued outcome. A queued response that does not
// echo the request identity is stamped with it, so tests only assert on the interesting fields.
func (f *fakeWorkerActionDispatcher) PollTrap(_ context.Context, appID string, req runner.PollTrapRequest) (runner.PollTrapResponse, error) {
	f.mu.Lock()
	f.pollCalls = append(f.pollCalls, pollTrapCall{AppID: appID, Req: req})
	var resp runner.PollTrapResponse
	if len(f.pollQueued) > 0 {
		resp = f.pollQueued[0]
		f.pollQueued = f.pollQueued[1:]
	} else {
		resp = runner.PollTrapResponse{State: "WAITING", Summary: "pending"}
	}
	err := f.pollErr
	fn := f.onPoll
	mutate := f.pollMutate
	f.mu.Unlock()
	resp = stampPollResponse(req, resp)
	if mutate != nil {
		mutate(req, &resp)
	}
	if fn != nil {
		return fn(appID, req)
	}
	return resp, err
}

// stampPollResponse fills the fencing identity of a canned response from its request.
func stampPollResponse(req runner.PollTrapRequest, resp runner.PollTrapResponse) runner.PollTrapResponse {
	if resp.ProcessID == "" {
		resp.ProcessID = req.ProcessID
	}
	if resp.RunID == "" {
		resp.RunID = req.RunID
	}
	if resp.HostNodeAddr == "" {
		resp.HostNodeAddr = req.HostNodeAddr
	}
	if resp.Epoch == 0 {
		resp.Epoch = req.Epoch
	}
	if resp.StepIndex == 0 {
		resp.StepIndex = req.StepIndex
	}
	if resp.ExpectedHeadSHA == "" {
		resp.ExpectedHeadSHA = req.ExpectedHeadSHA
	}
	resp.Accepted = true
	return resp
}

// setPollMutate installs a reply corruptor used by the fencing tests.
func (f *fakeWorkerActionDispatcher) setPollMutate(mutate func(req runner.PollTrapRequest, resp *runner.PollTrapResponse)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pollMutate = mutate
}

// setPollHook installs a full reply override used by the delayed-reply test.
func (f *fakeWorkerActionDispatcher) setPollHook(fn func(appID string, req runner.PollTrapRequest) (runner.PollTrapResponse, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onPoll = fn
}

// queuePolls appends canned poll outcomes.
func (f *fakeWorkerActionDispatcher) queuePolls(responses ...runner.PollTrapResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pollQueued = append(f.pollQueued, responses...)
}

// pollCallSnapshot returns the recorded poll dispatches.
func (f *fakeWorkerActionDispatcher) pollCallSnapshot() []pollTrapCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pollCalls)
}

// pollCount returns how many poll attempts were dispatched.
func (f *fakeWorkerActionDispatcher) pollCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pollCalls)
}

func (f *fakeWorkerActionDispatcher) ExecuteAction(_ context.Context, appID string, req runner.ExecuteActionRequest) (runner.ExecuteActionResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, actionDispatchCall{AppID: appID, Req: req})
	var resp runner.ExecuteActionResponse
	if len(f.queued) > 0 {
		resp = f.queued[0]
		f.queued = f.queued[1:]
	} else {
		resp = runner.ExecuteActionResponse{Accepted: true}
	}
	err := f.err
	fn := f.onCall
	f.mu.Unlock()
	if fn != nil {
		return fn(appID, req)
	}
	return resp, err
}

func (f *fakeWorkerActionDispatcher) queue(responses ...runner.ExecuteActionResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queued = append(f.queued, responses...)
}

func (f *fakeWorkerActionDispatcher) dispatchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeWorkerActionDispatcher) callsSnapshot() []actionDispatchCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

type cleanupCall struct {
	AppID string
	Req   runner.CleanupRunRequest
}

type fakeWorkerCleaner struct {
	mu     sync.Mutex
	calls  []cleanupCall
	onCall func(ctx context.Context, appID string, req runner.CleanupRunRequest) (runner.CleanupRunResponse, error)
}

func (f *fakeWorkerCleaner) CleanupRun(ctx context.Context, appID string, req runner.CleanupRunRequest) (runner.CleanupRunResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, cleanupCall{AppID: appID, Req: req})
	fn := f.onCall
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, appID, req)
	}
	return runner.CleanupRunResponse{Removed: true}, nil
}

func (f *fakeWorkerCleaner) snapshotCalls() []cleanupCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func TestRunActor_DispatchDecoupledAndDeleteRunCleansWorkerBundles(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-decouple-del-001")

	procLister := &fakeProcessLister{
		processes: []registry.ProcessRecord{
			{ProcessID: "p-healthy-1", AppID: "sofa-worker-1", Status: registry.StatusHealthy},
			{ProcessID: "p-healthy-1b", AppID: "sofa-worker-1", Status: registry.StatusHealthy}, // duplicate AppID
			{ProcessID: "p-suspect-2", AppID: "sofa-worker-2", Status: registry.StatusSuspect},
			{ProcessID: "p-dead-3", AppID: "sofa-worker-3", Status: registry.StatusDead},
			{ProcessID: "p-hung-4", AppID: "sofa-worker-hung", Status: registry.StatusHealthy},
		},
	}
	hungRelease := make(chan struct{})
	defer close(hungRelease)
	workerCleaner := &fakeWorkerCleaner{
		onCall: func(ctx context.Context, appID string, _ runner.CleanupRunRequest) (runner.CleanupRunResponse, error) {
			if appID == "sofa-worker-hung" {
				select {
				case <-ctx.Done():
					return runner.CleanupRunResponse{}, ctx.Err()
				case <-hungRelease:
				}
			}
			if appID == "sofa-worker-2" {
				return runner.CleanupRunResponse{}, errors.New("suspect worker unreachable")
			}
			return runner.CleanupRunResponse{Removed: true}, nil
		},
	}

	cpBundleRoot := filepath.Join(t.TempDir(), "cp-bundles")
	h.runActor = run.NewRunActor(withCompatNibClient(run.RunOptions{
		Hooks:                sofahooks.SofaRunHooks{},
		BlobStore:            h.blobStore,
		BundleCacheRoot:      cpBundleRoot,
		NodeController:       h.nodeCtrl,
		MergeController:      h.mergeCtrl,
		OperatorIndex:        &operatorAdapter{op: h.opActor},
		ConfigManager:        h.cfgMgr,
		EventPublisher:       h.events,
		ReminderScheduler:    h.remSched,
		GitAdapter:           h.gitAdapter,
		ProcessLister:        procLister,
		WorkerCleaner:        workerCleaner,
		WorkerCleanupTimeout: 80 * time.Millisecond,
	}))
	h.runActor.SetID(h.runID)
	h.runActor.SetStateManager(h.runSM)
	h.runClient = run.NewDirectRunClient(h.runActor)

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

module "sub" {
  source      = "./modules/sub"
  base_branch = worker.w1.work_branch
}

merge "final" {
  upstream     = source.project
  sources      = [worker.w1]
}
`,
		"modules/sub/main.sofa.hcl": `
variable "base_branch" {
  type = string
}

source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

worker "child" {
  upstream      = { source = source.project, ref = var.base_branch }
  model         = "gpt-5"
  system_prompt = "Child"
}

merge "sub_merge" {
  upstream     = { source = source.project, ref = var.base_branch }
  sources      = [worker.child]
}

output "child_branch" {
  value = merge.sub_merge.work_branch
}
`,
	})

	startResp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, startResp.Status)

	w1Req := h.nodeCtrl.snapshot(h.runID, "worker.w1").lastReq
	require.NotNil(t, w1Req)
	assert.Equal(t, "config", w1Req.BundlePath)
	assert.Equal(t, meta.Key, w1Req.PlanBlobKey)
	assert.Equal(t, meta.SHA256, w1Req.PlanSHA256)

	w1Branch := git.WorkBranchName(h.runID, "worker.w1")
	h.completeNode(t, "worker.w1", w1Branch, shaW1, nil)

	childReq := h.nodeCtrl.snapshot(h.runID, "module.sub.worker.child").lastReq
	require.NotNil(t, childReq)
	assert.Equal(t, "modules/sub", childReq.BundlePath)
	assert.Equal(t, meta.Key, childReq.PlanBlobKey)
	assert.Equal(t, meta.SHA256, childReq.PlanSHA256)

	childBranch := git.WorkBranchName(h.runID, "module.sub.worker.child")
	h.completeNode(t, "module.sub.worker.child", childBranch, shaW2, nil)

	enq := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enq, 2)
	byMerge := make(map[string]merge.EnqueueCandidateReq, len(enq))
	for _, e := range enq {
		byMerge[e.MergeNodeAddr] = e
	}
	assert.Equal(t, meta.Key, byMerge["merge.final"].PlanBlobKey)
	assert.Equal(t, meta.SHA256, byMerge["merge.final"].PlanSHA256)
	assert.Equal(t, "config", byMerge["merge.final"].BundlePath)
	assert.Equal(t, meta.Key, byMerge["module.sub.merge.sub_merge"].PlanBlobKey)
	assert.Equal(t, meta.SHA256, byMerge["module.sub.merge.sub_merge"].PlanSHA256)
	assert.Equal(t, "modules/sub", byMerge["module.sub.merge.sub_merge"].BundlePath)

	// No worker cleanup before DeleteRun.
	assert.Empty(t, workerCleaner.snapshotCalls())

	// DeleteRun invokes cleanup_run on HEALTHY/SUSPECT unique AppIDs, skips DEAD, ignores suspect errors, and bounds hung worker wait.
	delStart := time.Now()
	delResp, err := h.runClient.DeleteRun(h.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	assert.True(t, delResp.Deleted)
	assert.Less(t, time.Since(delStart), 1*time.Second, "DeleteRun must not block indefinitely on hung workers")

	calls := workerCleaner.snapshotCalls()
	gotAppIDs := make([]string, 0, len(calls))
	for _, c := range calls {
		assert.Equal(t, h.runID, c.Req.RunID)
		gotAppIDs = append(gotAppIDs, c.AppID)
	}
	assert.ElementsMatch(t, []string{"sofa-worker-1", "sofa-worker-2", "sofa-worker-hung"}, gotAppIDs)
	assert.NotContains(t, gotAppIDs, "sofa-worker-3")

	// Control-plane extraction dir must also be removed.
	entries, err := os.ReadDir(cpBundleRoot)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestRunActor_SyncStartOrResumeFailedTransitionsRunToFailed(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-sync-fail-001")
	h.runActor = run.NewRunActor(withCompatNibClient(run.RunOptions{
		Hooks:             sofahooks.SofaRunHooks{},
		BlobStore:         h.blobStore,
		BundleCacheRoot:   t.TempDir(),
		NodeController:    &syncFailNodeController{fakeNodeController: h.nodeCtrl, failAddr: "worker.w1", failMsg: "missing required managed env/secret keys: MISSING_SECRET"},
		MergeController:   h.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: h.opActor},
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        h.gitAdapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
	}))
	h.runActor.SetID(h.runID)
	h.runActor.SetStateManager(h.runSM)
	h.runClient = run.NewDirectRunClient(h.runActor)

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`,
	})

	startResp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, startResp.Status)
	assert.Contains(t, startResp.ErrorMessage, "MISSING_SECRET")

	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, st.Status)
	assert.Contains(t, st.ErrorMessage, "MISSING_SECRET")

	opSum, err := h.opActor.GetRunSummary(h.ctx, &run.GetRunSummaryReq{RunID: h.runID})
	require.NoError(t, err)
	require.True(t, opSum.Found)
	assert.Equal(t, run.RunStatusFailed, opSum.Summary.Status)
}

var _ = golden.SensitiveMark
var _ = cty.String
var _ = errors.Is

func TestRunActor_MergeCandidateEnqueueFollowsDeclarationOrder(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-order")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}

worker "z" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Z"
}

merge "pre" {
  upstream = worker.a
  sources  = [worker.a]
}

merge "integrate" {
  upstream = worker.z
  sources  = [worker.b, worker.a, merge.pre]
}

output "integrated" {
  value = merge.integrate.work_branch
}
`,
	})

	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		Namespace:   "default",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	assert.Empty(t, h.mergeCtrl.enqueuedSnapshots(), "no candidate may be enqueued before it completes")

	// Complete every candidate of merge.integrate BEFORE its upstream (worker.z) finishes, so the
	// merge node collects all ready candidates in a single reconcile pass.
	aBranch := git.WorkBranchName(h.runID, "worker.a")
	bBranch := git.WorkBranchName(h.runID, "worker.b")
	zBranch := git.WorkBranchName(h.runID, "worker.z")

	h.completeNode(t, "worker.b", bBranch, shaW1, nil)
	assert.Empty(t, h.mergeCtrl.enqueuedSnapshots(), "merge.integrate must wait for its upstream worker.z")

	h.completeNode(t, "worker.a", aBranch, shaW1, nil)
	// merge.pre's upstream is worker.a, so worker.a streams into merge.pre only.
	enq := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enq, 1)
	require.Equal(t, "merge.pre", enq[0].MergeNodeAddr)
	require.Equal(t, "worker.a", enq[0].SourceNodeAddr)

	preBranch := git.WorkBranchName(h.runID, "merge.pre")
	_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:           h.runID,
		MergeNodeAddr:   "merge.pre",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.a",
		SourceEpoch:     1,
		CandidateBranch: aBranch,
		TargetBranch:    preBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    preBranch,
			LatestTargetSHA: shaMerge,
			MergedCommitSHA: shaMerge,
		},
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	assert.Len(t, h.mergeCtrl.enqueuedSnapshots(), 1, "merge.integrate still waits for worker.z")

	// worker.z completing releases merge.integrate: every candidate is already SUCCEEDED, so a single
	// reconcile pass enqueues them all and the order must follow the declaration order.
	h.completeNode(t, "worker.z", zBranch, shaW1, nil)

	var integrateOrder []string
	for _, e := range h.mergeCtrl.enqueuedSnapshots() {
		if e.MergeNodeAddr == "merge.integrate" {
			integrateOrder = append(integrateOrder, e.SourceNodeAddr)
		}
	}
	require.Equal(t, []string{"worker.b", "worker.a", "merge.pre"}, integrateOrder,
		"candidates must be enqueued in sources declaration order, never lexicographically")
}

func TestRunActor_MergeCandidateEnqueueExpandsDynamicWorkerInIndexOrder(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-dyn-order")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}

worker "z" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Z"
}

dynamic_worker "impl" {
  workers = [
    for item_key in ["two", "one"] : {
      name          = item_key
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Do ${item_key}"
    }
  ]
}

merge "integrate" {
  upstream = worker.z
  sources  = [worker.b, dynamic_worker.impl, worker.a]
}

output "integrated" {
  value = merge.integrate.work_branch
}
`,
	})

	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		Namespace:   "default",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	twoAddr := "dynamic_worker.impl[two]"
	oneAddr := "dynamic_worker.impl[one]"
	aBranch := git.WorkBranchName(h.runID, "worker.a")
	bBranch := git.WorkBranchName(h.runID, "worker.b")
	zBranch := git.WorkBranchName(h.runID, "worker.z")
	twoBranch := git.WorkBranchName(h.runID, twoAddr)
	oneBranch := git.WorkBranchName(h.runID, oneAddr)

	// Complete every candidate before the merge upstream (worker.z) so one reconcile pass enqueues all.
	h.completeNode(t, "worker.b", bBranch, shaW1, nil)
	h.completeNode(t, "worker.a", aBranch, shaW1, nil)
	h.completeNode(t, twoAddr, twoBranch, shaW1, nil)
	h.completeNode(t, oneAddr, oneBranch, shaW1, nil)
	assert.Empty(t, h.mergeCtrl.enqueuedSnapshots(), "merge.integrate must wait for its upstream worker.z")

	h.completeNode(t, "worker.z", zBranch, shaW1, nil)

	var order []string
	for _, e := range h.mergeCtrl.enqueuedSnapshots() {
		if e.MergeNodeAddr == "merge.integrate" {
			order = append(order, e.SourceNodeAddr)
		}
	}
	require.Equal(t, []string{"worker.b", twoAddr, oneAddr, "worker.a"}, order,
		"a dynamic_worker element must expand in place, in workers list index order")
}

// mergeReworkBasepairHCL mirrors the production topology from
// docs/stage5/bugfix-merge-conflict-retry-ref-alignment.md §4.1: a planning worker feeding both a
// dynamic_worker fan-out and the incremental merge that consumes that fan-out.
func mergeReworkBasepairHCL(keys ...string) string {
	return mergeReworkBasepairHCLWithMaxReworks("max_reworks = 3\n", keys...)
}

func mergeReworkBasepairHCLWithMaxReworks(maxReworksClause string, keys ...string) string {
	quoted := make([]string, len(keys))
	for i, k := range keys {
		quoted[i] = fmt.Sprintf("%q", k)
	}
	return fmt.Sprintf(`
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "plan_slices" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Plan slices"
}

dynamic_worker "implement_slices" {
  workers = [
    for k in toset([%s]) : {
      name          = k
      upstream      = worker.plan_slices
      model         = "gpt-5"
      system_prompt = "Implement ${k}"
    }
  ]
}

merge "integrate" {
  upstream    = worker.plan_slices
  sources     = dynamic_worker.implement_slices
  %s}
`, strings.Join(quoted, ", "), maxReworksClause)
}

func loadPersistedRunStateMap(t *testing.T, sm *memoryStateManager) map[string]any {
	t.Helper()
	var state map[string]any
	require.NoError(t, sm.Get(context.Background(), "run_actor_v1", &state))
	return state
}

func persistedNodeRecord(t *testing.T, state map[string]any, addr string) map[string]any {
	t.Helper()
	nodes, ok := state["nodes"].(map[string]any)
	require.True(t, ok, "persisted run state must carry nodes")
	raw, ok := nodes[addr]
	require.True(t, ok, "persisted run state must carry node %q", addr)
	rec, ok := raw.(map[string]any)
	require.True(t, ok)
	return rec
}

func patchPersistedRunState(t *testing.T, sm *memoryStateManager, mutate func(state map[string]any)) {
	t.Helper()
	state := loadPersistedRunStateMap(t, sm)
	mutate(state)
	require.NoError(t, sm.Set(context.Background(), "run_actor_v1", state))
	require.NoError(t, sm.Save(context.Background()))
}

// implementInstanceAddr is the canonical address of one dynamic_worker.implement_slices instance.
func implementInstanceAddr(key string) string {
	return "dynamic_worker.implement_slices[" + key + "]"
}

// startMergeReworkRun boots the basepair topology and completes worker.plan_slices so every dynamic
// instance is dispatched against (planBranch, shaBase).
func startMergeReworkRun(t *testing.T, h *runHarness, keys ...string) (planBranch string) {
	t.Helper()
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": mergeReworkBasepairHCL(keys...),
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		Namespace:   "default",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	planBranch = git.WorkBranchName(h.runID, "worker.plan_slices")
	h.completeNode(t, "worker.plan_slices", planBranch, shaBase, nil)
	for _, k := range keys {
		inst := h.nodeCtrl.snapshot(h.runID, implementInstanceAddr(k))
		require.NotNil(t, inst.lastReq, "%s must be dispatched after worker.plan_slices succeeds", k)
		assert.Equal(t, planBranch, inst.lastReq.BasedSource)
		assert.Equal(t, shaBase, inst.lastReq.BaseSHA)
	}
	return planBranch
}

func deliverMergeSuccess(t *testing.T, h *runHarness, srcAddr string, srcEpoch uint64, targetBranch, latestSHA string) {
	t.Helper()
	_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: srcAddr,
		SourceEpoch:    srcEpoch,
		TargetBranch:   targetBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    targetBranch,
			LatestTargetSHA: latestSHA,
			MergedCommitSHA: latestSHA,
		},
	})
	require.NoError(t, err)
	h.pumpReconcile(t)
}

func deliverMergeRework(t *testing.T, h *runHarness, srcAddr string, srcEpoch uint64, targetBranch, latestSHA, failure string) {
	t.Helper()
	deliverMergeReworkNotice(t, h, srcAddr, srcEpoch, targetBranch, targetBranch, latestSHA, failure)
}

// deliverMergeReworkNotice lets a test set the result-level and notification-level target branches
// independently so the precedence chain is discriminating.
func deliverMergeReworkNotice(t *testing.T, h *runHarness, srcAddr string, srcEpoch uint64, resultBranch, noticeBranch, latestSHA, failure string) {
	t.Helper()
	_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: srcAddr,
		SourceEpoch:    srcEpoch,
		TargetBranch:   noticeBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusReworkSource,
			TargetBranch:    resultBranch,
			LatestTargetSHA: latestSHA,
			FailureReport:   failure,
		},
	})
	require.NoError(t, err)
	h.pumpReconcile(t)
}

// prepareConflictRework starts the basepair topology, lets 048b merge cleanly into merge.integrate
// (advancing it to shaMerge) and completes 048d's first attempt. 048f stays running so the DAG remains
// open and a rework is re-dispatched instead of hitting Reconcile's terminal guard.
func prepareConflictRework(t *testing.T, h *runHarness) (planBranch, dAddr, mergeBranch string) {
	t.Helper()
	planBranch = startMergeReworkRun(t, h, "048b", "048d", "048f")
	bAddr := implementInstanceAddr("048b")
	dAddr = implementInstanceAddr("048d")
	bBranch := git.WorkBranchName(h.runID, bAddr)
	dBranch := git.WorkBranchName(h.runID, dAddr)
	mergeBranch = git.WorkBranchName(h.runID, "merge.integrate")
	h.completeNode(t, bAddr, bBranch, shaW1, nil)
	deliverMergeSuccess(t, h, bAddr, 1, mergeBranch, shaMerge)
	h.completeNode(t, dAddr, dBranch, shaW2, nil)
	return planBranch, dAddr, mergeBranch
}

func TestRunActor_MergeConflictReworkPreservesMergeTargetBranchAndBaseSHA(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-basepair")

	startMergeReworkRun(t, h, "048b", "048d")

	bAddr := implementInstanceAddr("048b")
	dAddr := implementInstanceAddr("048d")
	bBranch := git.WorkBranchName(h.runID, bAddr)
	dBranch := git.WorkBranchName(h.runID, dAddr)
	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")

	// 048b merges cleanly first and advances merge.integrate to shaMerge.
	h.completeNode(t, bAddr, bBranch, shaW1, nil)
	deliverMergeSuccess(t, h, bAddr, 1, mergeBranch, shaMerge)

	// 048d completes against the original planning branch and then conflicts with the advanced target.
	h.completeNode(t, dAddr, dBranch, shaW2, nil)
	deliverMergeRework(t, h, dAddr, 1, mergeBranch, shaMerge, "rebase conflict")

	// OnMergeCandidateResult reconciles synchronously via shouldReconcile, so the epoch-2 re-dispatch
	// is already observable in the fake NodeController.
	rec := h.nodeCtrl.snapshot(h.runID, dAddr)
	require.Equal(t, uint64(2), rec.epoch)
	require.Len(t, rec.advanceCalls, 1)
	assert.Equal(t, mergeBranch, rec.advanceCalls[0].BasedSource)
	assert.Equal(t, shaMerge, rec.advanceCalls[0].BaseSHA)

	require.NotNil(t, rec.lastReq)
	assert.Equal(t, mergeBranch, rec.lastReq.BasedSource,
		"re-dispatch must keep the merge target branch, not worker_plan_slices")
	assert.Equal(t, shaMerge, rec.lastReq.BaseSHA)
}

func TestRunActor_MergeConflictReworkTwiceKeepsLatestMergeBasePair(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-twice")

	// 048f never completes, keeping the DAG open so Reconcile can dispatch the epoch-3 rework.
	// Without it the run reaches SUCCEEDED and Reconcile's terminal guard returns before dispatching.
	// 048e advances the merge target to shaMerge2; every candidate below receives exactly one outcome.
	startMergeReworkRun(t, h, "048b", "048d", "048e", "048f")

	bAddr := implementInstanceAddr("048b")
	dAddr := implementInstanceAddr("048d")
	eAddr := implementInstanceAddr("048e")
	bBranch := git.WorkBranchName(h.runID, bAddr)
	dBranch := git.WorkBranchName(h.runID, dAddr)
	eBranch := git.WorkBranchName(h.runID, eAddr)
	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")

	// Round 1: 048b advances the target, 048d's first candidate conflicts and is reworked to epoch 2.
	h.completeNode(t, bAddr, bBranch, shaW1, nil)
	deliverMergeSuccess(t, h, bAddr, 1, mergeBranch, shaMerge)
	h.completeNode(t, dAddr, dBranch, shaW2, nil)
	deliverMergeRework(t, h, dAddr, 1, mergeBranch, shaMerge, "rebase conflict")

	// Round 2: 048e is enqueued and merged *before* 048d completes epoch 2, so MergeActor can report
	// the candidates in enqueue order and no candidate ever reports two outcomes.
	h.completeNode(t, eAddr, eBranch, shaW3, nil)
	deliverMergeSuccess(t, h, eAddr, 1, mergeBranch, shaMerge2)
	h.completeNode(t, dAddr, dBranch, shaRew, nil)

	enqueued := h.mergeCtrl.enqueuedSnapshots()
	dEpoch1 := enqueueIndexOf(enqueued, dAddr, 1)
	eEpoch1 := enqueueIndexOf(enqueued, eAddr, 1)
	dEpoch2 := enqueueIndexOf(enqueued, dAddr, 2)
	require.NotEqual(t, -1, dEpoch1, "048d epoch 1 must be enqueued")
	require.NotEqual(t, -1, eEpoch1, "048e epoch 1 must be enqueued")
	require.NotEqual(t, -1, dEpoch2, "048d epoch 2 must be enqueued")
	assert.Less(t, dEpoch1, eEpoch1)
	assert.Less(t, eEpoch1, dEpoch2, "merge outcomes must follow the enqueue (FIFO) order of candidates")

	// Only now does 048d's epoch-2 candidate conflict, against the target 048e advanced to shaMerge2.
	deliverMergeRework(t, h, dAddr, 2, mergeBranch, shaMerge2, "rebase conflict again")

	rec := h.nodeCtrl.snapshot(h.runID, dAddr)
	require.Equal(t, uint64(3), rec.epoch)
	require.Len(t, rec.advanceCalls, 2)
	assert.Equal(t, mergeBranch, rec.advanceCalls[1].BasedSource)
	assert.Equal(t, shaMerge2, rec.advanceCalls[1].BaseSHA)

	require.NotNil(t, rec.lastReq)
	assert.Equal(t, mergeBranch, rec.lastReq.BasedSource)
	assert.Equal(t, shaMerge2, rec.lastReq.BaseSHA,
		"epoch-3 dispatch must carry the latest merge SHA, with no bleed-through of shaMerge")
}

// enqueueIndexOf returns the position of a merge candidate in the controller's enqueue log, or -1.
func enqueueIndexOf(enqueued []merge.EnqueueCandidateReq, addr string, epoch uint64) int {
	for i, req := range enqueued {
		if req.SourceNodeAddr == addr && req.SourceEpoch == epoch {
			return i
		}
	}
	return -1
}

// assertReworkPair pins the persisted source pair and the AdvanceForReworkReq to the same pair.
func assertReworkPair(t *testing.T, h *runHarness, srcAddr, wantBranch, wantSHA string) {
	t.Helper()
	state := loadPersistedRunStateMap(t, h.runSM)
	srcRec := persistedNodeRecord(t, state, srcAddr)
	assert.Equal(t, wantBranch, srcRec["based_source"], "persisted BasedSource")
	assert.Equal(t, wantSHA, srcRec["base_sha"], "persisted BaseSHA")

	rec := h.nodeCtrl.snapshot(h.runID, srcAddr)
	require.Len(t, rec.advanceCalls, 1)
	assert.Equal(t, wantBranch, rec.advanceCalls[0].BasedSource, "AdvanceForReworkReq.BasedSource")
	assert.Equal(t, wantSHA, rec.advanceCalls[0].BaseSHA, "AdvanceForReworkReq.BaseSHA")
	require.NotNil(t, rec.lastReq)
	assert.Equal(t, wantBranch, rec.lastReq.BasedSource, "re-dispatched BasedSource")
	assert.Equal(t, wantSHA, rec.lastReq.BaseSHA, "re-dispatched BaseSHA")
}

// captureDecodedRunStates installs a getHook that snapshots every hydrated run state the actor
// decodes, so a test can observe a mutation that later code normalises before persistence.
func captureDecodedRunStates(t *testing.T, sm *memoryStateManager) func() []map[string]any {
	t.Helper()
	var raws [][]byte
	sm.getHook = func(stateName string, reply any) {
		if stateName != "run_actor_v1" {
			return
		}
		typ := reflect.TypeOf(reply)
		if typ == nil || typ.Kind() != reflect.Pointer || typ.Elem().Name() != "persistedRunState" {
			return
		}
		raw, err := json.Marshal(reply)
		if err != nil {
			return
		}
		raws = append(raws, raw)
	}
	return func() []map[string]any {
		out := make([]map[string]any, 0, len(raws))
		for _, raw := range raws {
			var snapshot map[string]any
			if err := json.Unmarshal(raw, &snapshot); err == nil {
				out = append(out, snapshot)
			}
		}
		return out
	}
}

// deliverMergeOutcomeNotice lets a test set result-level and notification-level metadata
// independently for any outcome, so verbatim non-rework semantics are observable.
func deliverMergeOutcomeNotice(t *testing.T, h *runHarness, srcAddr string, srcEpoch uint64, status runner.MergeStatus, resultBranch, noticeBranch, latestSHA, mergedSHA, failure string) {
	t.Helper()
	_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: srcAddr,
		SourceEpoch:    srcEpoch,
		TargetBranch:   noticeBranch,
		Result: runner.MergeCandidateResult{
			Status:          status,
			TargetBranch:    resultBranch,
			LatestTargetSHA: latestSHA,
			MergedCommitSHA: mergedSHA,
			FailureReport:   failure,
		},
	})
	require.NoError(t, err)
	h.pumpReconcile(t)
}

// TestRunActor_MergeSuccessKeepsNotificationMetadataVerbatim pins the pre-slice success path: the
// result branch wins byte-for-byte, the SHA is not trimmed, and CommitSHA falls back to it unchanged.
// Reconcile later re-normalises the merge record's TargetBranch/WorkBranch to the effective target, so
// the verbatim branch write is observed on the decoded post-apply snapshot rather than in the final
// persisted state.
func TestRunActor_MergeSuccessKeepsNotificationMetadataVerbatim(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-verbatim-success")
	startMergeReworkRun(t, h, "048b", "048d")
	bAddr := implementInstanceAddr("048b")
	bBranch := git.WorkBranchName(h.runID, bAddr)
	h.completeNode(t, bAddr, bBranch, shaW1, nil)

	const resultBranch = "refs/heads/result-raw"
	const noticeBranch = "refs/heads/notice-ignored"
	paddedSHA := "  " + shaMerge2 + "\t"
	snapshots := captureDecodedRunStates(t, h.runSM)
	deliverMergeOutcomeNotice(t, h, bAddr, 1, runner.MergeStatusSucceeded,
		resultBranch, noticeBranch, paddedSHA, "", "")

	var applied map[string]any
	for _, snap := range snapshots() {
		nodes, _ := snap["nodes"].(map[string]any)
		rec, _ := nodes["merge.integrate"].(map[string]any)
		if rec != nil && rec["latest_target_sha"] == paddedSHA {
			applied = rec
			break // the first post-apply decode predates Reconcile's branch normalisation
		}
	}
	require.NotNil(t, applied, "the actor must decode the post-apply merge record")
	assert.Equal(t, resultBranch, applied["target_branch"],
		"Result.TargetBranch must win verbatim over notice.TargetBranch")
	assert.Equal(t, resultBranch, applied["work_branch"], "WorkBranch mirrors the verbatim branch")
	assert.Equal(t, paddedSHA, applied["commit_sha"],
		"CommitSHA must fall back to the untrimmed LatestTargetSHA")

	state := loadPersistedRunStateMap(t, h.runSM)
	mergeRec := persistedNodeRecord(t, state, "merge.integrate")
	assert.Equal(t, paddedSHA, mergeRec["latest_target_sha"], "success must not trim the SHA")
	assert.Equal(t, paddedSHA, mergeRec["commit_sha"])
	enqueued, _ := mergeRec["enqueued_sources"].(map[string]any)
	assert.Equal(t, "MERGED", enqueued[bAddr])
}

// TestRunActor_MergeFailureKeepsNotificationMetadataVerbatim pins the pre-slice default/failure path.
func TestRunActor_MergeFailureKeepsNotificationMetadataVerbatim(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-verbatim-failure")
	startMergeReworkRun(t, h, "048b", "048d")
	bAddr := implementInstanceAddr("048b")
	bBranch := git.WorkBranchName(h.runID, bAddr)
	h.completeNode(t, bAddr, bBranch, shaW1, nil)

	const resultBranch = "refs/heads/failure-result"
	const noticeBranch = "refs/heads/failure-notice-ignored"
	paddedSHA := " " + shaMerge + "  "
	deliverMergeOutcomeNotice(t, h, bAddr, 1, runner.MergeStatus("failed"),
		resultBranch, noticeBranch, paddedSHA, "", "gate failed")

	state := loadPersistedRunStateMap(t, h.runSM)
	assert.Equal(t, string(run.RunStatusFailed), state["status"])
	mergeRec := persistedNodeRecord(t, state, "merge.integrate")
	assert.Equal(t, string(run.StatusFailed), mergeRec["status"])
	assert.Equal(t, resultBranch, mergeRec["target_branch"], "Result.TargetBranch must win verbatim")
	assert.Equal(t, resultBranch, mergeRec["work_branch"])
	assert.Equal(t, paddedSHA, mergeRec["latest_target_sha"], "failure must not trim the SHA")
}

// TestRunActor_MergeReworkExhaustionKeepsNotificationMetadataVerbatim pins the exhaustion path: the
// incoming metadata is applied verbatim (pre-slice behaviour) even though no fallback is derived.
func TestRunActor_MergeReworkExhaustionKeepsNotificationMetadataVerbatim(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-verbatim-exhausted")
	planBranch := startMergeReworkRun(t, h, "048b", "048d")
	bAddr := implementInstanceAddr("048b")
	dAddr := implementInstanceAddr("048d")
	bBranch := git.WorkBranchName(h.runID, bAddr)
	dBranch := git.WorkBranchName(h.runID, dAddr)
	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
	h.completeNode(t, bAddr, bBranch, shaW1, nil)
	deliverMergeSuccess(t, h, bAddr, 1, mergeBranch, shaMerge)
	h.completeNode(t, dAddr, dBranch, shaW2, nil)

	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		rec := persistedNodeRecord(t, state, "merge.integrate")
		rec["rework_counts"] = map[string]any{dAddr: float64(3)}
	})

	const resultBranch = "refs/heads/exhausted-result"
	const noticeBranch = "refs/heads/exhausted-notice-ignored"
	paddedSHA := "\t" + shaMerge2 + " "
	deliverMergeOutcomeNotice(t, h, dAddr, 1, runner.MergeStatusReworkSource,
		resultBranch, noticeBranch, paddedSHA, "", "conflict")

	state := loadPersistedRunStateMap(t, h.runSM)
	assert.Equal(t, string(run.RunStatusFailed), state["status"])
	mergeRec := persistedNodeRecord(t, state, "merge.integrate")
	assert.Equal(t, resultBranch, mergeRec["target_branch"], "exhaustion must keep the verbatim branch")
	assert.Equal(t, resultBranch, mergeRec["work_branch"])
	assert.Equal(t, paddedSHA, mergeRec["latest_target_sha"], "exhaustion must keep the verbatim SHA")
	assert.Equal(t, float64(4), mergeRec["rework_counts"].(map[string]any)[dAddr])

	srcRec := persistedNodeRecord(t, state, dAddr)
	assert.Equal(t, planBranch, srcRec["based_source"], "an exhausted rework must not re-pin the source")
	assert.Equal(t, shaBase, srcRec["base_sha"])
	rec := h.nodeCtrl.snapshot(h.runID, dAddr)
	assert.Empty(t, rec.advanceCalls)
}

// TestRunActor_MergeReworkPrefersResultTargetBranchOverNotificationBranch discriminates the first link
// of the branch precedence chain: a non-empty Result.TargetBranch must beat notice.TargetBranch.
func TestRunActor_MergeReworkPrefersResultTargetBranchOverNotificationBranch(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-precedence-result")
	_, dAddr, _ := prepareConflictRework(t, h)

	const resultBranch = "refs/heads/result-wins"
	const noticeBranch = "refs/heads/notice-loses"
	deliverMergeReworkNotice(t, h, dAddr, 1, resultBranch, noticeBranch, shaMerge, "conflict")

	assertReworkPair(t, h, dAddr, resultBranch, shaMerge)
}

// TestRunActor_MergeReworkFallsBackToNotificationBranchWhenResultBlank discriminates the second link:
// an empty Result.TargetBranch must fall through to notice.TargetBranch, not the persisted record.
func TestRunActor_MergeReworkFallsBackToNotificationBranchWhenResultBlank(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-precedence-notice")
	_, dAddr, _ := prepareConflictRework(t, h)

	const noticeBranch = "refs/heads/notice-wins"
	deliverMergeReworkNotice(t, h, dAddr, 1, "", noticeBranch, shaMerge, "conflict")

	assertReworkPair(t, h, dAddr, noticeBranch, shaMerge)
}

// TestRunActor_MergeReworkFallsBackToPersistedBranchWhenNotificationBlank discriminates the third
// link: with both notification branches empty the persisted merge target_branch must be reused.
func TestRunActor_MergeReworkFallsBackToPersistedBranchWhenNotificationBlank(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-precedence-persisted")
	_, dAddr, _ := prepareConflictRework(t, h)

	const persistedBranch = "refs/heads/persisted-wins"
	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		rec := persistedNodeRecord(t, state, "merge.integrate")
		rec["target_branch"] = persistedBranch
		rec["work_branch"] = persistedBranch
	})

	deliverMergeReworkNotice(t, h, dAddr, 1, "", "", shaMerge, "conflict")

	assertReworkPair(t, h, dAddr, persistedBranch, shaMerge)
}

// TestRunActor_MergeReworkWhitespaceOnlyResultBranchFallsThrough pins trimmed-nonblank semantics: a
// whitespace-only Result.TargetBranch is absent and must not mask notice.TargetBranch.
func TestRunActor_MergeReworkWhitespaceOnlyResultBranchFallsThrough(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-precedence-ws-branch")
	_, dAddr, _ := prepareConflictRework(t, h)

	const noticeBranch = "refs/heads/notice-after-whitespace"
	deliverMergeReworkNotice(t, h, dAddr, 1, "  \t ", noticeBranch, shaMerge, "conflict")

	assertReworkPair(t, h, dAddr, noticeBranch, shaMerge)
}

// TestRunActor_MergeReworkPrefersResultSHAOverPersisted discriminates the first SHA link: a non-empty
// Result.LatestTargetSHA must beat the persisted LatestTargetSHA.
func TestRunActor_MergeReworkPrefersResultSHAOverPersisted(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-precedence-sha-result")
	_, dAddr, mergeBranch := prepareConflictRework(t, h)

	// shaMerge is the persisted LatestTargetSHA; shaW3 is the fresh notification value.
	deliverMergeReworkNotice(t, h, dAddr, 1, mergeBranch, mergeBranch, shaW3, "conflict")

	assertReworkPair(t, h, dAddr, mergeBranch, shaW3)
}

// TestRunActor_MergeReworkWhitespaceOnlyResultSHAFallsBackToPersistedLatest pins trimmed-nonblank
// semantics for the SHA chain: a whitespace-only Result.LatestTargetSHA must fall through to
// mRec.LatestTargetSHA, not to mRec.BaseSHA.
func TestRunActor_MergeReworkWhitespaceOnlyResultSHAFallsBackToPersistedLatest(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-precedence-ws-sha")
	_, dAddr, mergeBranch := prepareConflictRework(t, h)
	// Distinct from both the natural persisted LatestTargetSHA (shaMerge) and mRec.BaseSHA (shaBase).
	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		rec := persistedNodeRecord(t, state, "merge.integrate")
		rec["latest_target_sha"] = shaMerge2
	})

	deliverMergeReworkNotice(t, h, dAddr, 1, mergeBranch, mergeBranch, "  \t ", "conflict")

	assertReworkPair(t, h, dAddr, mergeBranch, shaMerge2)
}

// TestRunActor_MergeReworkFallsBackToPersistedBaseSHAWhenLatestBlank discriminates the final SHA
// link: with both notification and persisted latest SHAs blank, mRec.BaseSHA is the base.
func TestRunActor_MergeReworkFallsBackToPersistedBaseSHAWhenLatestBlank(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-precedence-sha-base")
	_, dAddr, mergeBranch := prepareConflictRework(t, h)

	state := loadPersistedRunStateMap(t, h.runSM)
	mergeRec := persistedNodeRecord(t, state, "merge.integrate")
	naturalBase, ok := mergeRec["base_sha"].(string)
	require.True(t, ok, "the merge record must have a base SHA to fall back to")
	require.NotEmpty(t, naturalBase)
	require.NotEqual(t, shaMerge, naturalBase)
	require.NotEqual(t, shaMerge2, naturalBase)

	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		rec := persistedNodeRecord(t, state, "merge.integrate")
		rec["latest_target_sha"] = ""
	})

	deliverMergeReworkNotice(t, h, dAddr, 1, mergeBranch, mergeBranch, "", "conflict")

	assertReworkPair(t, h, dAddr, mergeBranch, naturalBase)
}

func TestRunActor_LegacyPersistedBaseWithoutBasedSourceFallsBackToUpstreamRef(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-legacy")

	planBranch := startMergeReworkRun(t, h, "048b", "048d")

	bAddr := implementInstanceAddr("048b")
	dAddr := implementInstanceAddr("048d")
	bBranch := git.WorkBranchName(h.runID, bAddr)
	dBranch := git.WorkBranchName(h.runID, dAddr)
	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")

	h.completeNode(t, bAddr, bBranch, shaW1, nil)
	deliverMergeSuccess(t, h, bAddr, 1, mergeBranch, shaMerge)
	h.completeNode(t, dAddr, dBranch, shaW2, nil)
	deliverMergeRework(t, h, dAddr, 1, mergeBranch, shaMerge, "rebase conflict")

	// Rewrite the persisted record to the pre-fix shape: the SHA is locked (merge target) but the ref
	// is missing. Mark it PENDING so the next Reconcile re-dispatches it.
	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		rec := persistedNodeRecord(t, state, dAddr)
		rec["based_source"] = ""
		require.Equal(t, shaMerge, rec["base_sha"])
		rec["status"] = string(run.StatusPending)
	})

	resp, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "test"})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Empty(t, resp.ErrorMessage)
	assert.NotContains(t, resp.ErrorMessage, "upstream must resolve to a branch/tag ref or commit SHA")

	rec := h.nodeCtrl.snapshot(h.runID, dAddr)
	require.NotNil(t, rec.lastReq)
	assert.Equal(t, shaMerge, rec.lastReq.BaseSHA, "locked base SHA must be preserved")
	assert.Equal(t, planBranch, rec.lastReq.BasedSource,
		"missing legacy ref must fall back to the resolved upstream ref")
}

func TestRunActor_MergeReworkFallsBackToEffectiveTargetBranchWhenTargetBranchBlank(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-blank-target")

	startMergeReworkRun(t, h, "048b", "048d")

	bAddr := implementInstanceAddr("048b")
	dAddr := implementInstanceAddr("048d")
	bBranch := git.WorkBranchName(h.runID, bAddr)
	dBranch := git.WorkBranchName(h.runID, dAddr)
	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")

	h.completeNode(t, bAddr, bBranch, shaW1, nil)
	deliverMergeSuccess(t, h, bAddr, 1, mergeBranch, shaMerge)
	h.completeNode(t, dAddr, dBranch, shaW2, nil)

	expectedBranch, effErr := merge.EffectiveTargetBranch(h.runID, "merge.integrate")
	require.NoError(t, effErr)

	// Simulate a persisted merge record that lost target_branch/work_branch.
	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		rec := persistedNodeRecord(t, state, "merge.integrate")
		rec["target_branch"] = ""
		rec["work_branch"] = ""
	})

	_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: dAddr,
		SourceEpoch:    1,
		TargetBranch:   "",
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusReworkSource,
			TargetBranch:    "",
			LatestTargetSHA: shaMerge,
			FailureReport:   "rebase conflict",
		},
	})
	require.NoError(t, err)
	h.pumpReconcile(t)

	state := loadPersistedRunStateMap(t, h.runSM)
	srcRec := persistedNodeRecord(t, state, dAddr)
	assert.Equal(t, expectedBranch, srcRec["based_source"], "persisted pair must not be half-written")
	assert.Equal(t, shaMerge, srcRec["base_sha"])
	mergeRec := persistedNodeRecord(t, state, "merge.integrate")
	assert.Equal(t, expectedBranch, mergeRec["target_branch"])
	assert.Equal(t, expectedBranch, mergeRec["work_branch"])

	rec := h.nodeCtrl.snapshot(h.runID, dAddr)
	require.Len(t, rec.advanceCalls, 1)
	assert.Equal(t, expectedBranch, rec.advanceCalls[0].BasedSource)
	assert.Equal(t, shaMerge, rec.advanceCalls[0].BaseSHA)
	require.NotNil(t, rec.lastReq)
	assert.Equal(t, expectedBranch, rec.lastReq.BasedSource)
	assert.Equal(t, shaMerge, rec.lastReq.BaseSHA)
}

// persistJSON renders the persisted run state so tests can prove an error path left it byte-identical.
func persistJSON(t *testing.T, sm *memoryStateManager) string {
	t.Helper()
	raw, err := json.Marshal(loadPersistedRunStateMap(t, sm))
	require.NoError(t, err)
	return string(raw)
}

// TestRunActor_MergeReworkFallbackErrorLeavesStateUntouched covers the fallback error path: the target
// branch is blank everywhere and merge.EffectiveTargetBranch cannot derive one. The handler must return
// the sentinel error, persist nothing, advance nothing, and leave the dispatched pair as it was.
func TestRunActor_MergeReworkFallbackErrorLeavesStateUntouched(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-fallback-error")

	planBranch := startMergeReworkRun(t, h, "048b", "048d")

	bAddr := implementInstanceAddr("048b")
	dAddr := implementInstanceAddr("048d")
	bBranch := git.WorkBranchName(h.runID, bAddr)
	dBranch := git.WorkBranchName(h.runID, dAddr)
	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")

	h.completeNode(t, bAddr, bBranch, shaW1, nil)
	deliverMergeSuccess(t, h, bAddr, 1, mergeBranch, shaMerge)
	h.completeNode(t, dAddr, dBranch, shaW2, nil)

	// Blank the merge record's target branch and the run id, so EffectiveTargetBranch rejects the
	// derivation, and seed base_sha so the fallback is actually attempted.
	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		state["run_id"] = ""
		rec := persistedNodeRecord(t, state, "merge.integrate")
		rec["target_branch"] = ""
		rec["work_branch"] = ""
		rec["base_sha"] = shaMerge
	})

	before := persistJSON(t, h.runSM)
	// Capture the exact hydrated record objects the actor decodes. Comparing only the persisted bytes
	// would miss an in-memory metadata write that happens before the early return and is never saved.
	type decodedProbe struct {
		ptr    any
		before []byte
	}
	var probes []*decodedProbe
	h.runSM.getHook = func(stateName string, reply any) {
		if stateName != "run_actor_v1" {
			return
		}
		typ := reflect.TypeOf(reply)
		if typ == nil || typ.Kind() != reflect.Pointer || typ.Elem().Name() != "persistedRunState" {
			return
		}
		raw, mErr := json.Marshal(reply)
		if mErr != nil {
			return
		}
		probes = append(probes, &decodedProbe{ptr: reply, before: raw})
	}
	// The notification carries fresh metadata (a newer target SHA) to prove the handler stages it
	// without writing: any pre-resolution write would show up in the persisted-state comparison below.
	resp, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: dAddr,
		SourceEpoch:    1,
		TargetBranch:   "",
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusReworkSource,
			TargetBranch:    "",
			LatestTargetSHA: shaMerge2,
			FailureReport:   "rebase conflict",
		},
	})
	require.Error(t, err, "an unresolvable fallback target must surface the resolution error")
	assert.ErrorIs(t, err, merge.ErrInvalidTarget)
	assert.Contains(t, err.Error(), "run_id is required")
	assert.Nil(t, resp)

	require.NotEmpty(t, probes, "the actor must decode the persisted run state to handle the rework")
	for _, probe := range probes {
		after, mErr := json.Marshal(probe.ptr)
		require.NoError(t, mErr)
		assert.JSONEq(t, string(probe.before), string(after),
			"a fallback error must leave the decoded run state untouched")
	}

	assert.Equal(t, before, persistJSON(t, h.runSM), "an error must not persist any mutation")
	mergeRec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")
	assert.Equal(t, shaMerge, mergeRec["latest_target_sha"],
		"notification metadata must not be written before the fallback resolves")
	assert.NotContains(t, mergeRec, "rework_counts", "no budget accounting may be applied on error")

	rec := h.nodeCtrl.snapshot(h.runID, dAddr)
	assert.Equal(t, uint64(1), rec.epoch)
	assert.Empty(t, rec.advanceCalls, "no rework may be advanced after a resolution error")
	require.NotNil(t, rec.lastReq)
	assert.Equal(t, planBranch, rec.lastReq.BasedSource)
	assert.Equal(t, shaBase, rec.lastReq.BaseSHA)
}

// TestRunActor_MergeReworkExhaustedBudgetSkipsTargetFallback pins the ordering guarantee: budget
// exhaustion is decided before the fallback target is derived, so an exhausted rework never rewrites
// the merge target branch and never advances the source.
func TestRunActor_MergeReworkExhaustedBudgetSkipsTargetFallback(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-budget-exhausted")

	planBranch := startMergeReworkRun(t, h, "048b", "048d")

	bAddr := implementInstanceAddr("048b")
	dAddr := implementInstanceAddr("048d")
	bBranch := git.WorkBranchName(h.runID, bAddr)
	dBranch := git.WorkBranchName(h.runID, dAddr)
	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")

	h.completeNode(t, bAddr, bBranch, shaW1, nil)
	deliverMergeSuccess(t, h, bAddr, 1, mergeBranch, shaMerge)
	h.completeNode(t, dAddr, dBranch, shaW2, nil)

	// max_reworks = 3 in the topology; one more rework must be rejected as exhausted. The run id is
	// blanked too, so the fallback identifiers are invalid: exhaustion must win over the derivation.
	// The notification carries a *fresh* SHA (shaMerge2, distinct from the persisted shaMerge) so the
	// verbatim exhaustion write is observable.
	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		state["run_id"] = ""
		rec := persistedNodeRecord(t, state, "merge.integrate")
		rec["target_branch"] = ""
		rec["work_branch"] = ""
		rec["rework_counts"] = map[string]any{dAddr: float64(3)}
	})

	_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: dAddr,
		SourceEpoch:    1,
		TargetBranch:   "",
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusReworkSource,
			TargetBranch:    "",
			LatestTargetSHA: shaMerge2,
			FailureReport:   "rebase conflict",
		},
	})
	require.NoError(t, err, "exhaustion must be decided before the fallback target is derived")

	state := loadPersistedRunStateMap(t, h.runSM)
	assert.Equal(t, string(run.RunStatusFailed), state["status"])
	mergeRec := persistedNodeRecord(t, state, "merge.integrate")
	assert.Equal(t, string(run.StatusFailed), mergeRec["status"])
	assert.NotContains(t, mergeRec, "target_branch",
		"exhausted rework must not derive or write the fallback target branch")
	assert.NotContains(t, mergeRec, "work_branch")
	assert.Equal(t, shaMerge2, mergeRec["latest_target_sha"],
		"the fresh notification SHA must still be written verbatim on exhaustion")
	assert.Equal(t, float64(4), mergeRec["rework_counts"].(map[string]any)[dAddr])

	srcRec := persistedNodeRecord(t, state, dAddr)
	assert.Equal(t, planBranch, srcRec["based_source"], "exhausted rework must not re-pin the source")
	assert.Equal(t, shaBase, srcRec["base_sha"])

	rec := h.nodeCtrl.snapshot(h.runID, dAddr)
	assert.Equal(t, uint64(1), rec.epoch)
	assert.Empty(t, rec.advanceCalls)
	require.NotNil(t, rec.lastReq)
	assert.Equal(t, planBranch, rec.lastReq.BasedSource)
	assert.Equal(t, shaBase, rec.lastReq.BaseSHA)
}

// persistedNodeBasePair reads the (base_sha, based_source) pair of a persisted node record.
// Both JSON fields are omitempty: an absent key means "not pinned". Any present value — including an
// explicit JSON null — must be a JSON string, so malformed state fails the test instead of being
// silently coerced to "".
func persistedNodeBasePair(t *testing.T, h *runHarness, addr string) (string, string) {
	t.Helper()
	var state struct {
		Nodes map[string]map[string]json.RawMessage `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &state))
	rec, ok := state.Nodes[addr]
	require.True(t, ok, "node %s must be persisted", addr)
	return decodePersistedString(t, rec, addr, "base_sha"), decodePersistedString(t, rec, addr, "based_source")
}

func decodePersistedString(t *testing.T, rec map[string]json.RawMessage, addr, key string) string {
	t.Helper()
	s, err := decodePersistedStringValue(rec, key)
	require.NoError(t, err, "persisted %s.%s must be a JSON string", addr, key)
	return s
}

// decodePersistedStringValue treats an absent key as "not pinned" and rejects any present value that
// is not a JSON string, including an explicit `null` (which `encoding/json` would otherwise decode
// into an empty string without error).
func decodePersistedStringValue(rec map[string]json.RawMessage, key string) (string, error) {
	raw, ok := rec[key]
	if !ok || len(raw) == 0 {
		return "", nil
	}
	if string(bytes.TrimSpace(raw)) == "null" {
		return "", fmt.Errorf("%s must be a JSON string, got null", key)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s must be a JSON string, got %s: %w", key, raw, err)
	}
	return s, nil
}

// TestDecodePersistedStringStrict pins the assertion surface used by both cascade tests: an absent
// key reads as "not pinned", while any present value that is not a JSON string (explicit `null`,
// number, boolean, object, array) must be rejected instead of being coerced to "".
func TestDecodePersistedStringStrict(t *testing.T) {
	t.Parallel()

	rec := map[string]json.RawMessage{
		"base_sha":     json.RawMessage(`"1111111111111111111111111111111111111111"`),
		"based_source": json.RawMessage(`""`),
	}
	baseSHA, err := decodePersistedStringValue(rec, "base_sha")
	require.NoError(t, err)
	require.Equal(t, "1111111111111111111111111111111111111111", baseSHA)

	basedSource, err := decodePersistedStringValue(rec, "based_source")
	require.NoError(t, err)
	require.Empty(t, basedSource, "a present empty string means cleared, not omitted")

	absent, err := decodePersistedStringValue(rec, "merge_epoch")
	require.NoError(t, err)
	require.Empty(t, absent, "an absent key means not pinned")

	for _, malformed := range []string{`null`, `0`, `false`, `{}`, `[]`} {
		_, err := decodePersistedStringValue(map[string]json.RawMessage{"base_sha": json.RawMessage(malformed)}, "base_sha")
		require.Error(t, err, "a present %s value must be rejected", malformed)
	}
}

func TestRunActor_CascadeResetClearsBothBaseSHAAndBasedSource(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-cascade-reset-001")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "upstream" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "U"
}

worker "downstream" {
  upstream      = worker.upstream
  model         = "gpt-5"
  system_prompt = "D"
}

merge "integrate" {
  upstream    = worker.upstream
  sources     = [worker.downstream]
  max_reworks = 3
}
`,
	})

	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	upstreamBranch := git.WorkBranchName(h.runID, "worker.upstream")
	downstreamBranch := git.WorkBranchName(h.runID, "worker.downstream")
	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")

	h.completeNode(t, "worker.upstream", upstreamBranch, shaW1, nil)
	h.completeNode(t, "worker.downstream", downstreamBranch, shaW2, nil)

	// Freeze dispatch before planting the merge-conflict pair: the liveness reconcile that follows a
	// rework notification re-derives BasedSource from the upstream ref, which is exactly the tearing
	// this slice must not depend on (that is slice 101's dispatch-time concern).
	_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)

	// A merge conflict pins the (mergeBranch, shaMerge) pair on the reworked source.
	_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: "worker.downstream",
		SourceEpoch:    1,
		TargetBranch:   mergeBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusReworkSource,
			TargetBranch:    mergeBranch,
			LatestTargetSHA: shaMerge,
			FailureReport:   "rebase conflict in shared.txt",
		},
	})
	require.NoError(t, err)

	downstreamBaseBefore, downstreamSourceBefore := persistedNodeBasePair(t, h, "worker.downstream")
	require.Equal(t, shaMerge, downstreamBaseBefore, "reworked source must hold the merge target base_sha")
	require.Equal(t, mergeBranch, downstreamSourceBefore, "reworked source must hold the merge target based_source")

	mergeBaseBefore, mergeSourceBefore := persistedNodeBasePair(t, h, "merge.integrate")
	require.Equal(t, shaW1, mergeBaseBefore, "merge record base_sha must be pinned before the cascade")
	require.Equal(t, upstreamBranch, mergeSourceBefore, "merge record based_source must be pinned before the cascade")

	targetBaseBefore, targetSourceBefore := persistedNodeBasePair(t, h, "worker.upstream")
	require.NotEmpty(t, targetBaseBefore, "rerun target must hold a pinned base_sha before the rerun")
	require.NotEmpty(t, targetSourceBefore, "rerun target must hold a pinned based_source before the rerun")

	// The rerun target is reset with clearBase=false. Read the RunActor-persisted record from the
	// ResetForRerun RPC: that is after the cascade reset but before the follow-up Reconcile can
	// re-derive the pair, which would otherwise mask a clear with an identical-looking value.
	var targetAtReset struct {
		baseSHA     string
		basedSource string
		observed    bool
	}
	h.nodeCtrl.onResetForRerun = func(_, addr string) {
		if addr != "worker.upstream" || targetAtReset.observed {
			return
		}
		targetAtReset.baseSHA, targetAtReset.basedSource = persistedNodeBasePair(t, h, addr)
		targetAtReset.observed = true
	}

	rerunResp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: "worker.upstream", Reason: "test cascade"})
	require.NoError(t, err)
	require.True(t, rerunResp.Accepted)

	require.True(t, targetAtReset.observed, "rerun target must be reset through NodeController.ResetForRerun")
	assert.Equal(t, targetBaseBefore, targetAtReset.baseSHA, "rerun target must keep its pinned base_sha (clearBase=false)")
	assert.Equal(t, targetSourceBefore, targetAtReset.basedSource, "rerun target must keep its pinned based_source (clearBase=false)")

	targetBaseAfter, targetSourceAfter := persistedNodeBasePair(t, h, "worker.upstream")
	assert.Equal(t, targetBaseBefore, targetBaseAfter, "rerun target must still hold its pinned base_sha after the rerun")
	assert.Equal(t, targetSourceBefore, targetSourceAfter, "rerun target must still hold its pinned based_source after the rerun")

	for _, addr := range []string{"worker.downstream", "merge.integrate"} {
		baseSHA, basedSource := persistedNodeBasePair(t, h, addr)
		assert.Empty(t, baseSHA, "%s base_sha must be cleared by the cascade reset", addr)
		assert.Empty(t, basedSource, "%s based_source must be cleared together with base_sha", addr)
	}

	// The re-dispatched downstream must derive its base from the live upstream, not the stale merge branch.
	startsBefore := h.nodeCtrl.snapshot(h.runID, "worker.downstream").startCalls
	const shaUpstream2 = "7777777777777777777777777777777777777777"
	h.completeNode(t, "worker.upstream", upstreamBranch, shaUpstream2, nil)
	downstreamAfter := h.nodeCtrl.snapshot(h.runID, "worker.downstream")
	assert.Equal(t, startsBefore+1, downstreamAfter.startCalls,
		"worker.downstream must be dispatched exactly once more after its upstream completes")
	require.NotNil(t, downstreamAfter.lastReq, "worker.downstream must be re-dispatched after its upstream completes")
	assert.Equal(t, upstreamBranch, downstreamAfter.lastReq.BasedSource)
	assert.Equal(t, shaUpstream2, downstreamAfter.lastReq.BaseSHA)
}

func TestRunActor_FallbackCascadeClearsMergeRecordBasePair(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-fallback-cascade-reset-001")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "step1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Step 1"
}

worker "step2" {
  upstream      = worker.step1
  model         = "gpt-5"
  system_prompt = "Step 2"
}

worker "step3" {
  upstream      = worker.step2
  model         = "gpt-5"
  system_prompt = "Step 3"

  fallback "rework_step1" {
    on          = ["qc_exhausted"]
    target      = worker.step1
    max_reworks = 1
  }
}

merge "integrate" {
  upstream    = worker.step1
  sources     = [worker.step2]
  max_reworks = 3
}
`,
	})

	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	b1 := git.WorkBranchName(h.runID, "worker.step1")
	b2 := git.WorkBranchName(h.runID, "worker.step2")
	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")

	h.completeNode(t, "worker.step1", b1, shaW1, nil)
	h.completeNode(t, "worker.step2", b2, shaW2, nil)

	// Merge step2 cleanly so the merge record carries a non-empty pinned base pair.
	_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: "worker.step2",
		SourceEpoch:    1,
		TargetBranch:   mergeBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    mergeBranch,
			LatestTargetSHA: shaMerge,
			MergedCommitSHA: shaMerge,
		},
	})
	require.NoError(t, err)

	mergeBaseBefore, mergeSourceBefore := persistedNodeBasePair(t, h, "merge.integrate")
	require.NotEmpty(t, mergeBaseBefore)
	require.NotEmpty(t, mergeSourceBefore)
	step2BaseBefore, step2SourceBefore := persistedNodeBasePair(t, h, "worker.step2")
	require.NotEmpty(t, step2BaseBefore)
	require.NotEmpty(t, step2SourceBefore)

	step3 := h.nodeCtrl.snapshot(h.runID, "worker.step3")
	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.step3",
		Epoch:    step3.epoch,
		Status:   run.StatusFallbackTriggered,
		Outcome: &runner.NodeOutcome{
			Status:         runner.StatusFallbackTriggered,
			FallbackName:   "rework_step1",
			FallbackTarget: "worker.step1",
			FallbackReason: "qc_exhausted",
		},
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)

	mergeBaseAfter, mergeSourceAfter := persistedNodeBasePair(t, h, "merge.integrate")
	assert.Empty(t, mergeBaseAfter, "fallback cascade must clear the merge record base_sha")
	assert.Empty(t, mergeSourceAfter, "fallback cascade must clear the merge record based_source")

	// Downstream workers are reset with clearBase=false: their pinned base pair must survive verbatim.
	step2BaseAfter, step2SourceAfter := persistedNodeBasePair(t, h, "worker.step2")
	assert.Equal(t, step2BaseBefore, step2BaseAfter, "clearBase=false must preserve worker base_sha")
	assert.Equal(t, step2SourceBefore, step2SourceAfter, "clearBase=false must preserve worker based_source")
}

func findRunNodeSummary(t *testing.T, resp *run.GetRunStateResp, address string) run.NodeRunSummary {
	t.Helper()
	for _, rec := range resp.Nodes {
		if rec.Address == address {
			return rec
		}
	}
	t.Fatalf("run node %q not found", address)
	return run.NodeRunSummary{}
}

func TestRunActor_MergeEnqueueCanceledThenDeduplicatedCompletedSettlesSucceeded(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-enqueue-recovery")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.a]
}
`,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
	calls := 0
	h.mergeCtrl.mu.Lock()
	h.mergeCtrl.enqueueHook = func(req merge.EnqueueCandidateReq) (*merge.EnqueueCandidateResp, error, bool) {
		calls++
		if calls == 1 {
			return nil, context.Canceled, true
		}
		return &merge.EnqueueCandidateResp{
			Accepted:     true,
			Deduplicated: true,
			Ticket: merge.CandidateTicket{
				RequestID:       "merge-request-completed",
				RunID:           req.RunID,
				MergeNodeAddr:   req.MergeNodeAddr,
				MergeEpoch:      req.MergeEpoch,
				SourceNodeAddr:  req.SourceNodeAddr,
				SourceEpoch:     req.SourceEpoch,
				TargetBranch:    mergeBranch,
				CandidateBranch: req.CandidateBranch,
				Status:          merge.TicketStatusCompleted,
				MergedCommitSHA: shaMerge,
				LatestTargetSHA: shaMerge,
			},
		}, nil, true
	}
	h.mergeCtrl.mu.Unlock()

	aBranch := git.WorkBranchName(h.runID, "worker.a")
	h.completeNode(t, "worker.a", aBranch, shaW1, nil)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "retry deduplicated completed enqueue"})
	require.NoError(t, err)

	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusSucceeded, state.Status)
	mergeRec := findRunNodeSummary(t, state, "merge.integrate")
	assert.Equal(t, run.StatusSucceeded, mergeRec.Status)
	assert.Equal(t, shaMerge, mergeRec.CommitSHA)
	assert.Empty(t, mergeRec.ErrorMessage)
}

func TestRunActor_MergeReworkDuplicateDeliveryAndFailedAdvanceNeverDoubleCountsOrDispatchesStaleEpoch(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-rework-idempotent")
	startMergeReworkRun(t, h, "048b", "048d", "hold")

	bAddr := implementInstanceAddr("048b")
	dAddr := implementInstanceAddr("048d")
	bBranch := git.WorkBranchName(h.runID, bAddr)
	dBranch := git.WorkBranchName(h.runID, dAddr)
	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
	h.completeNode(t, bAddr, bBranch, shaW1, nil)
	h.completeNode(t, dAddr, dBranch, shaW2, nil)

	h.nodeCtrl.mu.Lock()
	h.nodeCtrl.advanceFailures = 1
	h.nodeCtrl.mu.Unlock()

	for range 3 {
		_, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
			RunID:          h.runID,
			MergeNodeAddr:  "merge.integrate",
			MergeEpoch:     1,
			SourceNodeAddr: dAddr,
			SourceEpoch:    1,
			TargetBranch:   mergeBranch,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusReworkSource,
				TargetBranch:    mergeBranch,
				LatestTargetSHA: shaMerge,
				FailureReport:   "duplicate conflict",
			},
		})
		require.NoError(t, err)
		h.pumpReconcile(t)
	}

	persisted := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")
	reworkCounts, ok := persisted["rework_counts"].(map[string]any)
	require.True(t, ok, "merge rework counts must be persisted")
	assert.Equal(t, float64(1), reworkCounts[dAddr], "duplicate conflict delivery must charge exactly one rework")

	dRec := h.nodeCtrl.snapshot(h.runID, dAddr)
	assert.Equal(t, []uint64{1, 2}, dRec.startEpochs, "the stale epoch must never be dispatched twice")
	require.Len(t, dRec.advanceCalls, 2, "the retained rework-advancing state must be retried")
	assert.Equal(t, uint64(2), dRec.advanceCalls[0].ExpectedEpoch)
	assert.Equal(t, uint64(2), dRec.advanceCalls[1].ExpectedEpoch)
	assert.Equal(t, mergeBranch, dRec.lastReq.BasedSource)
	assert.Equal(t, shaMerge, dRec.lastReq.BaseSHA)
}

// TestRunActor_MergeCandidateNotificationNeverCallsMergeActor pins the Issue #16 invariant: a merge
// candidate notification must be consumed without any RunActor -> MergeActor RPC, because MergeActor
// delivers it from inside its own turn and cannot release that turn until this reply returns.
func TestRunActor_MergeCandidateNotificationNeverCallsMergeActor(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-no-callback")
	startMergeReworkRun(t, h, "048b", "048d")

	bAddr := implementInstanceAddr("048b")
	bBranch := git.WorkBranchName(h.runID, bAddr)
	h.completeNode(t, bAddr, bBranch, shaW1, nil)

	release := make(chan struct{})
	var releaseOnce sync.Once
	// LIFO: the hook is detached before the release channel closes, and the channel closes before
	// the leaked-but-harmless blocked goroutine could outlive the test binary.
	t.Cleanup(func() { h.mergeCtrl.setGetStateHook(nil) })
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	h.mergeCtrl.setGetStateHook(func() { <-release })

	type notifyResult struct {
		resp *run.OnMergeCandidateResultResp
		err  error
	}
	done := make(chan notifyResult, 1)
	go func() {
		resp, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
			RunID:          h.runID,
			MergeNodeAddr:  "merge.integrate",
			MergeEpoch:     1,
			SourceNodeAddr: bAddr,
			SourceEpoch:    1,
			TargetBranch:   git.WorkBranchName(h.runID, "merge.integrate"),
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusSucceeded,
				TargetBranch:    git.WorkBranchName(h.runID, "merge.integrate"),
				LatestTargetSHA: shaMerge,
				MergedCommitSHA: shaMerge,
			},
		})
		done <- notifyResult{resp: resp, err: err}
	}()

	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.NotNil(t, got.resp)
		assert.True(t, got.resp.Accepted)
	case <-time.After(2 * time.Second):
		t.Fatal("OnMergeCandidateResult blocked on a synchronous MergeActor callback (issue #16 deadlock)")
	}

	assert.Equal(t, 0, h.mergeCtrl.getStateCallCount(),
		"RunActor must never call back into MergeActor while handling a merge candidate notification")
	persisted := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")
	assert.Equal(t, shaMerge, persisted["latest_target_sha"],
		"the persisted tip must come from the notification itself")
}

func TestRunActor_MergeCandidateTipPrecedence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		latest string
		merged string
		want   string
	}{
		{name: "merged-commit-fallback", latest: "", merged: shaMerge, want: shaMerge},
		{name: "latest-target-wins", latest: shaMerge2, merged: shaMerge, want: shaMerge2},
		{name: "latest-target-blank-fallback", latest: "   ", merged: shaW3, want: shaW3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newRunHarness(t, "run-merge-tip-"+tc.name)
			startMergeReworkRun(t, h, "048b", "048d")
			bAddr := implementInstanceAddr("048b")
			bBranch := git.WorkBranchName(h.runID, bAddr)
			h.completeNode(t, bAddr, bBranch, shaW1, nil)

			resp, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
				RunID:          h.runID,
				MergeNodeAddr:  "merge.integrate",
				MergeEpoch:     1,
				SourceNodeAddr: bAddr,
				SourceEpoch:    1,
				TargetBranch:   git.WorkBranchName(h.runID, "merge.integrate"),
				Result: runner.MergeCandidateResult{
					Status:          runner.MergeStatusSucceeded,
					TargetBranch:    git.WorkBranchName(h.runID, "merge.integrate"),
					LatestTargetSHA: tc.latest,
					MergedCommitSHA: tc.merged,
				},
			})
			require.NoError(t, err)
			require.NotNil(t, resp)
			require.True(t, resp.Accepted)
			assert.Equal(t, 0, h.mergeCtrl.getStateCallCount(),
				"tip precedence must be resolved from the notification, never from MergeActor")

			persisted := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")
			assert.Equal(t, tc.want, persisted["latest_target_sha"])
			assert.Equal(t, tc.want, persisted["commit_sha"])
		})
	}
}

// TestRunActor_MergeCandidateBlankTipKeepsPersistedTarget pins the consumer side of the notification
// contract's first-non-blank precedence: whitespace-only notification values are never written over
// the tip that the merge record already carries.
func TestRunActor_MergeCandidateBlankTipKeepsPersistedTarget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		latest string
		merged string
	}{
		{name: "whitespace-latest-blank-merged", latest: "   ", merged: ""},
		{name: "blank-latest-whitespace-merged", latest: "", merged: "\t"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newRunHarness(t, "run-merge-blank-tip-"+tc.name)
			startMergeReworkRun(t, h, "048b", "048d")
			bAddr := implementInstanceAddr("048b")
			bBranch := git.WorkBranchName(h.runID, bAddr)
			mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
			h.completeNode(t, bAddr, bBranch, shaW1, nil)

			patchPersistedRunState(t, h.runSM, func(state map[string]any) {
				rec := persistedNodeRecord(t, state, "merge.integrate")
				rec["latest_target_sha"] = shaMerge
				rec["commit_sha"] = shaMerge
			})

			resp, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
				RunID:          h.runID,
				MergeNodeAddr:  "merge.integrate",
				MergeEpoch:     1,
				SourceNodeAddr: bAddr,
				SourceEpoch:    1,
				TargetBranch:   mergeBranch,
				Result: runner.MergeCandidateResult{
					Status:          runner.MergeStatusSucceeded,
					TargetBranch:    mergeBranch,
					LatestTargetSHA: tc.latest,
					MergedCommitSHA: tc.merged,
				},
			})
			require.NoError(t, err)
			require.NotNil(t, resp)
			require.True(t, resp.Accepted)
			assert.Equal(t, 0, h.mergeCtrl.getStateCallCount(),
				"tip precedence must never fall back to a MergeActor RPC")

			persisted := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")
			assert.Equal(t, shaMerge, persisted["latest_target_sha"],
				"a whitespace-only notification tip must not overwrite the persisted target tip")
			assert.Equal(t, shaMerge, persisted["commit_sha"],
				"CommitSHA must retain the persisted target tip as well")
		})
	}
}

// TestRunActor_MergeNotificationDefersEveryMergeActorCall pins FR-001 for the direct/embedded
// configuration: the handler returns without touching MergeActor even when the follow-up reconcile has
// enqueue work ready, and the deferred reconcile still streams that candidate afterwards.
func TestRunActor_MergeNotificationDefersEveryMergeActorCall(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-deferred-merge-actor")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}

merge "pre" {
  upstream = worker.a
  sources  = [worker.b]
  strategy = "merge"
}

merge "integrate" {
  upstream = worker.a
  sources  = [worker.b, merge.pre]
  strategy = "squash"
}
`,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		Namespace:   "default",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	aBranch := git.WorkBranchName(h.runID, "worker.a")
	bBranch := git.WorkBranchName(h.runID, "worker.b")
	h.completeNode(t, "worker.a", aBranch, shaW1, nil)
	h.completeNode(t, "worker.b", bBranch, shaW2, nil)

	// merge.pre now provides a candidate for merge.integrate, so the post-notification reconcile has
	// enqueue work ready and would have to call MergeActor if it still ran inside the handler.
	enqBefore := h.mergeCtrl.enqueueCallCount()
	getBefore := h.mergeCtrl.getStateCallCount()

	preBranch := git.WorkBranchName(h.runID, "merge.pre")
	_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:           h.runID,
		MergeNodeAddr:   "merge.pre",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.b",
		SourceEpoch:     1,
		CandidateBranch: bBranch,
		TargetBranch:    preBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    preBranch,
			LatestTargetSHA: shaMerge,
			MergedCommitSHA: shaMerge,
		},
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)

	assert.Equal(t, enqBefore, h.mergeCtrl.enqueueCallCount(),
		"the notification handler must not enqueue merge candidates")
	assert.Equal(t, getBefore, h.mergeCtrl.getStateCallCount(),
		"the notification handler must not read merge state")

	h.pumpReconcile(t)
	assert.Greater(t, h.mergeCtrl.enqueueCallCount(), enqBefore,
		"the deferred reconcile must still stream the ready candidate")
	var streamed bool
	for _, e := range h.mergeCtrl.enqueuedSnapshots() {
		if e.MergeNodeAddr == "merge.integrate" && e.SourceNodeAddr == "merge.pre" {
			streamed = true
			assert.Equal(t, preBranch, e.CandidateBranch)
		}
	}
	assert.True(t, streamed, "merge.pre must reach merge.integrate after the reminder tick")
}

func TestRunActor_OutOfOrderMergeRecoveryPreservesLatestTargetSHA(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-out-of-order")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}

worker "c" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "C"
}

worker "d" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "D"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.a, worker.b, worker.c, worker.d]
}
`,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")

	for _, addr := range []string{"worker.a", "worker.b", "worker.c", "worker.d"} {
		branch := git.WorkBranchName(h.runID, addr)
		h.completeNode(t, addr, branch, shaW1, nil)
	}

	// MergeActor stamps Result.LatestTargetSHA from its persisted state at delivery time, so a notice
	// that is delivered after the queue already reached shaMerge2 carries shaMerge2 even when the
	// candidate's own merge commit is older. That producer-side stamp — not a RunActor callback — is
	// what keeps a late out-of-order notice from regressing the tip (issue #16).
	for _, item := range []struct {
		src  string
		sha  string
		tip  string
		rank int
	}{
		{"worker.c", shaW2, shaW2, 2},
		{"worker.d", shaMerge2, shaMerge2, 4},
		{"worker.a", shaMerge, shaMerge2, 3},
		{"worker.b", shaBase, shaMerge2, 1},
	} {
		resp, mErr := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
			RunID:          h.runID,
			MergeNodeAddr:  "merge.integrate",
			MergeEpoch:     1,
			SourceNodeAddr: item.src,
			SourceEpoch:    1,
			TargetBranch:   mergeBranch,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusSucceeded,
				TargetBranch:    mergeBranch,
				LatestTargetSHA: item.tip,
				MergedCommitSHA: item.sha,
			},
		})
		require.NoError(t, mErr)
		require.NotNil(t, resp)
		require.True(t, resp.Accepted, "item %d must be acknowledged", item.rank)
		h.pumpReconcile(t)
	}

	assert.Equal(t, 0, h.mergeCtrl.getStateCallCount(),
		"out-of-order recovery must not reintroduce the RunActor -> MergeActor callback")

	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusSucceeded, state.Status)
	mergeRec := findRunNodeSummary(t, state, "merge.integrate")
	assert.Equal(t, shaMerge2, mergeRec.CommitSHA, "a late old notice must not regress the target tip")
	assert.Empty(t, mergeRec.ErrorMessage)
}

// =============================================================================
// Slice 076a — DAG topology export, pruned ListDecisions and snapshot isolation.
// =============================================================================

// countingNodeController records every GetNodeState fan-out so a test can prove ListDecisions only
// reaches the nodes that can still own an undecided card.
type countingNodeController struct {
	run.NodeController

	mu    sync.Mutex
	calls []string
}

func newCountingNodeController(inner run.NodeController) *countingNodeController {
	return &countingNodeController{NodeController: inner}
}

func (c *countingNodeController) GetNodeState(ctx context.Context, runID, canonicalNodeAddr string) (*run.GetNodeStateResp, error) {
	c.mu.Lock()
	c.calls = append(c.calls, canonicalNodeAddr)
	c.mu.Unlock()
	return c.NodeController.GetNodeState(ctx, runID, canonicalNodeAddr)
}

func (c *countingNodeController) recorded() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

func (c *countingNodeController) reset() {
	c.mu.Lock()
	c.calls = nil
	c.mu.Unlock()
}

// blockingGitAdapter lets a test hold the RunActor mutex through a real Reconcile path: once armed
// it parks inside ResolveBranchSHA until the test closes the release channel.
type blockingGitAdapter struct {
	*fakeGitAdapter

	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
}

func newBlockingGitAdapter() *blockingGitAdapter {
	return &blockingGitAdapter{
		fakeGitAdapter: newFakeGitAdapter(),
		entered:        make(chan struct{}, 8),
		release:        make(chan struct{}),
	}
}

func (b *blockingGitAdapter) arm() {
	b.mu.Lock()
	b.armed = true
	b.mu.Unlock()
}

func (b *blockingGitAdapter) ResolveBranchSHA(ctx context.Context, repoURL, branch string, auth git.AuthConfig) (string, error) {
	b.mu.Lock()
	armed := b.armed
	b.mu.Unlock()
	if armed {
		select {
		case b.entered <- struct{}{}:
		default:
		}
		<-b.release
	}
	return b.fakeGitAdapter.ResolveBranchSHA(ctx, repoURL, branch, auth)
}

// rebindGitAdapter swaps the RunActor's GitAdapter while keeping the same Actor state and blobs.
func (h *runHarness) rebindGitAdapter(t *testing.T, adapter git.Adapter) {
	t.Helper()
	fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
		BlobStore:          h.blobStore,
		BundleCacheRoot:    filepath.Join(t.TempDir(), "rebound-bundles"),
		NodeController:     h.nodeCtrl,
		MergeController:    h.mergeCtrl,
		OperatorIndex:      &operatorAdapter{op: h.opActor},
		ConfigManager:      h.cfgMgr,
		EventPublisher:     h.events,
		ReminderScheduler:  h.remSched,
		GitAdapter:         adapter,
		ProcessLister:      h.procLister,
		ActionDispatcher:   h.actionDisp,
		Clock:              h.clock.Now,
		PublicationFactory: h.publicationFactory,
		Hooks:              sofahooks.SofaRunHooks{},
	}))
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
}

const dagTopologyRootHCL = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

dynamic_worker "fanout" {
  parallelism = 2

  workers = [
    for k in ["k1", "k2"] : {
      name          = k
      upstream      = worker.a
      model         = "gpt-5"
      system_prompt = "Fan ${k}"
    }
  ]
}

serialized_worker "chain" {
  upstream = worker.a

  workers = [
    for k in ["slice-0", "slice-1"] : {
      name          = k
      model         = "gpt-5"
      system_prompt = "Chain ${k}"
    }
  ]
}

merge "main" {
  upstream = worker.a
  sources  = dynamic_worker.fanout
}

module "sub" {
  source      = "./modules/sub"
  base_branch = worker.a.work_branch
}
`

const dagTopologyModuleHCL = `
variable "base_branch" {
  type = string
}

source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

worker "child" {
  upstream = {
    source = source.project
    ref    = var.base_branch
  }
  model         = "gpt-5"
  system_prompt = "Child"
}

worker "child2" {
  upstream      = worker.child
  model         = "gpt-5"
  system_prompt = "Child2"
}
`

// runStateIndex indexes the exported node summaries by canonical address.
func runStateIndex(t *testing.T, state *run.GetRunStateResp) map[string]run.NodeRunSummary {
	t.Helper()
	out := make(map[string]run.NodeRunSummary, len(state.Nodes))
	for _, n := range state.Nodes {
		out[n.CanonicalAddress] = n
	}
	return out
}

// TestGetRunStateExportsDAGTopology covers Story 2: every DAG node reports the canonical,
// sorted, deduplicated upstream edges it consumes and every expanded instance reports its
// expanding parent, while plan-local resource blocks never leak into the topology.
func TestGetRunStateExportsDAGTopology(t *testing.T) {
	t.Parallel()
	const runID = "run-076a-topology"
	h := newRunHarness(t, runID)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl":             dagTopologyRootHCL,
		"modules/sub/main.sofa.hcl": dagTopologyModuleHCL,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	// The dynamic / serialized instance nodes only exist once their upstream succeeded.
	h.completeNode(t, "worker.a", git.WorkBranchName(runID, "worker.a"), shaBase, nil)

	byAddr := runStateIndex(t, afterChainState(t, h))

	want := map[string][]string{
		"worker.a":                         nil,
		"dynamic_worker.fanout":            {"worker.a"},
		"dynamic_worker.fanout[k1]":        {"dynamic_worker.fanout"},
		"dynamic_worker.fanout[k2]":        {"dynamic_worker.fanout"},
		"serialized_worker.chain":          {"worker.a"},
		"serialized_worker.chain[slice-0]": {"serialized_worker.chain"},
		"serialized_worker.chain[slice-1]": {"serialized_worker.chain[slice-0]"},
		"merge.main":                       {"dynamic_worker.fanout", "worker.a"},
		"module.sub":                       {"worker.a"},
		"module.sub.worker.child":          {"module.sub"},
		"module.sub.worker.child2":         {"module.sub.worker.child"},
	}
	for addr, edges := range want {
		node, ok := byAddr[addr]
		require.True(t, ok, "run state must carry node %q", addr)
		assert.Equal(t, edges, node.DependsOn, "unexpected DependsOn for %s", addr)
	}

	assert.Equal(t, "dynamic_worker.fanout", byAddr["dynamic_worker.fanout[k1]"].ParentDynamicAddr)
	assert.Equal(t, "dynamic_worker.fanout", byAddr["dynamic_worker.fanout[k2]"].ParentDynamicAddr)
	assert.Equal(t, "serialized_worker.chain", byAddr["serialized_worker.chain[slice-0]"].ParentDynamicAddr)
	assert.Equal(t, "serialized_worker.chain", byAddr["serialized_worker.chain[slice-1]"].ParentDynamicAddr)
	assert.Empty(t, byAddr["worker.a"].ParentDynamicAddr, "a declared node has no expanding parent")
	assert.Empty(t, byAddr["module.sub.worker.child"].ParentDynamicAddr)

	// Every node's edge list must stay inside the DAG: no resource block may ever show up as an
	// upstream, no matter how deep the module nesting is.
	forbidden := map[string]struct{}{
		"source": {}, "sandbox": {}, "harness": {}, "model_provider": {}, "go_tool": {},
		"external_tool": {}, "mcp_server": {}, "action": {}, "trap": {}, "variable": {}, "output": {},
	}
	for _, n := range byAddr {
		for _, dep := range n.DependsOn {
			for _, segment := range strings.Split(dep, ".") {
				if idx := strings.IndexByte(segment, '['); idx >= 0 {
					segment = segment[:idx]
				}
				_, bad := forbidden[segment]
				assert.False(t, bad, "%s must not depend on non-DAG resource %q", n.CanonicalAddress, dep)
			}
		}
	}
}

// TestGetRunStateExportsTrapDecisions covers Story 2: the RunActor-owned trap cards parked on
// hosts without a NodeActor are part of the run projection.
func TestGetRunStateExportsTrapDecisions(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-076a-trap-projections", `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`)

	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		state["trap_decisions"] = []any{
			map[string]any{
				"card_id":   "trap-card-1",
				"run_id":    h.runID,
				"node_addr": "merge.gate",
				"epoch":     float64(1),
				"kind":      string(run.DecisionKindTrapHuman),
				"status":    string(run.DecisionStatusPending),
				"question":  "Approve the merge?",
			},
		}
	})
	// The patch bypasses the actor, so reactivate it to read the patched persisted state.
	h.rebuildColdRunActor(t)

	state := afterChainState(t, h)
	require.Len(t, state.TrapDecisions, 1)
	card := state.TrapDecisions[0]
	assert.Equal(t, "trap-card-1", card.CardID)
	assert.Equal(t, "merge.gate", card.NodeAddr)
	assert.Equal(t, run.DecisionStatusPending, card.Status)
	assert.Equal(t, run.DecisionKindTrapHuman, card.Kind)
	assert.Equal(t, "Approve the merge?", card.Question)

	all, err := h.runClient.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err)
	require.Len(t, all.Decisions, 1)
	assert.Equal(t, "trap-card-1", all.Decisions[0].CardID)

	scoped, err := h.runClient.ListDecisions(h.ctx, &run.ListDecisionsReq{NodeAddr: "merge.gate"})
	require.NoError(t, err)
	require.Len(t, scoped.Decisions, 1)
	assert.Equal(t, "trap-card-1", scoped.Decisions[0].CardID)
}

func manyWorkerBody(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, `
worker "w%02d" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W%02d"
}
`, i, i)
	}
	return b.String()
}

// TestListDecisionsPrunesByWorkerStatus covers Story 3: a PENDING listing only fans out to the
// workers that can own an undecided gate, while an unfiltered listing keeps the full history.
func TestListDecisionsPrunesByWorkerStatus(t *testing.T) {
	t.Parallel()
	const runID = "run-076a-list-decisions"
	var counting *countingNodeController
	h := startAfterChainRunWithNodeController(t, runID, manyWorkerBody(17),
		func(nc *fakeNodeController) run.NodeController {
			counting = newCountingNodeController(nc)
			return counting
		})
	require.NotNil(t, counting)

	type workerPlan struct {
		status  run.NodeStatus
		cardSts run.DecisionCardStatus
	}
	plan := make(map[string]workerPlan, 17)
	for i := 1; i <= 17; i++ {
		addr := fmt.Sprintf("worker.w%02d", i)
		switch {
		case i <= 10:
			plan[addr] = workerPlan{status: run.StatusSucceeded, cardSts: run.DecisionStatusAnswered}
		case i <= 15:
			plan[addr] = workerPlan{status: run.StatusPending, cardSts: run.DecisionStatusPending}
		case i == 16:
			plan[addr] = workerPlan{status: run.StatusWaitingHuman, cardSts: run.DecisionStatusPending}
		default:
			plan[addr] = workerPlan{status: run.StatusPaused, cardSts: run.DecisionStatusPending}
		}
	}

	h.nodeCtrl.mu.Lock()
	for addr, p := range plan {
		rec := h.nodeCtrl.getOrInit(runID, addr)
		rec.status = p.status
		rec.cards = []run.DecisionCard{{
			CardID:   "card-" + addr,
			RunID:    runID,
			NodeAddr: addr,
			Epoch:    1,
			Kind:     run.DecisionKindRequestDecision,
			Status:   p.cardSts,
			Question: "decision for " + addr,
		}}
	}
	h.nodeCtrl.mu.Unlock()

	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		for addr, p := range plan {
			rec := persistedNodeRecord(t, state, addr)
			rec["status"] = string(p.status)
			if p.status == run.StatusSucceeded {
				rec["work_branch"] = git.WorkBranchName(runID, addr)
				rec["commit_sha"] = shaBase
			}
		}
	})

	counting.reset()
	pending, err := h.runClient.ListDecisions(h.ctx, &run.ListDecisionsReq{Status: run.DecisionStatusPending})
	require.NoError(t, err)

	calls := counting.recorded()
	slices.Sort(calls)
	assert.Equal(t, []string{"worker.w16"}, calls,
		"a PENDING listing must only fan out to WAITING_HUMAN nodes that can own an undecided card")

	gotAddrs := make([]string, 0, len(pending.Decisions))
	for _, c := range pending.Decisions {
		gotAddrs = append(gotAddrs, c.NodeAddr)
	}
	slices.Sort(gotAddrs)
	assert.Equal(t, []string{"worker.w16"}, gotAddrs,
		"a PAUSED node must not keep a stale PENDING card visible")

	counting.reset()
	all, err := h.runClient.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err)
	assert.Len(t, counting.recorded(), 17, "an unfiltered listing keeps the full historical fan-out")
	assert.Len(t, all.Decisions, 17)
	answered := 0
	for _, c := range all.Decisions {
		if c.Status == run.DecisionStatusAnswered {
			answered++
		}
	}
	assert.Equal(t, 10, answered, "answered cards of already-succeeded workers stay in the history")

	// The NodeAddr-scoped path stays a pure RunActor-owned read: no worker fan-out at all.
	counting.reset()
	_, err = h.runClient.ListDecisions(h.ctx, &run.ListDecisionsReq{NodeAddr: "merge.gate"})
	require.NoError(t, err)
	assert.Empty(t, counting.recorded())
}

// faultingNodeController injects a GetNodeState fault for one address so a test can prove the
// fan-out propagates RPC failures instead of returning a silently partial listing. A nilErrAddr
// models a virtual actor that reports no state at all, which is "no cards" rather than a failure.
type faultingNodeController struct {
	run.NodeController

	errAddr    string
	err        error
	nilErrAddr string
}

func (f *faultingNodeController) GetNodeState(ctx context.Context, runID, canonicalNodeAddr string) (*run.GetNodeStateResp, error) {
	if canonicalNodeAddr == f.errAddr {
		return nil, f.err
	}
	if canonicalNodeAddr == f.nilErrAddr {
		return nil, nil
	}
	return f.NodeController.GetNodeState(ctx, runID, canonicalNodeAddr)
}

// TestListDecisionsPropagatesFanOutError is the QC-003 regression: contracts/list-decisions.md
// requires the first non-nil fan-out error to abort the listing. Suppressing it would turn a partial
// NodeActor failure into a successful-looking, silently incomplete answer.
func TestListDecisionsPropagatesFanOutError(t *testing.T) {
	t.Parallel()
	const runID = "run-076a-list-decisions-errors"
	fault := &faultingNodeController{errAddr: "worker.w02", err: errors.New("node state rpc exploded")}
	fault.NodeController = newFakeNodeController()
	h := startAfterChainRunWithNodeController(t, runID, manyWorkerBody(3),
		func(_ *fakeNodeController) run.NodeController { return fault })

	_, err := h.runClient.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.Error(t, err, "a fan-out RPC failure must abort the listing")
	assert.ErrorIs(t, err, fault.err, "the underlying NodeController error must be preserved")
	assert.Contains(t, err.Error(), "worker.w02", "the failing node must be identifiable")
}

// TestListDecisionsToleratesNilNodeState is the companion invariant: a nil GetNodeState response is
// "no cards", never a failure. Dapr materializes a never-dispatched virtual actor as empty state, so
// treating that as an error would break every unfiltered listing.
func TestListDecisionsToleratesNilNodeState(t *testing.T) {
	t.Parallel()
	const runID = "run-076a-list-decisions-nil-state"
	fault := &faultingNodeController{nilErrAddr: "worker.w02"}
	fault.NodeController = newFakeNodeController()
	h := startAfterChainRunWithNodeController(t, runID, manyWorkerBody(3),
		func(_ *fakeNodeController) run.NodeController { return fault })

	resp, err := h.runClient.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err, "a nil node state is not a fan-out failure")

	// w01 and w03 still contribute their cards; the stateless host contributes none.
	for _, card := range resp.Decisions {
		assert.NotEqual(t, "worker.w02", card.NodeAddr,
			"a nil node state must contribute no cards")
	}
}

// listDecisionsCoordinatorHCL declares one plain worker plus both coordinator kinds, so a listing
// test can prove that coordinator-owned cards are candidates too.
const listDecisionsCoordinatorHCL = `
worker "seed" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Seed"
}

dynamic_worker "fan" {
  parallelism = 1

  workers = [
    for k in ["k1"] : {
      name          = k
      upstream      = worker.seed
      model         = "gpt-5"
      system_prompt = "Fan ${k}"
    }
  ]
}

serialized_worker "chain" {
  upstream = worker.seed

  workers = [
    for k in ["s0"] : {
      name          = k
      model         = "gpt-5"
      system_prompt = "Chain ${k}"
    }
  ]
}
`

// TestListDecisionsIncludesCoordinatorHosts is the QC-001 regression: contracts/list-decisions.md
// names worker, dynamic_worker and serialized_worker as candidate decision hosts, and both
// coordinator kinds really do park a gate (a dynamic_worker mirrors any waiting instance, a parked
// serialized_worker slice parks the whole chain), so their cards must never be dropped from either
// listing.
func TestListDecisionsIncludesCoordinatorHosts(t *testing.T) {
	t.Parallel()
	const runID = "run-076a-list-decisions-coordinators"
	var counting *countingNodeController
	h := startAfterChainRunWithNodeController(t, runID, listDecisionsCoordinatorHCL,
		func(nc *fakeNodeController) run.NodeController {
			counting = newCountingNodeController(nc)
			return counting
		})
	require.NotNil(t, counting)

	// worker.seed already succeeded, so it must be pruned from a PENDING fan-out while its
	// answered card stays visible in the unfiltered history.
	hosts := map[string]struct {
		status  run.NodeStatus
		cardSts run.DecisionCardStatus
	}{
		"worker.seed":             {run.StatusSucceeded, run.DecisionStatusAnswered},
		"dynamic_worker.fan":      {run.StatusWaitingHuman, run.DecisionStatusPending},
		"serialized_worker.chain": {run.StatusWaitingHuman, run.DecisionStatusPending},
	}
	h.nodeCtrl.mu.Lock()
	for addr, host := range hosts {
		rec := h.nodeCtrl.getOrInit(runID, addr)
		rec.status = host.status
		rec.cards = []run.DecisionCard{{
			CardID:   "card-" + addr,
			RunID:    runID,
			NodeAddr: addr,
			Epoch:    1,
			Kind:     run.DecisionKindRequestDecision,
			Status:   host.cardSts,
			Question: "decision for " + addr,
		}}
	}
	h.nodeCtrl.mu.Unlock()

	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		for addr, host := range hosts {
			rec := persistedNodeRecord(t, state, addr)
			rec["status"] = string(host.status)
		}
	})

	counting.reset()
	pending, err := h.runClient.ListDecisions(h.ctx, &run.ListDecisionsReq{Status: run.DecisionStatusPending})
	require.NoError(t, err)
	calls := counting.recorded()
	slices.Sort(calls)
	assert.Equal(t, []string{"dynamic_worker.fan", "serialized_worker.chain"}, calls,
		"coordinator hosts in a parkable status must be queried by a PENDING listing")
	pendingAddrs := make([]string, 0, len(pending.Decisions))
	for _, c := range pending.Decisions {
		pendingAddrs = append(pendingAddrs, c.NodeAddr)
	}
	slices.Sort(pendingAddrs)
	assert.Equal(t, []string{"dynamic_worker.fan", "serialized_worker.chain"}, pendingAddrs,
		"a coordinator-owned parked gate must appear in the PENDING listing")

	counting.reset()
	all, err := h.runClient.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err)
	allCalls := counting.recorded()
	slices.Sort(allCalls)
	assert.Equal(t, []string{"dynamic_worker.fan", "serialized_worker.chain", "worker.seed"}, allCalls,
		"an unfiltered listing fans out to every decision-host kind")
	allAddrs := make([]string, 0, len(all.Decisions))
	for _, c := range all.Decisions {
		allAddrs = append(allAddrs, c.NodeAddr)
	}
	slices.Sort(allAddrs)
	assert.Equal(t, []string{"dynamic_worker.fan", "serialized_worker.chain", "worker.seed"}, allAddrs,
		"coordinator cards belong to the historical listing as well")
}

// dagTopologyDependencyFreeModuleHCL is a child module whose only DAG node references no other
// block at all, so plan.NodeSpec.Dependencies is empty (not merely filtered down to nothing).
const dagTopologyDependencyFreeModuleHCL = `
variable "base_branch" {
  type = string
}

source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

preserve "pin" {
  url    = "https://github.com/example/sofa.git"
  branch = "release"
}
`

// TestDependsOnInjectsModuleRootForDependencyFreeNode is the QC-002 regression: a child-module
// root with an EMPTY Dependencies list is entered through its module host exactly like one whose
// dependencies were all filtered out, so it must depend on the module prefix rather than nothing.
func TestDependsOnInjectsModuleRootForDependencyFreeNode(t *testing.T) {
	t.Parallel()
	const runID = "run-076a-dependency-free-module-root"
	h := newRunHarness(t, runID)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

module "sub" {
  source      = "./modules/sub"
  base_branch = worker.a.work_branch
}
`,
		"modules/sub/main.sofa.hcl": dagTopologyDependencyFreeModuleHCL,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	byAddr := runStateIndex(t, afterChainState(t, h))
	root, ok := byAddr["module.sub.preserve.pin"]
	require.True(t, ok, "the dependency-free child-module node must be seeded")
	assert.Equal(t, []string{"module.sub"}, root.DependsOn,
		"an empty Dependencies list must still reach the module-root injection")
}

// TestGetRunStateServesSnapshotWhileReconcileHoldsLock covers Story 4: a published snapshot is
// served without taking the actor mutex, so a slow reconcile cannot stall state reads.
func TestGetRunStateServesSnapshotWhileReconcileHoldsLock(t *testing.T) {
	t.Parallel()
	const runID = "run-076a-snapshot-lock"
	h := newRunHarness(t, runID)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

merge "m" {
  upstream = {
    source = source.project
    ref    = "release-branch"
  }
  sources = [worker.w1]
}
`,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	h.completeNode(t, "worker.w1", git.WorkBranchName(runID, "worker.w1"), shaBase, nil)

	blocker := newBlockingGitAdapter()
	h.rebindGitAdapter(t, blocker)

	warm, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusRunning, warm.Status)
	require.NotEmpty(t, warm.Nodes)

	// Force the next reconcile to re-resolve the merge upstream through the Git adapter, which
	// parks inside the RunActor lock for as long as this test wants.
	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		persistedNodeRecord(t, state, "merge.m")["base_sha"] = ""
	})

	blocker.arm()
	reconcileDone := make(chan struct{})
	go func() {
		defer close(reconcileDone)
		_, _ = h.runActor.Reconcile(context.Background(), &run.ReconcileReq{Reason: "snapshot_probe"})
	}()

	select {
	case <-blocker.entered:
	case <-time.After(10 * time.Second):
		close(blocker.release)
		<-reconcileDone
		t.Fatal("reconcile never reached the blocked git adapter")
	}

	start := time.Now()
	snap, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	elapsed := time.Since(start)
	require.NoError(t, err)
	assert.Less(t, elapsed, 250*time.Millisecond,
		"GetRunState must serve the published snapshot instead of waiting for the lock")
	assert.Equal(t, warm.Status, snap.Status)
	assert.Len(t, snap.Nodes, len(warm.Nodes))

	close(blocker.release)
	<-reconcileDone
}

// TestGetRunStateSnapshotIsImmutable covers Story 4: callers can never corrupt the shared
// snapshot, and the snapshot never aliases the persisted actor state.
func TestGetRunStateSnapshotIsImmutable(t *testing.T) {
	t.Parallel()
	const runID = "run-076a-snapshot-immutable"
	h := startAfterChainRun(t, runID, `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`)

	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		state["outputs"] = map[string]any{
			"artifact_dir": map[string]any{
				"name":       "artifact_dir",
				"value_json": json.RawMessage(`"build"`),
			},
		}
		state["trap_decisions"] = []any{
			map[string]any{
				"card_id":   "trap-card-1",
				"run_id":    runID,
				"node_addr": "merge.gate",
				"epoch":     float64(1),
				"kind":      string(run.DecisionKindTrapHuman),
				"status":    string(run.DecisionStatusPending),
				"question":  "Approve?",
			},
		}
	})
	// The patch bypasses the actor, so reactivate it to read the patched persisted state.
	h.rebuildColdRunActor(t)

	first, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.NotEmpty(t, first.Nodes)
	require.NotEmpty(t, first.Outputs)
	require.Len(t, first.TrapDecisions, 1)

	first.Nodes[0].CanonicalAddress = "mutated.node"
	first.Nodes[0].DependsOn = append(first.Nodes[0].DependsOn, "mutated.dep")
	for k, out := range first.Outputs {
		out.Name = "mutated-output"
		first.Outputs[k] = out
	}
	first.TrapDecisions[0].Question = "mutated question"
	first.TrapDecisions = append(first.TrapDecisions, run.DecisionCard{CardID: "injected"})

	second, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	for _, n := range second.Nodes {
		assert.NotEqual(t, "mutated.node", n.CanonicalAddress)
		assert.NotContains(t, n.DependsOn, "mutated.dep")
	}
	for _, out := range second.Outputs {
		assert.NotEqual(t, "mutated-output", out.Name)
	}
	require.Len(t, second.TrapDecisions, 1)
	assert.NotEqual(t, "mutated question", second.TrapDecisions[0].Question)
	assert.NotEqual(t, "injected", second.TrapDecisions[0].CardID)

	// A cold rebuild re-reads the persisted state: the snapshot must never have aliased it.
	h.rebuildColdRunActor(t)
	third, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.NotEmpty(t, third.Nodes)
	for _, n := range third.Nodes {
		assert.NotEqual(t, "mutated.node", n.CanonicalAddress)
		assert.NotContains(t, n.DependsOn, "mutated.dep")
	}
	require.Len(t, third.TrapDecisions, 1)
	assert.NotEqual(t, "mutated question", third.TrapDecisions[0].Question)
}

const divergeRepoURL = "https://github.com/example/sofa.git"

func divergePipelinePlan() string {
	return `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "plan" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.copilot
  model         = "gpt-5"
  system_prompt = "Plan"
}

worker "impl" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.copilot
  model         = "gpt-5"
  system_prompt = "Implement"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.impl]
}

output "merged_sha" {
  value = merge.integrate.commit_sha
}
`
}

func TestRunActor_StartRunSeededDivergedRunSkipsReusedUpstream(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})

	// The child only ever owns refs under its own run id: the fork anchors the reused commits at
	// `sofa/work/run-2/...` / `sofa/base/run-2/...` so the child's cleanup can never delete a
	// parent ref.
	reusedBranch := git.WorkBranchName(h.runID, "worker.plan")
	reusedAnchor := git.BaseBranchName(h.runID, "worker.plan")
	result := `{"slices":3}`
	reusedArtifact := artifact.PublishedArtifact{
		ID:      "art-plan-1",
		Name:    "plan",
		Type:    "file",
		RelPath: "plan.json",
	}

	startResp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		Lineage: &run.DivergeLineage{
			ParentRunID:      "run-1",
			DivergedFromNode: "worker.impl",
			BaseMode:         "work_head",
		},
		SeededNodes: map[string]run.SeededNodeSpec{
			"worker.plan": {
				Status:      run.StatusSucceeded,
				BasedSource: "main",
				BaseSHA:     shaBase,
				RepoURL:     divergeRepoURL,
				WorkBranch:  reusedBranch,
				CommitSHA:   shaW1,
				Result:      &result,
				Artifacts:   []artifact.PublishedArtifact{reusedArtifact},
				ReusedFrom:  &run.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
			},
		},
		SeededArtifacts: map[string]artifact.PublishedArtifact{reusedArtifact.ID: reusedArtifact},
		SeededLedgerEntries: []git.BranchEntry{
			{RepoURL: divergeRepoURL, Branch: reusedBranch, BaseSHA: shaBase, Kind: git.KindWorkBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
			{RepoURL: divergeRepoURL, Branch: reusedAnchor, BaseSHA: shaBase, Kind: git.KindBaseBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
		},
		PinnedNodeBases: map[string]run.PinnedBaseSpec{
			"worker.impl": {RepoURL: divergeRepoURL, BasedSource: reusedBranch, BaseSHA: shaW1},
		},
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted, startResp.ErrorMessage)
	assert.Equal(t, run.RunStatusRunning, startResp.Status)

	planRec := h.nodeCtrl.snapshot(h.runID, "worker.plan")
	assert.Zero(t, planRec.startCalls, "a seeded upstream must never be dispatched")
	require.Len(t, planRec.seedCalls, 1, "the reused worker must be seeded into its NodeActor")
	assert.Equal(t, shaW1, planRec.seedCalls[0].CommitSHA)
	assert.Equal(t, shaBase, planRec.seedCalls[0].BaseSHA)
	assert.Equal(t, "main", planRec.seedCalls[0].BasedSource)
	assert.JSONEq(t, result, *planRec.seedCalls[0].Result)
	require.Len(t, planRec.seedCalls[0].Artifacts, 1)
	assert.Equal(t, "art-plan-1", planRec.seedCalls[0].Artifacts[0].ID)
	assert.Equal(t, run.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1}, planRec.seedCalls[0].ReusedFrom)

	implRec := h.nodeCtrl.snapshot(h.runID, "worker.impl")
	require.Equal(t, 1, implRec.startCalls, "the diverged start node must dispatch in the first reconcile")
	require.NotNil(t, implRec.lastReq)
	assert.Equal(t, shaW1, implRec.lastReq.BaseSHA, "the diverged node must start from its pinned base")
	assert.Equal(t, reusedBranch, implRec.lastReq.BasedSource)

	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.NotNil(t, state.Lineage)
	assert.Equal(t, "run-1", state.Lineage.ParentRunID)
	assert.Equal(t, "worker.impl", state.Lineage.DivergedFromNode)
	assert.Equal(t, "work_head", state.Lineage.BaseMode)

	var reused *run.NodeRunSummary
	for i := range state.Nodes {
		if state.Nodes[i].CanonicalAddress == "worker.plan" {
			reused = &state.Nodes[i]
		}
	}
	require.NotNil(t, reused)
	assert.Equal(t, run.StatusSucceeded, reused.Status)
	assert.Equal(t, shaW1, reused.CommitSHA)
	assert.Equal(t, reusedBranch, reused.WorkBranch)
	require.Len(t, reused.Artifacts, 1)

	var anchors []string
	for _, entry := range state.Ledger.Entries {
		if entry.Kind == git.KindBaseBranch {
			anchors = append(anchors, entry.Branch)
		}
	}
	assert.Contains(t, anchors, reusedAnchor, "the seed ledger must carry the base anchor so DeleteRun can clean it")
	assert.Contains(t, state.PublishedArtifacts, "art-plan-1")

	implBranch := git.WorkBranchName(h.runID, "worker.impl")
	h.completeNode(t, "worker.impl", implBranch, shaW2, nil)
	enqueued := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enqueued, 1)
	assert.Equal(t, "worker.impl", enqueued[0].SourceNodeAddr)
	deliverMergeSuccess(t, h, "worker.impl", 1, implBranch, shaW2)

	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusSucceeded, st.Status)
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, "worker.plan").startCalls,
		"the reused upstream must stay skipped for the whole run")
}

func TestRunActor_StartRunSeedsExpandedDynamicChildren(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2-dyn")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

dynamic_worker "tasks" {
  workers = [
    for item_key in toset(["a", "b"]) : {
      name          = item_key
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Do ${item_key}"
    }
  ]
}

merge "integrate" {
  upstream = source.project
  sources  = dynamic_worker.tasks
}
`,
	})

	// The reused set of an expanded dynamic_worker is the aggregate node plus its completed child
	// instances. The seeded expansion metadata is deliberately different from what the plan would
	// evaluate (reverse key order and a marker element) so a re-expansion would be observable.
	seededElemB, err := run.EncodeWireValue(cty.ObjectVal(map[string]cty.Value{
		"name":          cty.StringVal("b"),
		"system_prompt": cty.StringVal("seeded-b"),
	}))
	require.NoError(t, err)
	seededElemA, err := run.EncodeWireValue(cty.ObjectVal(map[string]cty.Value{
		"name":          cty.StringVal("a"),
		"system_prompt": cty.StringVal("seeded-a"),
	}))
	require.NoError(t, err)
	seeded := map[string]run.SeededNodeSpec{
		"dynamic_worker.tasks": {
			Status:          run.StatusSucceeded,
			Kind:            "dynamic_worker",
			DynamicExpanded: true,
			DynamicKeys:     []string{"b", "a"},
			DynamicElements: map[string]run.WireValue{"b": seededElemB, "a": seededElemA},
			ReusedFrom:      &run.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
		},
	}
	for i, key := range []string{"a", "b"} {
		addr := "dynamic_worker.tasks[" + key + "]"
		seeded[addr] = run.SeededNodeSpec{
			Status:      run.StatusSucceeded,
			Kind:        "worker",
			BasedSource: "main",
			BaseSHA:     shaBase,
			RepoURL:     divergeRepoURL,
			WorkBranch:  git.WorkBranchName(h.runID, addr),
			CommitSHA:   []string{shaW1, shaW2}[i],
			ReusedFrom:  &run.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
		}
	}

	_, err = h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		Lineage: &run.DivergeLineage{
			ParentRunID:      "run-1",
			DivergedFromNode: "merge.integrate",
			BaseMode:         "base",
		},
		SeededNodes: seeded,
		SeededLedgerEntries: []git.BranchEntry{
			{RepoURL: divergeRepoURL, Branch: git.BaseBranchName(h.runID, "dynamic_worker.tasks[a]"), BaseSHA: shaBase, Kind: git.KindBaseBranch, OwnerNode: "dynamic_worker.tasks[a]", Epoch: 1, Registered: true},
		},
	})
	require.NoError(t, err)

	parentState, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	var parentNode *run.NodeRunSummary
	instanceAddrs := map[string]bool{}
	for i := range parentState.Nodes {
		switch parentState.Nodes[i].CanonicalAddress {
		case "dynamic_worker.tasks":
			parentNode = &parentState.Nodes[i]
		default:
			instanceAddrs[parentState.Nodes[i].CanonicalAddress] = true
		}
	}
	require.NotNil(t, parentNode)
	assert.Equal(t, run.StatusSucceeded, parentNode.Status,
		"the reused expanded parent must stay SUCCEEDED")
	assert.Equal(t, map[string]bool{
		"dynamic_worker.tasks[a]": true,
		"dynamic_worker.tasks[b]": true,
		"merge.integrate":         true,
	}, instanceAddrs,
		"reconcile must not re-expand the reused dynamic_worker into new instances")

	persisted := loadPersistedRunStateMap(t, h.runSM)
	parentRec := persistedNodeRecord(t, persisted, "dynamic_worker.tasks")
	assert.Equal(t, []any{"b", "a"}, parentRec["dynamic_keys"],
		"the seeded expansion keys must not be re-evaluated from the plan")
	elements, ok := parentRec["dynamic_elements"].(map[string]any)
	require.True(t, ok, "the persisted parent must keep its seeded dynamic elements")
	require.Contains(t, elements, "b")
	expectedElem := map[string]any{}
	rawElem, err := json.Marshal(seededElemB)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawElem, &expectedElem))
	assert.Equal(t, expectedElem, elements["b"],
		"the seeded expansion element must survive reconcile untouched")

	for _, key := range []string{"a", "b"} {
		addr := "dynamic_worker.tasks[" + key + "]"
		rec := h.nodeCtrl.snapshot(h.runID, addr)
		assert.Zero(t, rec.startCalls, "%s is reused and must not be dispatched", addr)
		require.Len(t, rec.seedCalls, 1, "%s must be seeded into its NodeActor", addr)
	}
	enqueued := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enqueued, 2, "both seeded children must stream into the merge")
	for _, e := range enqueued {
		assert.NotEmpty(t, e.CandidateBranch)
	}

	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
	deliverMergeSuccess(t, h, "dynamic_worker.tasks[a]", 1, mergeBranch, shaW1)
	deliverMergeSuccess(t, h, "dynamic_worker.tasks[b]", 1, mergeBranch, shaW2)

	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusSucceeded, st.Status)
	for _, key := range []string{"a", "b"} {
		addr := "dynamic_worker.tasks[" + key + "]"
		assert.Zero(t, h.nodeCtrl.snapshot(h.runID, addr).startCalls)
	}
}

func TestRunActor_SeededDivergedRunSurvivesParentRunDeletion(t *testing.T) {
	t.Parallel()

	// One remote repository and one blob store shared by both Runs: this is what makes the test a
	// self-containment proof, because deleting the parent really deletes the objects the child
	// would otherwise be borrowing.
	hParent := newRunHarness(t, "run-1")
	deps := &sharedRunDeps{blobStore: hParent.blobStore, gitAdapter: hParent.gitAdapter}
	hChild := newRunHarnessWithDeps(t, "run-2", deps)
	require.Same(t, hParent.gitAdapter, hChild.gitAdapter, "both Runs must talk to the same remote")
	require.Same(t, hParent.blobStore, hChild.blobStore, "both Runs must read the same blob store")

	parentPlanBranch := git.WorkBranchName("run-1", "worker.plan")
	parentAnchor := git.BaseBranchName("run-1", "worker.plan")
	parentCkpt := git.CheckpointBranchName("run-1", "worker.plan", 1)
	childPlanBranch := git.WorkBranchName("run-2", "worker.plan")
	childAnchor := git.BaseBranchName("run-2", "worker.plan")

	// The parent produces a real artifact object and its own refs on the shared remote.
	parentArtifactKey := "runs/run-1/artifacts/art-plan-1"
	childArtifactKey := "runs/run-2/artifacts/art-plan-1"
	_, err := hParent.blobStore.Put(hParent.ctx, parentArtifactKey, strings.NewReader("parent-plan-bytes"), "")
	require.NoError(t, err)
	// The fork copies the reused artifact under the child's own prefix before the child starts.
	_, err = hChild.blobStore.Put(hChild.ctx, childArtifactKey, strings.NewReader("parent-plan-bytes"), "")
	require.NoError(t, err)
	hParent.gitAdapter.setBranchSHA(divergeRepoURL, parentPlanBranch, shaW1)
	hParent.gitAdapter.setBranchSHA(divergeRepoURL, parentAnchor, shaBase)
	hParent.gitAdapter.setBranchSHA(divergeRepoURL, parentCkpt, shaW1)
	hParent.gitAdapter.setBranchSHA(divergeRepoURL, childPlanBranch, shaW1)
	hParent.gitAdapter.setBranchSHA(divergeRepoURL, childAnchor, shaW1)

	metaParent, _ := buildAndStoreSofaPlan(t, hParent.ctx, hParent.blobStore, hParent.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	_, err = hParent.runClient.StartRun(hParent.ctx, &run.StartRunReq{
		RunID:       hParent.runID,
		PlanBlobKey: metaParent.Key,
		PlanSHA256:  metaParent.SHA256,
	})
	require.NoError(t, err)

	for _, entry := range []git.BranchEntry{
		{RepoURL: divergeRepoURL, Branch: parentPlanBranch, BaseSHA: shaBase, Kind: git.KindWorkBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
		{RepoURL: divergeRepoURL, Branch: parentAnchor, BaseSHA: shaBase, Kind: git.KindBaseBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
		{RepoURL: divergeRepoURL, Branch: parentCkpt, BaseSHA: shaBase, Kind: git.KindCheckpointBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
	} {
		_, err := hParent.runActor.RegisterManagedBranch(hParent.ctx, &run.RegisterManagedBranchReq{
			RunID:    hParent.runID,
			NodeAddr: entry.OwnerNode,
			Epoch:    entry.Epoch,
			RepoURL:  entry.RepoURL,
			Branch:   entry.Branch,
			BaseSHA:  entry.BaseSHA,
			Kind:     entry.Kind,
		})
		require.NoError(t, err)
	}
	hParent.completeNode(t, "worker.plan", parentPlanBranch, shaW1, nil)
	parentAnchorCount := len(hParent.gitAdapter.anchored())

	metaChild, _ := buildAndStoreSofaPlan(t, hChild.ctx, hChild.blobStore, hChild.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	_, err = hChild.runClient.StartRun(hChild.ctx, &run.StartRunReq{
		RunID:       hChild.runID,
		PlanBlobKey: metaChild.Key,
		PlanSHA256:  metaChild.SHA256,
		Lineage: &run.DivergeLineage{
			ParentRunID:      "run-1",
			DivergedFromNode: "worker.impl",
			BaseMode:         "work_head",
		},
		SeededNodes: map[string]run.SeededNodeSpec{
			"worker.plan": {
				Status:      run.StatusSucceeded,
				BasedSource: "main",
				BaseSHA:     shaBase,
				RepoURL:     divergeRepoURL,
				// Child-owned ref that serves the parent's commit: never the parent's own branch.
				WorkBranch: childPlanBranch,
				CommitSHA:  shaW1,
				Artifacts: []artifact.PublishedArtifact{{
					ID:      "art-plan-1",
					Name:    "plan",
					Type:    "file",
					RelPath: "plan.json",
					BlobKey: childArtifactKey,
				}},
				ReusedFrom: &run.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
			},
		},
		SeededArtifacts: map[string]artifact.PublishedArtifact{
			"art-plan-1": {ID: "art-plan-1", Name: "plan", Type: "file", RelPath: "plan.json", BlobKey: childArtifactKey},
		},
		SeededLedgerEntries: []git.BranchEntry{
			{RepoURL: divergeRepoURL, Branch: childPlanBranch, BaseSHA: shaBase, Kind: git.KindWorkBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
			{RepoURL: divergeRepoURL, Branch: childAnchor, BaseSHA: shaW1, Kind: git.KindBaseBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
		},
		PinnedNodeBases: map[string]run.PinnedBaseSpec{
			"worker.impl": {RepoURL: divergeRepoURL, BasedSource: childPlanBranch, BaseSHA: shaW1},
		},
	})
	require.NoError(t, err)

	implRec := hChild.nodeCtrl.snapshot(hChild.runID, "worker.impl")
	require.Equal(t, 1, implRec.startCalls, "the diverged start node must dispatch from its pinned base")
	require.NotNil(t, implRec.lastReq)
	require.Equal(t, shaW1, implRec.lastReq.BaseSHA)
	assert.NotContains(t, implRec.lastReq.BasedSource, "/run-1/",
		"the diverged node must dispatch from a child-owned ref")

	// The child opens its own workspace from the pinned pair before the parent disappears.
	implWS := filepath.Join(t.TempDir(), "impl-ws")
	require.NoError(t, hChild.gitAdapter.PrepareWorkspace(hChild.ctx, divergeRepoURL,
		git.BaseBranchName(hChild.runID, "worker.impl"), shaW1, implWS, git.AuthConfig{}))

	deleteResp, err := hParent.runActor.DeleteRun(hParent.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	require.True(t, deleteResp.Deleted, deleteResp.ErrorMessage)

	deleted := map[string]bool{}
	for _, target := range hChild.gitAdapter.deleted() {
		deleted[target.Branch] = true
	}
	for _, branch := range []string{parentPlanBranch, parentAnchor, parentCkpt} {
		assert.True(t, deleted[branch], "DeleteRun must clean %s", branch)
	}
	_, _, getErr := hParent.blobStore.Get(hParent.ctx, parentArtifactKey, "")
	require.Error(t, getErr, "DeleteRun must wipe the parent's artifact objects")

	// The child's own refs must still exist and still serve the pinned commit.
	for _, ref := range []string{childPlanBranch, childAnchor, git.BaseBranchName(hChild.runID, "worker.impl")} {
		sha, ok := hChild.gitAdapter.knownBranch(divergeRepoURL, ref)
		require.True(t, ok, "the child's ref %s must survive the parent deletion", ref)
		assert.Equal(t, shaW1, sha, "the child's ref %s must still serve the pinned commit", ref)
	}
	for _, ref := range []string{parentPlanBranch, parentAnchor} {
		_, ok := hChild.gitAdapter.knownBranch(divergeRepoURL, ref)
		assert.False(t, ok, "the deleted parent ref %s must be gone from the shared remote", ref)
	}

	// The child can still open its pinned workspace and read the reused artifact after the parent
	// Run and all of its objects are gone.
	retryWS := filepath.Join(t.TempDir(), "impl-retry-ws")
	require.NoError(t, hChild.gitAdapter.PrepareWorkspace(hChild.ctx, divergeRepoURL,
		git.BaseBranchName(hChild.runID, "worker.impl"), shaW1, retryWS, git.AuthConfig{}))
	rc, _, err := hChild.blobStore.Get(hChild.ctx, childArtifactKey, "")
	require.NoError(t, err, "the child's own artifact copy must survive the parent deletion")
	body, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, "parent-plan-bytes", string(body))

	implBranch := git.WorkBranchName("run-2", "worker.impl")
	hChild.completeNode(t, "worker.impl", implBranch, shaW2, nil)
	deliverMergeSuccess(t, hChild, "worker.impl", 1, implBranch, shaW2)
	st, err := hChild.runClient.GetRunState(hChild.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusSucceeded, st.Status,
		"the diverged run must finish on its own anchors after the parent Run is deleted")
	for _, ref := range hChild.gitAdapter.resolved() {
		assert.NotContains(t, ref, "/run-1/", "a diverged run must never resolve the deleted parent's branches: %s", ref)
	}
	for _, anchor := range hChild.gitAdapter.anchored()[parentAnchorCount:] {
		assert.NotContains(t, anchor, "/run-1/", "the child must only publish its own anchors: %s", anchor)
	}
}

// startRunSeedReq builds the seeded diverged-fork StartRun request used by the initialization
// recovery tests.
func startRunSeedReq(t *testing.T, h *runHarness, meta blob.ObjectMeta) *run.StartRunReq {
	t.Helper()
	return &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		Lineage: &run.DivergeLineage{
			ParentRunID:      "run-1",
			DivergedFromNode: "worker.impl",
			BaseMode:         "work_head",
		},
		SeededNodes: map[string]run.SeededNodeSpec{
			"worker.plan": {
				Status:      run.StatusSucceeded,
				BasedSource: "main",
				BaseSHA:     shaBase,
				RepoURL:     divergeRepoURL,
				WorkBranch:  git.WorkBranchName(h.runID, "worker.plan"),
				CommitSHA:   shaW1,
				ReusedFrom:  &run.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
			},
		},
		SeededLedgerEntries: []git.BranchEntry{
			{RepoURL: divergeRepoURL, Branch: git.WorkBranchName(h.runID, "worker.plan"), BaseSHA: shaBase, Kind: git.KindWorkBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
		},
		PinnedNodeBases: map[string]run.PinnedBaseSpec{
			"worker.impl": {
				RepoURL:     divergeRepoURL,
				BasedSource: git.WorkBranchName(h.runID, "worker.plan"),
				BaseSHA:     shaW1,
			},
		},
	}
}

// TestRunActor_StartRunRejectsSeededLedgerEntryFromParentRun covers a child that tries to adopt a
// ref owned by its parent Run: the entry would hand the child the authority to delete the parent's
// branch during its own cleanup, so seeding must reject it.
func TestRunActor_StartRunRejectsSeededLedgerEntryFromParentRun(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	req := startRunSeedReq(t, h, meta)
	req.SeededLedgerEntries = []git.BranchEntry{
		{
			RepoURL:    divergeRepoURL,
			Branch:     git.WorkBranchName("run-1", "worker.plan"),
			BaseSHA:    shaBase,
			Kind:       git.KindWorkBranch,
			OwnerNode:  "worker.plan",
			Epoch:      1,
			Registered: true,
		},
	}

	_, err := h.runClient.StartRun(h.ctx, req)
	require.Error(t, err, "a seeded ledger entry owned by the parent Run must be rejected")
	assert.Contains(t, err.Error(), git.WorkBranchName("run-1", "worker.plan"),
		"the error must name the rejected parent-owned ref")
}

// TestRunActor_StartRunSeedRPCFailureIsRecoveredOnRetry covers the blocking half of StartRun: when
// the NodeActor seeding fan-out fails, the Run may not be reported as accepted, and a retry must
// finish the initialization instead of short-circuiting on the persisted RUNNING state.
func TestRunActor_StartRunSeedRPCFailureIsRecoveredOnRetry(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	h.nodeCtrl.seedHook = func(_, _ string, attempt int) (*run.SeedReusedNodeResp, error) {
		if attempt == 1 {
			return nil, errors.New("node actor unavailable")
		}
		return nil, nil
	}

	_, err := h.runClient.StartRun(h.ctx, startRunSeedReq(t, h, meta))
	require.Error(t, err, "a failed seed fan-out must surface, not be swallowed as acceptance")

	state := loadPersistedRunStateMap(t, h.runSM)
	assert.Equal(t, string(run.RunStatusRunning), fmt.Sprint(state["status"]))
	assert.NotEqual(t, true, state["seeds_applied"],
		"the initialization phase must not be latched when the seed fan-out failed")
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.impl").startCalls,
		"nothing may dispatch before every required seed is confirmed")

	// Retry: the existing-Run short circuit must resume the initialization phase.
	resp, err := h.runClient.StartRun(h.ctx, startRunSeedReq(t, h, meta))
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)
	assert.Equal(t, 2, h.nodeCtrl.seedAttemptCount(h.runID, "worker.plan"),
		"the retry must re-issue the seed RPC instead of assuming it landed")
	assert.True(t, loadPersistedRunStateMap(t, h.runSM)["seeds_applied"] == true)
	require.Len(t, h.nodeCtrl.snapshot(h.runID, "worker.plan").seedCalls, 1)
	assert.Equal(t, 1, h.nodeCtrl.snapshot(h.runID, "worker.impl").startCalls,
		"acceptance is only reported once seeding completed and the diverged node dispatched")
}

// TestRunActor_StartRunSeedRefusalBlocksAcceptanceUntilConfirmed covers a NodeActor that answers
// with Accepted=false, Seeded=false and AlreadySeeded=false: a refusal with a nil error is still a
// failed initialization.
func TestRunActor_StartRunSeedRefusalBlocksAcceptanceUntilConfirmed(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	h.nodeCtrl.seedHook = func(_, _ string, attempt int) (*run.SeedReusedNodeResp, error) {
		if attempt == 1 {
			return &run.SeedReusedNodeResp{Epoch: 1, Status: run.StatusPending}, nil
		}
		return nil, nil
	}

	_, err := h.runClient.StartRun(h.ctx, startRunSeedReq(t, h, meta))
	require.Error(t, err, "an unconfirmed seed must not be accepted")

	resp, err := h.runClient.StartRun(h.ctx, startRunSeedReq(t, h, meta))
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)
	assert.True(t, loadPersistedRunStateMap(t, h.runSM)["seeds_applied"] == true)
}

// TestRunActor_StartRunSeedRefusalAtAdvancedEpochIsObsolete proves a late seed that arrives after
// the node advanced past its initialization epoch is dropped instead of failing the Run.
func TestRunActor_StartRunSeedRefusalAtAdvancedEpochIsObsolete(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	h.nodeCtrl.seedHook = func(_, _ string, _ int) (*run.SeedReusedNodeResp, error) {
		return &run.SeedReusedNodeResp{Epoch: 4, Status: run.StatusPending}, nil
	}

	resp, err := h.runClient.StartRun(h.ctx, startRunSeedReq(t, h, meta))
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)
	assert.True(t, loadPersistedRunStateMap(t, h.runSM)["seeds_applied"] == true)
}

// TestRunActor_PinnedMergeKeepsRefDifferentFromPlanUpstream covers a diverged Run that starts at a
// merge node whose pinned ref is not the plan upstream: the pinned (ref, SHA) pair must survive
// reconcile as a pair.
func TestRunActor_PinnedMergeKeepsRefDifferentFromPlanUpstream(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	// The parent's work branch is the commit the diverged Run starts from; the plan upstream of
	// merge.integrate is worker.plan, i.e. a *different* ref.
	pinnedRef := git.WorkBranchName("run-2", "worker.plan")
	h.gitAdapter.setBranchSHA(divergeRepoURL, pinnedRef, shaW1)

	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		Lineage: &run.DivergeLineage{
			ParentRunID:      "run-1",
			DivergedFromNode: "merge.integrate",
			BaseMode:         "work_head",
		},
		SeededNodes: map[string]run.SeededNodeSpec{
			"worker.plan": {
				Status:      run.StatusSucceeded,
				BasedSource: "main",
				BaseSHA:     shaBase,
				RepoURL:     divergeRepoURL,
				WorkBranch:  pinnedRef,
				CommitSHA:   shaW1,
				ReusedFrom:  &run.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
			},
		},
		PinnedNodeBases: map[string]run.PinnedBaseSpec{
			"merge.integrate": {RepoURL: divergeRepoURL, BasedSource: pinnedRef, BaseSHA: shaW1},
		},
	})
	require.NoError(t, err)

	persisted := loadPersistedRunStateMap(t, h.runSM)
	mergeRec := persistedNodeRecord(t, persisted, "merge.integrate")
	assert.Equal(t, pinnedRef, mergeRec["based_source"],
		"the pinned ref must not be normalized to the plan upstream")
	assert.Equal(t, shaW1, mergeRec["base_sha"], "the pinned SHA must be kept")
}

// TestRunActor_PinnedDynamicChildKeepsAggregateMetadata covers a diverged dynamic start instance
// that is pinned (not reused): it must be created with its aggregate metadata, complete, and stay
// re-runnable.
func TestRunActor_PinnedDynamicChildKeepsAggregateMetadata(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

dynamic_worker "tasks" {
  workers = [
    for item_key in toset(["a", "b"]) : {
      name          = item_key
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Do ${item_key}"
    }
  ]
}

merge "integrate" {
  upstream = source.project
  sources  = dynamic_worker.tasks
}
`,
	})
	pinnedRef := git.WorkBranchName("run-2", "dynamic_worker.tasks[a]")
	h.gitAdapter.setBranchSHA(divergeRepoURL, pinnedRef, shaW1)

	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		Lineage: &run.DivergeLineage{
			ParentRunID:      "run-1",
			DivergedFromNode: "dynamic_worker.tasks[a]",
			BaseMode:         "work_head",
		},
		PinnedNodeBases: map[string]run.PinnedBaseSpec{
			"dynamic_worker.tasks[a]": {RepoURL: divergeRepoURL, BasedSource: pinnedRef, BaseSHA: shaW1},
		},
	})
	require.NoError(t, err)

	persisted := loadPersistedRunStateMap(t, h.runSM)
	instance := persistedNodeRecord(t, persisted, "dynamic_worker.tasks[a]")
	assert.Equal(t, "dynamic_worker.tasks", instance["parent_dynamic_addr"],
		"a pinned dynamic instance must stay attached to its aggregate")
	assert.Equal(t, "a", instance["dynamic_key"])
	assert.Equal(t, []any{"dynamic_worker.tasks"}, instance["depends_on"])

	inst := h.nodeCtrl.snapshot(h.runID, "dynamic_worker.tasks[a]")
	require.Equal(t, 1, inst.startCalls, "the pinned instance must dispatch immediately")
	require.NotNil(t, inst.lastReq)
	assert.Equal(t, shaW1, inst.lastReq.BaseSHA)

	branchA := git.WorkBranchName(h.runID, "dynamic_worker.tasks[a]")
	h.completeNode(t, "dynamic_worker.tasks[a]", branchA, shaW1, nil)
	branchB := git.WorkBranchName(h.runID, "dynamic_worker.tasks[b]")
	h.completeNode(t, "dynamic_worker.tasks[b]", branchB, shaW2, nil)

	persisted = loadPersistedRunStateMap(t, h.runSM)
	parentRec := persistedNodeRecord(t, persisted, "dynamic_worker.tasks")
	assert.Equal(t, string(run.StatusSucceeded), parentRec["status"],
		"the aggregate must converge once every instance succeeded")

	rerunResp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
		NodeAddr: "dynamic_worker.tasks[a]",
		Reason:   "test rerun of a pinned instance",
	})
	require.NoError(t, err)
	require.True(t, rerunResp.Accepted, rerunResp.ErrorMessage)
	inst = h.nodeCtrl.snapshot(h.runID, "dynamic_worker.tasks[a]")
	require.Len(t, inst.resetCalls, 1, "the pinned instance must be rerunnable")
}

// divergePipelinePlanWithTokenRef is divergePipelinePlan with an authenticated source, so a run
// carries a configured credential key (not a literal secret) into its Git operations.
func divergePipelinePlanWithTokenRef() string {
	return strings.Replace(divergePipelinePlan(),
		`  branch = "main"
}`,
		`  branch    = "main"
  token_ref = "SOFA_ANCHOR_TOKEN"
}`, 1)
}

// TestRunActor_BaseAnchorUsesResolvedCredentials covers the credential half of the anchor boundary:
// the source declares a credential *key*, and only the run-scoped config resolution can turn it into
// the value the Git CLI needs. Publishing the mandatory base anchor with the raw key would resolve
// the source correctly and then fail the push that gates dispatch.
func TestRunActor_BaseAnchorUsesResolvedCredentials(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")
	const tokenKey = "SOFA_ANCHOR_TOKEN"
	const resolvedToken = "resolved-anchor-secret"
	// Only the resolver knows the value: the key itself is never exported as a process variable, so
	// an unresolved AuthConfig would hand "SOFA_ANCHOR_TOKEN" to the Git CLI as the token.
	h.cfgMgr.values[tokenKey] = resolvedToken

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlanWithTokenRef(),
	})
	reusedBranch := git.WorkBranchName(h.runID, "worker.plan")
	req := startRunSeedReq(t, h, meta)
	req.SeededNodes = map[string]run.SeededNodeSpec{
		"worker.plan": {
			Status:      run.StatusSucceeded,
			BasedSource: "main",
			BaseSHA:     shaBase,
			RepoURL:     divergeRepoURL,
			WorkBranch:  reusedBranch,
			CommitSHA:   shaW1,
			ReusedFrom:  &run.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
		},
	}
	req.PinnedNodeBases = map[string]run.PinnedBaseSpec{
		"worker.impl": {RepoURL: divergeRepoURL, BasedSource: reusedBranch, BaseSHA: shaW1},
	}

	startResp, err := h.runClient.StartRun(h.ctx, req)
	require.NoError(t, err)
	require.True(t, startResp.Accepted, startResp.ErrorMessage)

	creds := h.gitAdapter.anchorCredentials()
	require.NotEmpty(t, creds, "the pinned node's baseline anchor must be published before dispatch")
	var seen []string
	for _, cred := range creds {
		if cred.TokenRef == nil {
			continue
		}
		seen = append(seen, *cred.TokenRef)
		assert.NotEqual(t, tokenKey, *cred.TokenRef,
			"the anchor must never receive the raw credential key as if it were the secret")
		assert.Equal(t, resolvedToken, *cred.TokenRef,
			"the anchor must publish with the run-scoped resolved credential")
	}
	assert.NotEmpty(t, seen, "the anchor publication must carry a resolved token")
}

// TestRunActor_PinnedMergeRerunRebaselinesCoherently covers a pinned merge start node whose upstream
// is rerun. A cascade reset is a deliberate re-baseline of that merge, so the pin latch must be
// released with the pair it latched: otherwise the next reconcile writes a plan-derived BaseSHA
// while the pinned BasedSource is already gone, leaving a torn (ref, SHA) baseline in state.
func TestRunActor_PinnedMergeRerunRebaselinesCoherently(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	// The pinned ref differs from the plan upstream of merge.integrate (source.project -> main).
	pinnedRef := git.WorkBranchName("run-2", "worker.plan")
	h.gitAdapter.setBranchSHA(divergeRepoURL, pinnedRef, shaW1)

	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		Lineage: &run.DivergeLineage{
			ParentRunID:      "run-1",
			DivergedFromNode: "merge.integrate",
			BaseMode:         "work_head",
		},
		SeededNodes: map[string]run.SeededNodeSpec{
			"worker.plan": {
				Status:      run.StatusSucceeded,
				BasedSource: "main",
				BaseSHA:     shaBase,
				RepoURL:     divergeRepoURL,
				WorkBranch:  pinnedRef,
				CommitSHA:   shaW1,
				ReusedFrom:  &run.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
			},
		},
		PinnedNodeBases: map[string]run.PinnedBaseSpec{
			"merge.integrate": {RepoURL: divergeRepoURL, BasedSource: pinnedRef, BaseSHA: shaW1},
		},
	})
	require.NoError(t, err)

	persisted := loadPersistedRunStateMap(t, h.runSM)
	mergeRec := persistedNodeRecord(t, persisted, "merge.integrate")
	assert.Equal(t, true, mergeRec["base_pair_pinned"], "a pinned merge must latch its baseline")
	assert.Equal(t, pinnedRef, mergeRec["based_source"])
	assert.Equal(t, shaW1, mergeRec["base_sha"])

	// Rerunning the pinned merge's upstream cascades a re-baseline into the merge.
	rerunResp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
		NodeAddr: "merge.integrate",
		Reason:   "test cascade into a pinned merge",
	})
	require.NoError(t, err)
	require.True(t, rerunResp.Accepted, rerunResp.ErrorMessage)

	persisted = loadPersistedRunStateMap(t, h.runSM)
	mergeRec = persistedNodeRecord(t, persisted, "merge.integrate")
	assert.NotEqual(t, true, mergeRec["base_pair_pinned"],
		"a cascade reset re-baselines the merge, so the pin latch must be released with the pair")
	basedSource, _ := mergeRec["based_source"].(string)
	baseSHA, _ := mergeRec["base_sha"].(string)
	require.NotEmpty(t, baseSHA, "the re-baselined merge must pin a base SHA again")
	require.NotEmpty(t, basedSource,
		"the re-baselined merge must keep the ref that serves its base SHA (not a torn baseline)")
	assert.Equal(t, "main", basedSource, "the re-baseline must use the plan upstream ref")
	assert.Equal(t, shaBase, baseSHA)
	// The dispatch anchor must be re-derived for the new pair rather than left pointing at the
	// pinned commit from the previous baseline.
	assert.Equal(t, git.BaseBranchName("run-2", "merge.integrate"), mergeRec["base_anchor_ref"])
	assert.Equal(t, shaBase, mergeRec["base_anchor_sha"])
}

// serializedAnchorPlan is a single-slice rolling chain over a mutable external source.
const serializedAnchorPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

serialized_worker "chain" {
  upstream = source.project

  workers = [
    {
      name          = "slice-0"
      model         = "gpt-5"
      system_prompt = "Slice 0"
    },
  ]
}
`

// TestRunActor_SerializedSliceZeroAnchorsRollingBaseline covers QC-001 on the serialized slice
// path: slice zero always carries a non-nil locked baseline (the pinned upstream triple), which
// used to skip the anchor boundary entirely, so its clone ref stayed the rewritable source ref.
func TestRunActor_SerializedSliceZeroAnchorsRollingBaseline(t *testing.T) {
	t.Parallel()
	const runID = "run-ser-anchor-zero"
	h := newRunHarness(t, runID)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": serializedAnchorPlan,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	sliceAddr := "serialized_worker.chain[slice-0]"
	req := h.nodeCtrl.snapshot(runID, sliceAddr).lastReq
	require.NotNil(t, req, "slice zero must be dispatched from its pinned upstream")
	anchorRef := git.BaseBranchName(runID, sliceAddr)
	assert.Equal(t, anchorRef, req.BaseAnchorRef,
		"a serialized slice must clone from its own base anchor, not the rewritable source ref")
	assert.NotEqual(t, "main", req.BaseAnchorRef)
	assert.Contains(t, h.gitAdapter.anchored(), divergeRepoURL+"\x00"+anchorRef+"\x00"+shaBase,
		"the slice baseline must be published before the slice is dispatched")
}

// TestRunActor_ZeroCandidateMergeAnchorsPinnedBase covers QC-001 on the zero-candidate merge path:
// the merge returns before any candidate is streamed, which used to skip the anchor boundary, so
// the base it publishes as its own output was never anchored.
func TestRunActor_ZeroCandidateMergeAnchorsPinnedBase(t *testing.T) {
	t.Parallel()
	const runID = "run-zerocand-anchor"
	h := newRunHarness(t, runID)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

dynamic_worker "checks" {
  workers = [
    for item_key in toset([]) : {
      name          = item_key
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Run ${item_key}"
    }
  ]
}

merge "integrate" {
  upstream = source.project
  sources  = dynamic_worker.checks
}
`,
	})
	resp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusSucceeded, resp.Status)

	anchorRef := git.BaseBranchName(runID, "merge.integrate")
	assert.Contains(t, h.gitAdapter.anchored(), divergeRepoURL+"\x00"+anchorRef+"\x00"+shaBase,
		"a zero-candidate merge must anchor the base it publishes as its own output")
}

// TestRunActor_ReconcileRefusesToPlanBeforeSeeding completes covers QC-003: a Run whose RUNNING
// snapshot is persisted but whose seed fan-out never finished must not be planned or dispatched by
// an independent Reconcile, and that same Reconcile must be able to finish the initialization so
// the Run recovers without an external StartRun retry.
func TestRunActor_ReconcileRefusesToPlanBeforeSeeding(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	h.gitAdapter.setBranchSHA(divergeRepoURL, git.WorkBranchName("run-2", "worker.plan"), shaW1)

	failing := true
	h.nodeCtrl.seedHook = func(_, _ string, _ int) (*run.SeedReusedNodeResp, error) {
		if failing {
			return nil, errors.New("node actor unavailable")
		}
		return nil, nil
	}

	_, err := h.runClient.StartRun(h.ctx, startRunSeedReq(t, h, meta))
	require.Error(t, err, "a failed seed fan-out must surface")
	assert.NotEqual(t, true, loadPersistedRunStateMap(t, h.runSM)["seeds_applied"],
		"a failed fan-out must not latch the seeding phase")

	// A timer-driven reconciliation reads exactly that snapshot. It must neither plan nor dispatch
	// while the seeding phase is unfinished.
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.Error(t, err, "a reconcile that cannot finish seeding must not proceed")
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, "worker.impl").startCalls,
		"no node may be dispatched before the seeding phase latches")
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, "worker.plan").startCalls,
		"a seeded upstream must never be executed")

	// The same reconciliation recovers the Run once the NodeActors are reachable again: no external
	// StartRun retry is involved.
	failing = false
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)
	assert.Equal(t, true, loadPersistedRunStateMap(t, h.runSM)["seeds_applied"],
		"the gated reconcile must finish and latch the seeding phase")
	require.Equal(t, 1, h.nodeCtrl.snapshot(h.runID, "worker.impl").startCalls,
		"the pinned node must dispatch from its pinned base once seeding is complete")
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, "worker.plan").startCalls,
		"the reused upstream must stay skipped")
}

// pinnedRepinFixture reproduces the crash window QC-015 describes: a pinned merge is anchored at
// shaW1, then a cascade re-baseline moves it to shaBase with an authorised lease. The re-pin
// publication is held open inside Git, so the persisted state is exactly what a crashed actor would
// leave behind - the new SHA plus the authorised prior tip saved, the remote still on the old tip,
// and no push attempted.
type pinnedRepinFixture struct {
	h         *runHarness
	original  *fakeGitAdapter
	anchorRef string
	release   func()
}

func newPinnedRepinFixture(t *testing.T) *pinnedRepinFixture {
	t.Helper()
	h := newRunHarness(t, "run-2")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	pinnedRef := git.WorkBranchName("run-2", "worker.plan")
	h.gitAdapter.setBranchSHA(divergeRepoURL, pinnedRef, shaW1)

	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		Lineage: &run.DivergeLineage{
			ParentRunID:      "run-1",
			DivergedFromNode: "merge.integrate",
			BaseMode:         "work_head",
		},
		SeededNodes: map[string]run.SeededNodeSpec{
			"worker.plan": {
				Status:      run.StatusSucceeded,
				BasedSource: "main",
				BaseSHA:     shaBase,
				RepoURL:     divergeRepoURL,
				WorkBranch:  pinnedRef,
				CommitSHA:   shaW1,
				ReusedFrom:  &run.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
			},
		},
		PinnedNodeBases: map[string]run.PinnedBaseSpec{
			"merge.integrate": {RepoURL: divergeRepoURL, BasedSource: pinnedRef, BaseSHA: shaW1},
		},
	})
	require.NoError(t, err)

	anchorRef := git.BaseBranchName("run-2", "merge.integrate")
	tip, ok := h.gitAdapter.knownBranch(divergeRepoURL, anchorRef)
	require.True(t, ok, "the first pin must publish the base anchor")
	require.Equal(t, shaW1, tip)

	hold := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(hold) }) }
	// Only the re-pin (target commit shaBase) is held; the first pin above already went through.
	h.gitAdapter.anchorHold = func(commitSHA, _ string) (chan struct{}, bool) {
		if commitSHA == shaBase {
			return hold, true
		}
		return nil, false
	}

	actor := h.runActor
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = actor.RerunNode(h.ctx, &run.RerunNodeReq{
			NodeAddr: "merge.integrate",
			Reason:   "test re-pin crash window",
		})
	}()

	require.Eventually(t, func() bool {
		rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")
		return rec["base_anchor_sha"] == shaBase && rec["base_anchor_expected_old_sha"] == shaW1
	}, 10*time.Second, 5*time.Millisecond,
		"the pending re-pin must be persisted together with the authorised prior tip")

	f := &pinnedRepinFixture{h: h, original: h.gitAdapter, anchorRef: anchorRef, release: release}
	t.Cleanup(func() {
		release()
		<-done
	})
	return f
}

// TestRunActor_ReplayedBaseAnchorRepinKeepsItsLease covers the recovery half of the anchor re-pin:
// when the actor dies between persisting a divergent re-pin and pushing it, the restarted actor must
// replay the push with the authorisation captured before the crash. A rebuild that lost the prior
// tip would send a create-only publication to a ref that already exists and the Run would be marked
// FAILED instead of moving the anchor.
func TestRunActor_ReplayedBaseAnchorRepinKeepsItsLease(t *testing.T) {
	f := newPinnedRepinFixture(t)
	rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, f.h.runSM), "merge.integrate")
	require.NotContains(t, rec, "base_anchor_published",
		"the crash window is exactly 'persisted but not published'")

	restarted := f.original.restartRemote()
	f.h.rebindGitAdapter(t, restarted)
	// The remote still serves the OLD tip, which is what the persisted lease must match.
	tip, ok := restarted.knownBranch(divergeRepoURL, f.anchorRef)
	require.True(t, ok)
	require.Equal(t, shaW1, tip)

	_, err := f.h.runActor.Reconcile(f.h.ctx, &run.ReconcileReq{Reason: "restart-replay"})
	require.NoError(t, err, "the replay must reuse the persisted lease instead of failing the Run")

	moved, ok := restarted.knownBranch(divergeRepoURL, f.anchorRef)
	require.True(t, ok)
	assert.Equal(t, shaBase, moved, "the replayed publication must move the anchor to the new base")
	leases := restarted.anchorLeases()
	require.NotEmpty(t, leases)
	assert.Equal(t, shaW1, leases[len(leases)-1], "the replay must use the authorised prior tip as its lease")

	persisted := loadPersistedRunStateMap(t, f.h.runSM)
	rec = persistedNodeRecord(t, persisted, "merge.integrate")
	assert.Equal(t, true, rec["base_anchor_published"], "the confirmed replay must latch publication")
	assert.NotContains(t, rec, "base_anchor_expected_old_sha",
		"the lease must be consumed once the push is confirmed")
}

// TestRunActor_ReplayedBaseAnchorRepinRejectsStaleLease is the other half of the replay: if the
// remote moved to a tip the ledger never authorised, the recovered actor must refuse the publication
// rather than clobber the unexpected move.
func TestRunActor_ReplayedBaseAnchorRepinRejectsStaleLease(t *testing.T) {
	f := newPinnedRepinFixture(t)

	restarted := f.original.restartRemote()
	// An out-of-band move the ledger never approved.
	restarted.setBranchSHA(divergeRepoURL, f.anchorRef, shaW3)
	f.h.rebindGitAdapter(t, restarted)

	resp, err := f.h.runActor.Reconcile(f.h.ctx, &run.ReconcileReq{Reason: "restart-replay"})
	require.NoError(t, err)
	require.NotEmpty(t, resp.ErrorMessage, "a stale lease must not be honoured")

	moved, ok := restarted.knownBranch(divergeRepoURL, f.anchorRef)
	require.True(t, ok)
	assert.Equal(t, shaW3, moved, "the unrecorded move must not be clobbered")
	assert.Equal(t, string(run.RunStatusFailed), loadPersistedRunStateMap(t, f.h.runSM)["status"],
		"an unprovable re-pin must fail the Run instead of dispatching from an unanchored base")
}

// pinnedForkRepo is a second, distinct remote: the diverging caller declares it as the repository
// that actually serves the pinned baseline, which is exactly the case a plan-derived repository
// lookup cannot reproduce.
const pinnedForkRepo = "https://gitlab.example.com/parent/sofa-fork.git"

// TestRunActor_PinnedWorkerBaseKeepsDeclaredRepository covers the repository member of the pinned
// `(RepoURL, BasedSource, BaseSHA)` unit for a worker baseline. The pinned commit only exists on the
// declared fork, so re-deriving the repository from the plan would fetch and anchor it from a remote
// that cannot serve it.
func TestRunActor_PinnedWorkerBaseKeepsDeclaredRepository(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	pinnedRef := git.WorkBranchName(h.runID, "worker.plan")
	h.gitAdapter.setBranchSHA(pinnedForkRepo, pinnedRef, shaW1)

	req := startRunSeedReq(t, h, meta)
	req.PinnedNodeBases = map[string]run.PinnedBaseSpec{
		"worker.impl": {RepoURL: pinnedForkRepo, BasedSource: pinnedRef, BaseSHA: shaW1},
	}
	_, err := h.runClient.StartRun(h.ctx, req)
	require.NoError(t, err)

	impl := h.nodeCtrl.snapshot(h.runID, "worker.impl")
	require.Equal(t, 1, impl.startCalls, "the pinned worker must dispatch from its declared base")
	require.NotNil(t, impl.lastReq)
	assert.Equal(t, pinnedForkRepo, impl.lastReq.RepoURL,
		"the pinned base must be fetched from the repository that declares it")
	assert.Equal(t, shaW1, impl.lastReq.BaseSHA)
	assert.Equal(t, git.BaseBranchName(h.runID, "worker.impl"), impl.lastReq.BaseAnchorRef)

	assert.Contains(t, h.gitAdapter.anchored(),
		pinnedForkRepo+"\x00"+git.BaseBranchName(h.runID, "worker.impl")+"\x00"+shaW1,
		"the anchor must be published to the pinned repository")

	rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "worker.impl")
	assert.Equal(t, pinnedForkRepo, rec["repo_url"],
		"the pinned repository must be persisted alongside the pinned ref and SHA")
	assert.Equal(t, pinnedRef, rec["based_source"])
	assert.Equal(t, shaW1, rec["base_sha"])
}

// TestRunActor_PinnedMergeBaseKeepsDeclaredRepository is the merge half of the same invariant.
func TestRunActor_PinnedMergeBaseKeepsDeclaredRepository(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	pinnedRef := git.WorkBranchName(h.runID, "worker.plan")
	h.gitAdapter.setBranchSHA(pinnedForkRepo, pinnedRef, shaW1)

	req := startRunSeedReq(t, h, meta)
	req.Lineage.DivergedFromNode = "merge.integrate"
	req.PinnedNodeBases = map[string]run.PinnedBaseSpec{
		"merge.integrate": {RepoURL: pinnedForkRepo, BasedSource: pinnedRef, BaseSHA: shaW1},
	}
	_, err := h.runClient.StartRun(h.ctx, req)
	require.NoError(t, err)

	rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")
	assert.Equal(t, pinnedForkRepo, rec["repo_url"],
		"a pinned merge baseline must keep its declared repository")
	assert.Equal(t, pinnedRef, rec["based_source"])
	assert.Equal(t, shaW1, rec["base_sha"])
	assert.Contains(t, h.gitAdapter.anchored(),
		pinnedForkRepo+"\x00"+git.BaseBranchName(h.runID, "merge.integrate")+"\x00"+shaW1,
		"the merge anchor must be published to the pinned repository")

	// The merge is enqueued against the repository that serves its baseline.
	h.completeNode(t, "worker.impl", git.WorkBranchName(h.runID, "worker.impl"), shaW2, nil)
	enqueued := h.mergeCtrl.enqueuedSnapshots()
	require.NotEmpty(t, enqueued)
	assert.Equal(t, pinnedForkRepo, enqueued[len(enqueued)-1].RepoURL,
		"the merge candidate must target the pinned repository")
	assert.Equal(t, shaW1, enqueued[len(enqueued)-1].BaseSHA)
}

// TestRunActor_CascadeResetReleasesPinnedRepository asserts the release half: an intentional
// re-baseline must drop the whole pinned unit, so the next dispatch derives the repository from the
// plan again instead of pinning a stale fork forever.
func TestRunActor_CascadeResetReleasesPinnedRepository(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	pinnedRef := git.WorkBranchName(h.runID, "worker.plan")
	h.gitAdapter.setBranchSHA(pinnedForkRepo, pinnedRef, shaW1)

	req := startRunSeedReq(t, h, meta)
	req.PinnedNodeBases = map[string]run.PinnedBaseSpec{
		"worker.impl": {RepoURL: pinnedForkRepo, BasedSource: pinnedRef, BaseSHA: shaW1},
	}
	_, err := h.runClient.StartRun(h.ctx, req)
	require.NoError(t, err)
	require.Equal(t, pinnedForkRepo,
		persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "worker.impl")["repo_url"])

	// Rerunning the seeded upstream cascades a reset into the pinned downstream worker.
	resp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
		NodeAddr: "worker.plan",
		Reason:   "test cascade release of a pinned repository",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "worker.impl")
	assert.NotEqual(t, pinnedForkRepo, rec["repo_url"],
		"a cascade reset must release the pinned repository with the ref and SHA")

	// Re-publishing the upstream re-baselines the worker from the plan repository again.
	h.completeNode(t, "worker.plan", git.WorkBranchName(h.runID, "worker.plan"), shaW2, nil)
	rec = persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "worker.impl")
	assert.Equal(t, divergeRepoURL, rec["repo_url"],
		"a released baseline must be re-derived from the plan source repository")
	assert.Equal(t, shaW2, rec["base_sha"])
}

// nodeOverridePlan declares two harnesses with distinct credential references so a node override
// that switches `harness` provably changes the credential set the worker must receive.
func nodeOverridePlan() string {
	return `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {
  env_refs = {
    COPILOT_TOKEN = "COPILOT_TOKEN"
  }
}

harness "alt" {
  env_refs = {
    ALT_HARNESS_TOKEN = "ALT_HARNESS_TOKEN"
  }
}

worker "plan" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.copilot
  model         = "gpt-5"
  system_prompt = "Plan"
}

worker "impl" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.copilot
  model         = "gpt-5"
  system_prompt = "Implement"
}
`
}

// TestRunActor_NodeOverridesApplyAtDispatchAndSurviveReload proves a persisted NodeOverrides entry
// becomes the effective worker config for its dispatch, that the credential set is recomputed from
// that effective config instead of the immutable plan, and that the audit trail (overlay + merged
// source) survives a cold actor activation.
func TestRunActor_NodeOverridesApplyAtDispatchAndSurviveReload(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-3")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": nodeOverridePlan(),
	})

	overlay := "model   = \"gpt-4.1\"\nharness = harness.alt\n"
	startResp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		NodeOverrides: map[string]run.PersistedNodeOverride{
			"worker.impl": {OverlayHCL: overlay, Mode: diverge.OverrideModeMerge},
		},
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted, startResp.ErrorMessage)

	// worker.impl is gated on its upstream, so it can only dispatch once worker.plan succeeds.
	planRecBefore := h.nodeCtrl.snapshot(h.runID, "worker.plan")
	require.Equal(t, 1, planRecBefore.startCalls, "the upstream must dispatch first")
	require.NotNil(t, planRecBefore.lastReq)
	assert.Equal(t, "gpt-5", decodeWorkerPlan(t, planRecBefore.lastReq.Worker).Model, "an unrelated node must keep the plan model")
	assert.NotContains(t, planRecBefore.lastReq.RequiredEnvKeys, "ALT_HARNESS_TOKEN")
	h.completeNode(t, "worker.plan", git.WorkBranchName(h.runID, "worker.plan"), shaW1, nil)

	implRec := h.nodeCtrl.snapshot(h.runID, "worker.impl")
	require.Equal(t, 1, implRec.startCalls, "the overridden node must dispatch")
	require.NotNil(t, implRec.lastReq)
	assert.Equal(t, "gpt-4.1", decodeWorkerPlan(t, implRec.lastReq.Worker).Model, "the override must be the effective model")
	assert.Equal(t, "harness.alt", ctyAddress(t, decodeWorkerPlan(t, implRec.lastReq.Worker).Harness),
		"the override must be the effective harness")
	assert.Contains(t, implRec.lastReq.RequiredEnvKeys, "ALT_HARNESS_TOKEN",
		"a switched harness must pull its credential env refs")
	assert.NotContains(t, implRec.lastReq.RequiredEnvKeys, "COPILOT_TOKEN",
		"the credential set must be recomputed, not unioned with the plan's original harness")
	// st.RunOverrides is injected into the worker container, so a node override must never be
	// smuggled into it: the raw overlay text stays in the audit trail only.
	for key, value := range implRec.lastReq.RunOverrides {
		assert.NotContains(t, value, "gpt-4.1", "node override leaked into run override %q", key)
		assert.NotContains(t, value, "harness.alt", "node override leaked into run override %q", key)
	}

	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	persisted, ok := state.NodeOverrides["worker.impl"]
	require.True(t, ok, "GetRunState must project the persisted node overrides")
	assert.Equal(t, overlay, persisted.OverlayHCL)
	assert.Equal(t, diverge.OverrideModeMerge, persisted.Mode)
	assert.Contains(t, persisted.MergedHCL, "gpt-4.1", "the audited merged source must be persisted")

	h.rebuildColdRunActor(t)
	reloaded, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	roundTripped, ok := reloaded.NodeOverrides["worker.impl"]
	require.True(t, ok, "node overrides must survive a cold actor activation")
	assert.Equal(t, overlay, roundTripped.OverlayHCL)
	assert.Equal(t, persisted.MergedHCL, roundTripped.MergedHCL)
}

// TestRunActor_StartRunRejectsNodeOverrideTargetingReusedNode proves the actor independently
// enforces that a seeded (reused) node can never carry an override, even if the caller asks.
func TestRunActor_StartRunRejectsNodeOverrideTargetingReusedNode(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-2")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})

	reusedBranch := git.WorkBranchName(h.runID, "worker.plan")
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		SeededNodes: map[string]run.SeededNodeSpec{
			"worker.plan": {
				Status:      run.StatusSucceeded,
				BasedSource: "main",
				BaseSHA:     shaBase,
				RepoURL:     divergeRepoURL,
				WorkBranch:  reusedBranch,
				CommitSHA:   shaW1,
				ReusedFrom:  &run.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
			},
		},
		NodeOverrides: map[string]run.PersistedNodeOverride{
			"worker.plan": {OverlayHCL: "model = \"gpt-4.1\"\n", Mode: diverge.OverrideModeMerge},
		},
	})
	require.Error(t, err, "an override for a reused node must be rejected")
	assert.Contains(t, err.Error(), "worker.plan")
	assert.Contains(t, err.Error(), "reused")
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, "worker.plan").seedCalls,
		"a rejected StartRun must not seed anything")
}

// TestRunActor_StartRunRejectsNodeOverrideForUnknownNode proves an override key that is not a
// canonical plan node address is rejected with a clear error.
func TestRunActor_StartRunRejectsNodeOverrideForUnknownNode(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-4")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})

	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		NodeOverrides: map[string]run.PersistedNodeOverride{
			"worker.nope": {OverlayHCL: "model = \"gpt-4.1\"\n", Mode: diverge.OverrideModeMerge},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "worker.nope")
}

// TestRunActor_ResumeRunDispatchesAnsweredWaitingHumanWorker proves that when a WAITING_HUMAN
// worker's decision card was already answered while paused, ResumeRun transitions it back to
// RUNNING via StartOrResume, while leaving a worker with a still-PENDING card in WAITING_HUMAN.
func TestRunActor_ResumeRunDispatchesAnsweredWaitingHumanWorker(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-resume-answered-waiting")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "repo" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "dev" {
  runtime = "podman"
  image   = "golang:1.25"
}
harness "copilot" {}
worker "answered" {
  upstream      = source.repo
  model         = "gpt-5"
  system_prompt = "answered"
}
worker "still_pending" {
  upstream      = source.repo
  model         = "gpt-5"
  system_prompt = "still pending"
}
`,
	})

	startResp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)

	// Both workers park in WAITING_HUMAN with a PENDING decision card.
	h.nodeCtrl.mu.Lock()
	h.nodeCtrl.getOrInit(h.runID, "worker.answered").status = run.StatusWaitingHuman
	h.nodeCtrl.getOrInit(h.runID, "worker.still_pending").status = run.StatusWaitingHuman
	h.nodeCtrl.mu.Unlock()
	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:        h.runID,
		NodeAddr:     "worker.answered",
		Epoch:        1,
		Status:       run.StatusWaitingHuman,
		DecisionCard: &run.DecisionCard{CardID: "card-1", Status: run.DecisionStatusPending},
	})
	require.NoError(t, err)
	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:        h.runID,
		NodeAddr:     "worker.still_pending",
		Epoch:        1,
		Status:       run.StatusWaitingHuman,
		DecisionCard: &run.DecisionCard{CardID: "card-2", Status: run.DecisionStatusPending},
	})
	require.NoError(t, err)

	// Pause the run.
	pauseResp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true, Reason: "reboot"})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPaused, pauseResp.Status)

	// Simulate the operator answering worker.answered's decision card while paused (no auto-resume),
	// while worker.still_pending still has a PENDING card.
	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:        h.runID,
		NodeAddr:     "worker.answered",
		Epoch:        1,
		Status:       run.StatusWaitingHuman,
		DecisionCard: &run.DecisionCard{CardID: "card-1", Status: run.DecisionStatusAnswered},
	})
	require.NoError(t, err)

	// ResumeRun must dispatch worker.answered (all cards answered) and keep worker.still_pending parked.
	resumeResp, err := h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, resumeResp.Resumed)

	assert.Equal(t, run.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.answered").status,
		"WAITING_HUMAN worker with all decision cards answered must be resumed")
	assert.Equal(t, run.StatusWaitingHuman, h.nodeCtrl.snapshot(h.runID, "worker.still_pending").status,
		"WAITING_HUMAN worker with a pending decision card must stay WAITING_HUMAN")
}

// TestRunActor_MergeOfMergesUsesPositiveSourceEpoch proves that when a merge node lists an
// upstream merge node in its sources, RunActor passes the upstream merge's MergeEpoch (>= 1)
// as SourceEpoch rather than its zero CurrentEpoch.
func TestRunActor_MergeOfMergesUsesPositiveSourceEpoch(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-merge-of-merges")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "repo" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "dev" {
  runtime = "podman"
  image   = "golang:1.25"
}
harness "copilot" {}

worker "w1" {
  upstream      = source.repo
  model         = "gpt-5"
  system_prompt = "w1"
}

merge "sub" {
  upstream = source.repo
  sandbox  = sandbox.dev
  sources  = [worker.w1]
}

merge "top" {
  upstream = source.repo
  sandbox  = sandbox.dev
  sources  = [merge.sub]
}
`,
	})

	startResp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)

	// Complete worker.w1 -> enqueues into merge.sub.
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	// Complete merge.sub -> RunActor must now enqueue merge.sub into merge.top with SourceEpoch >= 1.
	subTarget, err := merge.EffectiveTargetBranch(h.runID, "merge.sub")
	require.NoError(t, err)
	_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          h.runID,
		MergeNodeAddr:  "merge.sub",
		MergeEpoch:     1,
		SourceNodeAddr: "worker.w1",
		SourceEpoch:    1,
		TargetBranch:   subTarget,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    subTarget,
			MergedCommitSHA: shaW2,
			LatestTargetSHA: shaW2,
		},
	})
	require.NoError(t, err)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "test"})
	require.NoError(t, err)

	// Inspect the EnqueueCandidate call sent for merge.top.
	h.mergeCtrl.mu.Lock()
	var topReq *merge.EnqueueCandidateReq
	for i := range h.mergeCtrl.enqueued {
		req := h.mergeCtrl.enqueued[i]
		if req.MergeNodeAddr == "merge.top" && req.SourceNodeAddr == "merge.sub" {
			cp := req
			topReq = &cp
		}
	}
	h.mergeCtrl.mu.Unlock()

	require.NotNil(t, topReq, "merge.top must enqueue upstream merge.sub")
	assert.GreaterOrEqual(t, topReq.SourceEpoch, uint64(1),
		"upstream merge source must supply positive MergeEpoch as SourceEpoch, not zero CurrentEpoch")
}

// TestRunActor_SerializedWorkerMergeSourceUsesPositiveSourceEpoch proves that when a merge node
// lists an upstream serialized_worker in its sources, RunActor supplies a positive SourceEpoch
// (>= 1) rather than the coordinator's zero CurrentEpoch.
func TestRunActor_SerializedWorkerMergeSourceUsesPositiveSourceEpoch(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-serialized-merge-source")

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "repo" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "dev" {
  runtime = "podman"
  image   = "golang:1.25"
}
harness "copilot" {}

serialized_worker "chain" {
  upstream = source.repo
  workers = [
    {
      name          = "s1"
      model         = "gpt-5"
      system_prompt = "s1"
      prompt        = "step 1"
    }
  ]
}

merge "top" {
  upstream = source.repo
  sources  = [serialized_worker.chain]
  strategy = "rebase"
}
`,
	})

	startResp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		Namespace:   "default",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)

	// Complete the single slice serialized_worker.chain[s1] -> parent serialized_worker.chain becomes SUCCEEDED
	// and RunActor must enqueue serialized_worker.chain into merge.top with SourceEpoch >= 1.
	sliceAddr := "serialized_worker.chain[s1]"
	h.completeNode(t, sliceAddr, git.WorkBranchName(h.runID, sliceAddr), shaW1, nil)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "test"})
	require.NoError(t, err)

	h.mergeCtrl.mu.Lock()
	var topReq *merge.EnqueueCandidateReq
	for i := range h.mergeCtrl.enqueued {
		req := h.mergeCtrl.enqueued[i]
		if req.MergeNodeAddr == "merge.top" && req.SourceNodeAddr == "serialized_worker.chain" {
			cp := req
			topReq = &cp
		}
	}
	h.mergeCtrl.mu.Unlock()

	require.NotNil(t, topReq, "merge.top must enqueue upstream serialized_worker.chain")
	assert.GreaterOrEqual(t, topReq.SourceEpoch, uint64(1),
		"upstream serialized_worker source must supply positive SourceEpoch (>= 1), not zero CurrentEpoch")
}

// decodeWorkerPlan decodes the opaque node worker plan carried over the substrate seam.
func decodeWorkerPlan(t *testing.T, raw json.RawMessage) workerspec.Config {
	t.Helper()
	var cfg workerspec.Config
	require.NoError(t, json.Unmarshal(raw, &cfg))
	return cfg
}

// ctyAddress reads the `address` attribute of a plan resource reference value.
func ctyAddress(t *testing.T, value cty.Value) string {
	t.Helper()
	if value == cty.NilVal || value.IsNull() || !value.IsKnown() {
		return ""
	}
	if !value.Type().IsObjectType() || !value.Type().HasAttribute("address") {
		return ""
	}
	address := value.GetAttr("address")
	if address.IsNull() || !address.IsKnown() || !address.Type().Equals(cty.String) {
		return ""
	}
	return address.AsString()
}

// nonExecKinds lists the declarative plan kinds a Run never schedules: they own no
// nodeStateRecord and no NodeActor, and a dependency on one is always satisfied.
var nonExecKinds = []string{"action", "trap", "arbitrator"}

func TestRunActor_ArbitratorBlocksAreDeclarative(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-arbitrator-declarative", `
arbitrator "duo_review" "board" {
  expert1 {
    model = "gpt-5"
  }

  expert2 {
    model = "gemini-3"
  }
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  depends_on    = [arbitrator.duo_review.board]
}
`)

	state := afterChainState(t, h)
	for _, n := range state.Nodes {
		for _, kind := range nonExecKinds {
			assert.NotEqual(t, kind, n.Kind, "%s blocks must never own a host node record: %s", kind, n.CanonicalAddress)
		}
		assert.False(t, strings.HasPrefix(n.CanonicalAddress, "arbitrator."),
			"arbitrator blocks must never own a host node record: %s", n.CanonicalAddress)
	}
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, "arbitrator.duo_review.board").startCalls,
		"arbitrator blocks must never be dispatched to a NodeActor")
	requireRunNodeStatus(t, h, "worker.w1", run.StatusRunning)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	assert.Equal(t, run.RunStatusSucceeded, afterChainState(t, h).Status)
}
