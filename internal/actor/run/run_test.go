package run_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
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
)

type memoryStateManager struct {
	mu        sync.Mutex
	persisted map[string][]byte
	staged    map[string]stagedEntry
	// getHook, when set, observes each successfully decoded reply (including the hydrated pointer the
	// caller supplied), so tests can prove a record was never mutated in memory.
	getHook func(stateName string, reply any)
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
	for k, entry := range m.staged {
		if entry.remove {
			delete(m.persisted, k)
		} else {
			m.persisted[k] = append([]byte(nil), entry.data...)
		}
	}
	m.staged = make(map[string]stagedEntry)
	return nil
}

func (m *memoryStateManager) Flush(_ context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = make(map[string]stagedEntry)
}

type fakeNodeRecord struct {
	epoch        uint64
	status       node.NodeStatus
	lastReq      *node.StartOrResumeReq
	startCalls   int
	startEpochs  []uint64
	pauseCalls   []node.PauseNodeReq
	advanceCalls []node.AdvanceForReworkReq
	resetCalls   []node.ResetForRerunReq
	cards        []node.DecisionCard
	afterSteps   []node.AfterStepRecord
}

type fakeNodeController struct {
	mu              sync.Mutex
	records         map[string]*fakeNodeRecord
	startStatus     node.NodeStatus
	advanceFailures int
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
		rec = &fakeNodeRecord{epoch: 1, status: node.StatusPending}
		f.records[k] = rec
	}
	return rec
}

func (f *fakeNodeController) StartOrResume(_ context.Context, runID, canonicalNodeAddr string, req *node.StartOrResumeReq) (*node.StartOrResumeResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	if rec.status == node.StatusPaused || rec.status == node.StatusFailed || rec.status == node.StatusWaitingHuman {
		rec.epoch++
	}
	status := node.StatusRunning
	if f.startStatus != "" {
		status = f.startStatus
	}
	rec.status = status
	rec.lastReq = req
	rec.startCalls++
	rec.startEpochs = append(rec.startEpochs, rec.epoch)
	return &node.StartOrResumeResp{
		Accepted: true,
		Epoch:    rec.epoch,
		Status:   status,
	}, nil
}

func (f *fakeNodeController) PauseNode(_ context.Context, runID, canonicalNodeAddr string, req *node.PauseNodeReq) (*node.PauseNodeResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	rec.pauseCalls = append(rec.pauseCalls, *req)
	if req.Mode == "immediate" {
		if rec.status == node.StatusRunning || rec.status == node.StatusQueuedSlot {
			rec.epoch++
		}
		rec.status = node.StatusPaused
	} else if rec.status == node.StatusQueuedSlot || rec.status == node.StatusPending {
		rec.status = node.StatusPaused
	}
	return &node.PauseNodeResp{
		Paused:        true,
		Epoch:         rec.epoch,
		Status:        rec.status,
		AbortedWorker: req.Mode == "immediate",
	}, nil
}

func (f *fakeNodeController) AdvanceForRework(_ context.Context, runID, canonicalNodeAddr string, req *node.AdvanceForReworkReq) (*node.AdvanceForReworkResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	rec.advanceCalls = append(rec.advanceCalls, *req)
	if f.advanceFailures > 0 {
		f.advanceFailures--
		return nil, errors.New("injected advance failure")
	}
	rec.epoch++
	rec.status = node.StatusPending
	return &node.AdvanceForReworkResp{
		Epoch:  rec.epoch,
		Status: node.StatusPending,
	}, nil
}

func (f *fakeNodeController) ResetForRerun(_ context.Context, runID, canonicalNodeAddr string, req *node.ResetForRerunReq) (*node.ResetForRerunResp, error) {
	f.mu.Lock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	rec.epoch++
	rec.status = node.StatusPending
	rec.resetCalls = append(rec.resetCalls, *req)
	epoch, hook := rec.epoch, f.onResetForRerun
	f.mu.Unlock()
	if hook != nil {
		hook(runID, canonicalNodeAddr)
	}
	return &node.ResetForRerunResp{
		Epoch:  epoch,
		Status: node.StatusPending,
	}, nil
}

func (f *fakeNodeController) GetNodeState(_ context.Context, runID, canonicalNodeAddr string) (*node.GetNodeStateResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	return &node.GetNodeStateResp{
		RunID:         runID,
		NodeAddr:      canonicalNodeAddr,
		CurrentEpoch:  rec.epoch,
		Status:        rec.status,
		DecisionCards: slices.Clone(rec.cards),
	}, nil
}

func (f *fakeNodeController) RecordAfterSteps(_ context.Context, runID, canonicalNodeAddr string, req *node.RecordAfterStepsReq) (*node.RecordAfterStepsResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	rec.afterSteps = slices.Clone(req.AfterSteps)
	return &node.RecordAfterStepsResp{Recorded: len(rec.afterSteps), Status: rec.status}, nil
}

func (f *fakeNodeController) RaiseTrapDecision(_ context.Context, runID, canonicalNodeAddr string, req *node.RaiseTrapDecisionReq) (*node.RaiseTrapDecisionResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	for i := range rec.cards {
		if rec.cards[i].CardID == req.CardID && rec.cards[i].Status == node.DecisionStatusPending {
			return &node.RaiseTrapDecisionResp{
				Accepted: true,
				Card:     rec.cards[i],
				Epoch:    rec.epoch,
				Status:   rec.status,
			}, nil
		}
	}
	card := node.DecisionCard{
		CardID:      req.CardID,
		Kind:        node.DecisionKindTrapHuman,
		Status:      node.DecisionStatusPending,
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
	rec.status = node.StatusWaitingHuman
	return &node.RaiseTrapDecisionResp{
		Accepted: true,
		Card:     card,
		Epoch:    rec.epoch,
		Status:   node.StatusWaitingHuman,
	}, nil
}

// afterStepsMirror returns the read-model mirror recorded for one node.
func (f *fakeNodeController) afterStepsMirror(runID, addr string) []node.AfterStepRecord {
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
	cp.afterSteps = slices.Clone(rec.afterSteps)
	cp.cards = slices.Clone(rec.cards)
	return cp
}

type fakeMergeController struct {
	mu           sync.Mutex
	enqueued     []merge.EnqueueCandidateReq
	cancelCalls  []merge.CancelByRunReq
	targetStates map[string]*merge.GetMergeStateResp
	enqueueHook  func(req merge.EnqueueCandidateReq) (*merge.EnqueueCandidateResp, error, bool)
}

func newFakeMergeController() *fakeMergeController {
	return &fakeMergeController{targetStates: make(map[string]*merge.GetMergeStateResp)}
}

func (f *fakeMergeController) EnqueueCandidate(_ context.Context, repoURL, effectiveTargetBranch string, req *merge.EnqueueCandidateReq) (*merge.EnqueueCandidateResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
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

func (f *fakeMergeController) GetMergeState(_ context.Context, repoURL, effectiveTargetBranch string) (*merge.GetMergeStateResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := git.NormalizeRepoURL(repoURL) + "\x00" + effectiveTargetBranch
	if st, ok := f.targetStates[k]; ok {
		return st, nil
	}
	return &merge.GetMergeStateResp{RepoURL: repoURL, TargetBranch: effectiveTargetBranch}, nil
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

type fakeGitAdapter struct {
	mu              sync.Mutex
	branchSHAs      map[string]string
	deletedBranches []git.BranchTarget
	pushedCommits   []string
	resolvedRefs    []string
}

func newFakeGitAdapter() *fakeGitAdapter {
	return &fakeGitAdapter{
		branchSHAs: make(map[string]string),
	}
}

func (g *fakeGitAdapter) ResolveBranchSHA(_ context.Context, repoURL, branch string, _ git.AuthConfig) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.resolvedRefs = append(g.resolvedRefs, repoURL+" "+branch)
	if sha, ok := g.branchSHAs[repoURL+"\x00"+branch]; ok {
		return sha, nil
	}
	if sha, ok := g.branchSHAs[branch]; ok {
		return sha, nil
	}
	return shaBase, nil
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
	sha := g.branchSHAs[repoURL+"\x00"+remoteBranch]
	return sha, sha != "" && sha == targetSHA, nil
}
func (g *fakeGitAdapter) SquashCommitsSinceBase(_ context.Context, _, baseSHA, headSHA, _ string) (string, bool, error) {
	if baseSHA == headSHA {
		return baseSHA, false, nil
	}
	return headSHA, true, nil
}
func (g *fakeGitAdapter) DeleteRemoteBranch(_ context.Context, repoURL, remoteBranch string, _ git.AuthConfig) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deletedBranches = append(g.deletedBranches, git.BranchTarget{RepoURL: repoURL, Branch: remoteBranch})
	return nil
}
func (g *fakeGitAdapter) RebaseCandidate(_ context.Context, _, _, _, _ string, _ git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{}, nil
}

func (g *fakeGitAdapter) IntegrateCandidate(_ context.Context, _, _, _ string, _ git.MergeStrategy, _ string, _ git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{}, nil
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
}

// periodicReminderUnavailable is the injected scheduler outage of the periodic reminder fake.
var periodicReminderUnavailable = errors.New("dapr scheduler unavailable")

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

func (r *fakeReminderScheduler) EnsurePeriodicStepReminder(_ context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failPeriodic {
		return periodicReminderUnavailable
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

// stepReminderSnapshot returns the step reminder names registered so far.
func (r *fakeReminderScheduler) stepReminderSnapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.stepReminders)
}

type fakeEventPublisher struct {
	mu     sync.Mutex
	events []any
}

func (p *fakeEventPublisher) PublishEvent(_ context.Context, _, _ string, data any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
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
	ctx        context.Context
	runID      string
	blobStore  *blob.LocalStore
	nodeCtrl   *fakeNodeController
	mergeCtrl  *fakeMergeController
	gitAdapter *fakeGitAdapter
	cfgMgr     *fakeConfigManager
	remSched   *fakeReminderScheduler
	events     *fakeEventPublisher
	procLister *fakeProcessLister
	actionDisp *fakeWorkerActionDispatcher
	clock      *testClock
	opActor    *run.OperatorActor
	runActor   *run.RunActor
	runSM      *memoryStateManager
	runClient  run.RunClient
}

func newRunHarness(t *testing.T, runID string) *runHarness {
	t.Helper()
	ctx := context.Background()
	bs, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)

	nodeCtrl := newFakeNodeController()
	mergeCtrl := newFakeMergeController()
	gitAdapter := newFakeGitAdapter()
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
	runActor := run.NewRunActor(run.RunOptions{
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
	})
	runActor.SetID(runID)
	runActor.SetStateManager(runSM)
	runActorRef = runActor

	return &runHarness{
		ctx:        ctx,
		runID:      runID,
		blobStore:  bs,
		nodeCtrl:   nodeCtrl,
		mergeCtrl:  mergeCtrl,
		gitAdapter: gitAdapter,
		cfgMgr:     cfgMgr,
		remSched:   remSched,
		events:     events,
		procLister: procLister,
		actionDisp: actionDisp,
		clock:      clock,
		opActor:    opActor,
		runActor:   runActor,
		runSM:      runSM,
		runClient:  run.NewDirectRunClient(runActor),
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
	fresh := run.NewRunActor(run.RunOptions{
		BlobStore:         h.blobStore,
		BundleCacheRoot:   filepath.Join(t.TempDir(), "cold-bundles"),
		NodeController:    h.nodeCtrl,
		MergeController:   h.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: h.opActor},
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        h.gitAdapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
	})
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
}

func (h *runHarness) useDaprRelayMode(t *testing.T) {
	t.Helper()
	fresh := run.NewRunActor(run.RunOptions{
		ClientProvider:    func() daprclient.Client { return nil },
		BlobStore:         h.blobStore,
		BundleCacheRoot:   filepath.Join(t.TempDir(), "dapr-relay-bundles"),
		NodeController:    h.nodeCtrl,
		MergeController:   h.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: h.opActor},
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        h.gitAdapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
	})
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
}

func (h *runHarness) completeNode(t *testing.T, canonAddr, workBranch, commitSHA string, resultJSON []byte, arts ...artifact.PublishedArtifact) {
	t.Helper()
	rec := h.nodeCtrl.snapshot(h.runID, canonAddr)
	h.nodeCtrl.mu.Lock()
	h.nodeCtrl.getOrInit(h.runID, canonAddr).status = node.StatusSucceeded
	h.nodeCtrl.mu.Unlock()

	_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: canonAddr,
		Epoch:    rec.epoch,
		Status:   node.StatusSucceeded,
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
	assert.Equal(t, node.StatusRunning, discRec.status)
	assert.Equal(t, shaBase, discRec.lastReq.BaseSHA)

	// Complete worker.discover -> module.verify_mod binds inputs and expands dynamic_worker.checks into 3 keys (k1, k2, k3).
	// Because module.verify_mod has parallelism = 2, ONLY 2 instances (k1, k2) may dispatch initially!
	discBranch := git.WorkBranchName(h.runID, "worker.discover")
	h.completeNode(t, "worker.discover", discBranch, shaW1, []byte(`{"checks":{"k1":"one","k2":"two","k3":"three"}}`))

	k1Addr := "module.verify_mod.dynamic_worker.checks[k1]"
	k2Addr := "module.verify_mod.dynamic_worker.checks[k2]"
	k3Addr := "module.verify_mod.dynamic_worker.checks[k3]"
	assert.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, k1Addr).status)
	assert.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, k2Addr).status)
	assert.Equal(t, node.StatusPending, h.nodeCtrl.snapshot(h.runID, k3Addr).status, "module.parallelism = 2 must hold k3 PENDING")

	// Simulate cold restart before k1 finishes! Verify persisted DynamicKeys survive cold re-hydration without re-evaluation.
	h.rebuildColdRunActor(t)

	// Complete ONLY k1 -> streaming merge MUST enqueue k1 immediately BEFORE k2/k3 complete, AND k3 must now dispatch!
	k1Branch := git.WorkBranchName(h.runID, k1Addr)
	h.completeNode(t, k1Addr, k1Branch, shaW1, nil)

	enq := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enq, 1, "k1 must stream into MergeActor immediately before k2/k3 finish")
	assert.Equal(t, k1Addr, enq[0].SourceNodeAddr)
	assert.Equal(t, k1Branch, enq[0].CandidateBranch)
	assert.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, k3Addr).status, "slot freed by k1 must dispatch k3")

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
		assert.Equal(t, bBranch, e.CandidateBranch)
		assert.Equal(t, aBranch, e.BasedSource, "base branch must stay worker.a")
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
	assert.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.step3").status)
	// No reverse branch lookup for hops whose upstream already carries a pinned commit SHA.
	assert.Equal(t, []string{"https://github.com/example/sofa.git main"}, h.gitAdapter.resolved())
	for _, ref := range h.gitAdapter.resolved() {
		assert.NotContains(t, ref, b1)
		assert.NotContains(t, ref, b2)
	}

	// First fallback from step3 -> step1 (within max_reworks = 1):
	// step1 must AdvanceForRework to epoch=2 with FallbackArtifacts; step2 & step3 must ResetForRerun to epoch=2.
	fbArt := artifact.PublishedArtifact{ID: "art_diag_1", Name: "diag", Type: "file", RelPath: "diag.txt"}
	_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.step3",
		Epoch:    1,
		Status:   node.StatusFallbackTriggered,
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
	assert.Equal(t, node.StatusRunning, s1.status)
	require.Len(t, s1.advanceCalls, 1)
	assert.Equal(t, "qc_exhausted", s1.advanceCalls[0].Reason)
	assert.Len(t, s1.advanceCalls[0].FallbackArtifacts, 1)

	assert.Equal(t, uint64(2), s2.epoch)
	assert.Equal(t, node.StatusPending, s2.status)
	require.Len(t, s2.resetCalls, 1)

	assert.Equal(t, uint64(2), s3.epoch)
	assert.Equal(t, node.StatusPending, s3.status)
	require.Len(t, s3.resetCalls, 1)

	// Re-complete step1 & step2 at epoch=2, then trigger fallback a SECOND time -> exceeds max_reworks=1 -> Run FAILED!
	h.completeNode(t, "worker.step1", b1, shaW1, nil)
	h.completeNode(t, "worker.step2", b2, shaW2, nil)
	_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.step3",
		Epoch:    2,
		Status:   node.StatusFallbackTriggered,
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

	notice := &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.step3",
		Epoch:    1,
		Status:   node.StatusFallbackTriggered,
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

	resp, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.step3",
		Epoch:    1,
		Status:   node.StatusFallbackTriggered,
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

	aRec := h.nodeCtrl.snapshot(h.runID, aAddr)
	bRec := h.nodeCtrl.snapshot(h.runID, bAddr)
	assert.Equal(t, uint64(1), aRec.epoch)
	assert.Empty(t, aRec.advanceCalls)
	assert.Equal(t, node.StatusSucceeded, aRec.status)

	assert.Equal(t, uint64(2), bRec.epoch)
	assert.Equal(t, node.StatusRunning, bRec.status)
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

	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusSucceeded, st.Status)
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

func TestRunActor_PausePlannedImmediateResumeAndDeferredDeleteCleanup(t *testing.T) {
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

	// Planned pause while w1 is RUNNING -> Run enters PAUSING; w1 completes -> Run enters PAUSED without starting w2!
	pResp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Mode: "planned"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPausing, pResp.Status)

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
	assert.Equal(t, node.StatusPending, h.nodeCtrl.snapshot(h.runID, "worker.w2").status)

	// ResumeRun -> dispatches w2; then Pause("immediate") -> aborts w2 & increments epoch -> ResumeRun -> w2 finishes -> SUCCEEDED!
	_, err = h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	assert.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w2").status)

	immResp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Mode: "immediate"})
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
	assert.ElementsMatch(t, []string{ckpt1, ckpt2, w2Branch}, deletedBranches)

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
	require.ErrorIs(t, run.DecodeRegisterManagedBranchError(regResp, regErr), git.ErrProtectedSourceBranch)

	// Simulate WAITING_HUMAN + ListDecisions.
	hDec.nodeCtrl.mu.Lock()
	hDec.nodeCtrl.getOrInit(hDec.runID, "worker.w1").status = node.StatusWaitingHuman
	hDec.nodeCtrl.getOrInit(hDec.runID, "worker.w1").cards = []node.DecisionCard{
		{CardID: "card-1", RunID: hDec.runID, NodeAddr: "worker.w1", Epoch: 1, Status: node.DecisionStatusPending, Question: "Proceed?"},
	}
	hDec.nodeCtrl.mu.Unlock()
	_, err = hDec.runActor.OnNodeEvent(hDec.ctx, &node.NodeEventNotification{
		RunID: hDec.runID, NodeAddr: "worker.w1", Epoch: 1, Status: node.StatusWaitingHuman,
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

func (s *syncFailNodeController) StartOrResume(_ context.Context, _ string, canonicalNodeAddr string, _ *node.StartOrResumeReq) (*node.StartOrResumeResp, error) {
	if canonicalNodeAddr == s.failAddr {
		return &node.StartOrResumeResp{
			Accepted:     false,
			Epoch:        1,
			Status:       node.StatusFailed,
			ErrorMessage: s.failMsg,
		}, nil
	}
	return &node.StartOrResumeResp{Accepted: true, Epoch: 1, Status: node.StatusRunning}, nil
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
	Req   daemon.ExecuteActionRequest
}

// fakeWorkerActionDispatcher records `execute_action` invocations and replays queued
// responses so after-chain tests stay deterministic.
type fakeWorkerActionDispatcher struct {
	mu     sync.Mutex
	calls  []actionDispatchCall
	queued []daemon.ExecuteActionResponse
	err    error
	onCall func(appID string, req daemon.ExecuteActionRequest) (daemon.ExecuteActionResponse, error)
	// pollCalls records every `poll_trap` invocation; pollQueued replays canned poll outcomes.
	pollCalls  []pollTrapCall
	pollQueued []daemon.PollTrapResponse
	pollErr    error
	onPoll     func(appID string, req daemon.PollTrapRequest) (daemon.PollTrapResponse, error)
	// pollMutate corrupts an already stamped reply so a test can replay a reply that violates
	// one fencing rule. It runs in the dispatch goroutine, outside the actor lock.
	pollMutate func(req daemon.PollTrapRequest, resp *daemon.PollTrapResponse)
}

// pollTrapCall is one recorded `poll_trap` dispatch.
type pollTrapCall struct {
	AppID string
	Req   daemon.PollTrapRequest
}

// PollTrap records the dispatch and replays the queued outcome. A queued response that does not
// echo the request identity is stamped with it, so tests only assert on the interesting fields.
func (f *fakeWorkerActionDispatcher) PollTrap(_ context.Context, appID string, req daemon.PollTrapRequest) (daemon.PollTrapResponse, error) {
	f.mu.Lock()
	f.pollCalls = append(f.pollCalls, pollTrapCall{AppID: appID, Req: req})
	var resp daemon.PollTrapResponse
	if len(f.pollQueued) > 0 {
		resp = f.pollQueued[0]
		f.pollQueued = f.pollQueued[1:]
	} else {
		resp = daemon.PollTrapResponse{State: "WAITING", Summary: "pending"}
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
func stampPollResponse(req daemon.PollTrapRequest, resp daemon.PollTrapResponse) daemon.PollTrapResponse {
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
func (f *fakeWorkerActionDispatcher) setPollMutate(mutate func(req daemon.PollTrapRequest, resp *daemon.PollTrapResponse)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pollMutate = mutate
}

// setPollHook installs a full reply override used by the delayed-reply test.
func (f *fakeWorkerActionDispatcher) setPollHook(fn func(appID string, req daemon.PollTrapRequest) (daemon.PollTrapResponse, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onPoll = fn
}

// queuePolls appends canned poll outcomes.
func (f *fakeWorkerActionDispatcher) queuePolls(responses ...daemon.PollTrapResponse) {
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

func (f *fakeWorkerActionDispatcher) ExecuteAction(_ context.Context, appID string, req daemon.ExecuteActionRequest) (daemon.ExecuteActionResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, actionDispatchCall{AppID: appID, Req: req})
	var resp daemon.ExecuteActionResponse
	if len(f.queued) > 0 {
		resp = f.queued[0]
		f.queued = f.queued[1:]
	} else {
		resp = daemon.ExecuteActionResponse{Accepted: true}
	}
	err := f.err
	fn := f.onCall
	f.mu.Unlock()
	if fn != nil {
		return fn(appID, req)
	}
	return resp, err
}

func (f *fakeWorkerActionDispatcher) queue(responses ...daemon.ExecuteActionResponse) {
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
	Req   daemon.CleanupRunRequest
}

type fakeWorkerCleaner struct {
	mu     sync.Mutex
	calls  []cleanupCall
	onCall func(ctx context.Context, appID string, req daemon.CleanupRunRequest) (daemon.CleanupRunResponse, error)
}

func (f *fakeWorkerCleaner) CleanupRun(ctx context.Context, appID string, req daemon.CleanupRunRequest) (daemon.CleanupRunResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, cleanupCall{AppID: appID, Req: req})
	fn := f.onCall
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, appID, req)
	}
	return daemon.CleanupRunResponse{Removed: true}, nil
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
		onCall: func(ctx context.Context, appID string, _ daemon.CleanupRunRequest) (daemon.CleanupRunResponse, error) {
			if appID == "sofa-worker-hung" {
				select {
				case <-ctx.Done():
					return daemon.CleanupRunResponse{}, ctx.Err()
				case <-hungRelease:
				}
			}
			if appID == "sofa-worker-2" {
				return daemon.CleanupRunResponse{}, errors.New("suspect worker unreachable")
			}
			return daemon.CleanupRunResponse{Removed: true}, nil
		},
	}

	cpBundleRoot := filepath.Join(t.TempDir(), "cp-bundles")
	h.runActor = run.NewRunActor(run.RunOptions{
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
	})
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
	assert.Equal(t, meta.Key, w1Req.PlanBlobKey)
	assert.Equal(t, meta.SHA256, w1Req.PlanSHA256)
	assert.Equal(t, "config", w1Req.BundlePath)

	w1Branch := git.WorkBranchName(h.runID, "worker.w1")
	h.completeNode(t, "worker.w1", w1Branch, shaW1, nil)

	childReq := h.nodeCtrl.snapshot(h.runID, "module.sub.worker.child").lastReq
	require.NotNil(t, childReq)
	assert.Equal(t, meta.Key, childReq.PlanBlobKey)
	assert.Equal(t, meta.SHA256, childReq.PlanSHA256)
	assert.Equal(t, "modules/sub", childReq.BundlePath)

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
	h.runActor = run.NewRunActor(run.RunOptions{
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
	})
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
  max_reworks = 3
}
`, strings.Join(quoted, ", "))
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
		if typ == nil || typ.Kind() != reflect.Ptr || typ.Elem().Name() != "persistedRunState" {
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
	assert.Equal(t, string(node.StatusFailed), mergeRec["status"])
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
		rec["status"] = string(node.StatusPending)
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
		if typ == nil || typ.Kind() != reflect.Ptr || typ.Elem().Name() != "persistedRunState" {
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
	assert.Equal(t, string(node.StatusFailed), mergeRec["status"])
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
	_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Mode: "planned"})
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
	_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.step3",
		Epoch:    step3.epoch,
		Status:   node.StatusFallbackTriggered,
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
	assert.Equal(t, node.StatusSucceeded, mergeRec.Status)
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
	h.mergeCtrl.mu.Lock()
	h.mergeCtrl.targetStates[git.NormalizeRepoURL("https://github.com/example/sofa.git")+"\x00"+mergeBranch] = &merge.GetMergeStateResp{
		RepoURL:         "https://github.com/example/sofa.git",
		TargetBranch:    mergeBranch,
		LatestTargetSHA: shaMerge2,
	}
	h.mergeCtrl.mu.Unlock()

	for _, addr := range []string{"worker.a", "worker.b", "worker.c", "worker.d"} {
		branch := git.WorkBranchName(h.runID, addr)
		h.completeNode(t, addr, branch, shaW1, nil)
	}

	for _, item := range []struct {
		src  string
		sha  string
		rank int
	}{
		{"worker.c", shaW2, 2},
		{"worker.d", shaMerge2, 4},
		{"worker.a", shaMerge, 3},
		{"worker.b", shaBase, 1},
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
				LatestTargetSHA: item.sha,
				MergedCommitSHA: item.sha,
			},
		})
		require.NoError(t, mErr)
		require.NotNil(t, resp)
		require.True(t, resp.Accepted, "item %d must be acknowledged", item.rank)
	}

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

func (c *countingNodeController) GetNodeState(ctx context.Context, runID, canonicalNodeAddr string) (*node.GetNodeStateResp, error) {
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
	fresh := run.NewRunActor(run.RunOptions{
		BlobStore:         h.blobStore,
		BundleCacheRoot:   filepath.Join(t.TempDir(), "rebound-bundles"),
		NodeController:    h.nodeCtrl,
		MergeController:   h.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: h.opActor},
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        adapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
	})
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
				"kind":      string(node.DecisionKindTrapHuman),
				"status":    string(node.DecisionStatusPending),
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
	assert.Equal(t, node.DecisionStatusPending, card.Status)
	assert.Equal(t, node.DecisionKindTrapHuman, card.Kind)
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
		status  node.NodeStatus
		cardSts node.DecisionCardStatus
	}
	plan := make(map[string]workerPlan, 17)
	for i := 1; i <= 17; i++ {
		addr := fmt.Sprintf("worker.w%02d", i)
		switch {
		case i <= 10:
			plan[addr] = workerPlan{status: node.StatusSucceeded, cardSts: node.DecisionStatusAnswered}
		case i <= 15:
			plan[addr] = workerPlan{status: node.StatusPending, cardSts: node.DecisionStatusPending}
		case i == 16:
			plan[addr] = workerPlan{status: node.StatusWaitingHuman, cardSts: node.DecisionStatusPending}
		default:
			plan[addr] = workerPlan{status: node.StatusPaused, cardSts: node.DecisionStatusPending}
		}
	}

	h.nodeCtrl.mu.Lock()
	for addr, p := range plan {
		rec := h.nodeCtrl.getOrInit(runID, addr)
		rec.status = p.status
		rec.cards = []node.DecisionCard{{
			CardID:   "card-" + addr,
			RunID:    runID,
			NodeAddr: addr,
			Epoch:    1,
			Kind:     node.DecisionKindRequestDecision,
			Status:   p.cardSts,
			Question: "decision for " + addr,
		}}
	}
	h.nodeCtrl.mu.Unlock()

	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		for addr, p := range plan {
			rec := persistedNodeRecord(t, state, addr)
			rec["status"] = string(p.status)
			if p.status == node.StatusSucceeded {
				rec["work_branch"] = git.WorkBranchName(runID, addr)
				rec["commit_sha"] = shaBase
			}
		}
	})

	counting.reset()
	pending, err := h.runClient.ListDecisions(h.ctx, &run.ListDecisionsReq{Status: node.DecisionStatusPending})
	require.NoError(t, err)

	calls := counting.recorded()
	slices.Sort(calls)
	assert.Equal(t, []string{"worker.w16", "worker.w17"}, calls,
		"a PENDING listing must only fan out to workers that can own an undecided card")

	gotAddrs := make([]string, 0, len(pending.Decisions))
	for _, c := range pending.Decisions {
		gotAddrs = append(gotAddrs, c.NodeAddr)
	}
	slices.Sort(gotAddrs)
	assert.Equal(t, []string{"worker.w16", "worker.w17"}, gotAddrs,
		"WAITING_HUMAN and PAUSED hosts must both keep their parked gate visible")

	counting.reset()
	all, err := h.runClient.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err)
	assert.Len(t, counting.recorded(), 17, "an unfiltered listing keeps the full historical fan-out")
	assert.Len(t, all.Decisions, 17)
	answered := 0
	for _, c := range all.Decisions {
		if c.Status == node.DecisionStatusAnswered {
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

func (f *faultingNodeController) GetNodeState(ctx context.Context, runID, canonicalNodeAddr string) (*node.GetNodeStateResp, error) {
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
		status  node.NodeStatus
		cardSts node.DecisionCardStatus
	}{
		"worker.seed":             {node.StatusSucceeded, node.DecisionStatusAnswered},
		"dynamic_worker.fan":      {node.StatusWaitingHuman, node.DecisionStatusPending},
		"serialized_worker.chain": {node.StatusPaused, node.DecisionStatusPending},
	}
	h.nodeCtrl.mu.Lock()
	for addr, host := range hosts {
		rec := h.nodeCtrl.getOrInit(runID, addr)
		rec.status = host.status
		rec.cards = []node.DecisionCard{{
			CardID:   "card-" + addr,
			RunID:    runID,
			NodeAddr: addr,
			Epoch:    1,
			Kind:     node.DecisionKindRequestDecision,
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
	pending, err := h.runClient.ListDecisions(h.ctx, &run.ListDecisionsReq{Status: node.DecisionStatusPending})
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
	assert.Less(t, elapsed, 20*time.Millisecond,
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
				"kind":      string(node.DecisionKindTrapHuman),
				"status":    string(node.DecisionStatusPending),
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
	first.TrapDecisions = append(first.TrapDecisions, node.DecisionCard{CardID: "injected"})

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
