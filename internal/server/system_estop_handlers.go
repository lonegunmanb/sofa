package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
)

const (
	// workerEmergencyStopTimeout bounds every worker fan-out RPC so a hung worker can never stall
	// the E-Stop response; the worker is reported in unreachable_workers instead.
	workerEmergencyStopTimeout = time.Second
	// workerEmergencyStopParallelism bounds how many workers are dispatched concurrently.
	workerEmergencyStopParallelism = 32
	// registryEmergencyStopTimeout bounds one durable registry latch write on the E-Stop path.
	registryEmergencyStopTimeout = 2 * time.Second
	// registryEmergencyStopRetry* bound the durable background retry that reconciles a registry
	// latch write which failed during a registry or state-store outage. Every attempt carries the
	// authoritative Operator generation so a stale retry can never overwrite a newer transition;
	// retries continue until the write succeeds, is rejected as superseded, or the server stops.
	registryEmergencyStopRetryBase      = 100 * time.Millisecond
	registryEmergencyStopRetryMax       = 2 * time.Second
	registryEmergencyStopReconcilerTick = 5 * time.Second
)

// ErrRegistryEmergencyStopStale indicates the registry rejected an older or conflicting E-Stop generation.
var ErrRegistryEmergencyStopStale = errors.New("registry emergency stop latch rejected stale generation")

// EmergencyStopExtension is the optional control-plane E-Stop extension layered on Backend. It
// dispatches the harness-first hard-kill RPC to one worker app, maintains the generation-fenced
// durable ProcessRegistry E-Stop latch so reconnecting workers self-clean on their next heartbeat,
// and records generation-scoped fan-out outcomes in the authoritative OperatorActor state.
type EmergencyStopExtension interface {
	DispatchWorkerEmergencyStop(ctx context.Context, appID string, req *nibworker.EmergencyStopReq) (*nibworker.EmergencyStopResp, error)
	SetRegistryEmergencyStop(ctx context.Context, enabled bool, reason string, generation uint64) error
	RecordWorkerEstopOutcomes(ctx context.Context, req *run.RecordWorkerEstopOutcomesReq) (*run.RecordWorkerEstopOutcomesResp, error)
}

func (b *daprBackend) SystemEmergencyStop(ctx context.Context, req *run.SystemEmergencyStopReq) (*run.SystemPauseResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.SystemEmergencyStopReq{}
	}
	return run.NewOperatorClientStub(c).SystemEmergencyStop(ctx, req)
}

func (b *daprBackend) DispatchWorkerEmergencyStop(
	ctx context.Context,
	appID string,
	req *nibworker.EmergencyStopReq,
) (*nibworker.EmergencyStopResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return nil, errors.New("server: worker app_id is required for emergency_stop")
	}
	if req == nil {
		req = &nibworker.EmergencyStopReq{}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("server: encode emergency_stop request: %w", err)
	}
	raw, err := c.InvokeMethodWithContent(ctx, appID, "emergency_stop", http.MethodPost, &daprclient.DataContent{
		Data:        body,
		ContentType: "application/json",
	})
	if err != nil {
		return nil, err
	}
	var resp nibworker.EmergencyStopResp
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("server: decode emergency_stop response: %w", err)
		}
	}
	return &resp, nil
}

func (b *daprBackend) SetRegistryEmergencyStop(ctx context.Context, enabled bool, reason string, generation uint64) error {
	c, err := b.client()
	if err != nil {
		return err
	}
	resp, err := registry.NewClientStub(c).SetEmergencyStop(ctx, &registry.SetEmergencyStopReq{
		Enabled:    enabled,
		Reason:     strings.TrimSpace(reason),
		Generation: generation,
	})
	if err != nil {
		return err
	}
	if resp != nil && resp.Stale {
		return fmt.Errorf("%w: generation %d (current %d)", ErrRegistryEmergencyStopStale, generation, resp.Generation)
	}
	return nil
}

func (b *daprBackend) RecordWorkerEstopOutcomes(
	ctx context.Context,
	req *run.RecordWorkerEstopOutcomesReq,
) (*run.RecordWorkerEstopOutcomesResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	return run.NewOperatorClientStub(c).RecordWorkerEstopOutcomes(ctx, req)
}

func (s *Server) handleSystemEmergencyStop(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Backend == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "server backend unavailable")
		return
	}
	req, ok := parseSystemEmergencyStopRequest(w, r)
	if !ok {
		return
	}
	resp, err := s.cfg.Backend.SystemEmergencyStop(r.Context(), &req)
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	if resp != nil && resp.ErrorCode != "" {
		status := http.StatusConflict
		if resp.ErrorCode == run.ErrCodeInvalidInput {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{
			"error":      resp.ErrorMessage,
			"error_code": resp.ErrorCode,
		})
		return
	}
	if resp == nil {
		resp = &run.SystemPauseResp{}
	}
	// Latch E-Stop in the registry first so any unreachable worker self-cleans its residual
	// workloads on its very next heartbeat. The latch is generation-fenced and reconciled durably
	// from the authoritative Operator generation, so a registry outage never loses the signal.
	s.reconcileRegistryEmergencyStop(r.Context(), true, req.Reason, resp.Generation, resp)
	s.fanOutEmergencyStop(r.Context(), req.Reason, resp.Generation, resp)
	s.publishSystemPauseChanged(resp)
	writeJSON(w, http.StatusOK, resp)
}

func parseSystemEmergencyStopRequest(w http.ResponseWriter, r *http.Request) (run.SystemEmergencyStopReq, bool) {
	var req run.SystemEmergencyStopReq
	var body struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid json body: %v", err))
			return req, false
		}
	}
	req.Reason = strings.TrimSpace(body.Reason)
	return req, true
}

func (s *Server) emergencyStopExtension() (EmergencyStopExtension, bool) {
	if s.cfg.Backend == nil {
		return nil, false
	}
	ext, ok := s.cfg.Backend.(EmergencyStopExtension)
	return ext, ok
}

// reconcileRegistryEmergencyStop drives the durable registry latch toward the authoritative
// Operator intent for generation. A failed write is surfaced on resp.RegistryLatchError and
// retried with bounded backoff in the background; the last reconciled (generation, enabled) is
// cached so ordinary status polls do not rewrite the registry on every request, while a failed
// reconcile is retried on the next status read.
func (s *Server) reconcileRegistryEmergencyStop(
	ctx context.Context,
	enabled bool,
	reason string,
	generation uint64,
	resp *run.SystemPauseResp,
) {
	ext, ok := s.emergencyStopExtension()
	if !ok || generation == 0 {
		return
	}
	s.registryLatchMu.Lock()
	upToDate := s.registryLatchReconciled &&
		s.registryLatchGen == generation &&
		s.registryLatchEnabled == enabled
	s.registryLatchMu.Unlock()
	if upToDate {
		return
	}
	err := setRegistryLatchOnce(ctx, ext, enabled, reason, generation)
	if err == nil {
		s.markRegistryLatchReconciled(generation, enabled)
		if resp != nil {
			resp.RegistryLatchError = ""
		}
		return
	}
	if resp != nil {
		resp.RegistryLatchError = err.Error()
	}
	if errors.Is(err, ErrRegistryEmergencyStopStale) {
		return
	}
	s.startRegistryLatchRetry(ext, enabled, reason, generation)
}

func setRegistryLatchOnce(
	ctx context.Context,
	ext EmergencyStopExtension,
	enabled bool,
	reason string,
	generation uint64,
) error {
	latchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registryEmergencyStopTimeout)
	defer cancel()
	return ext.SetRegistryEmergencyStop(latchCtx, enabled, reason, generation)
}

func (s *Server) markRegistryLatchReconciled(generation uint64, enabled bool) {
	s.registryLatchMu.Lock()
	if generation < s.registryLatchGen ||
		(generation == s.registryLatchGen && s.registryLatchReconciled && s.registryLatchEnabled != enabled) {
		s.registryLatchMu.Unlock()
		return
	}
	s.registryLatchGen = generation
	s.registryLatchEnabled = enabled
	s.registryLatchReconciled = true
	s.registryLatchMu.Unlock()

	s.registryLatchRetryMu.Lock()
	if s.registryLatchRetryStop != nil && s.registryLatchRetryGen <= generation {
		cancel := s.registryLatchRetryStop
		s.registryLatchRetryStop = nil
		s.registryLatchRetryMu.Unlock()
		cancel()
		return
	}
	s.registryLatchRetryMu.Unlock()
}

func retryRegistryEmergencyStop(
	ctx context.Context,
	ext EmergencyStopExtension,
	enabled bool,
	reason string,
	generation uint64,
	retryBase time.Duration,
	retryMax time.Duration,
	onSuccess func(),
) {
	if retryBase <= 0 {
		retryBase = registryEmergencyStopRetryBase
	}
	if retryMax <= 0 {
		retryMax = registryEmergencyStopRetryMax
	}
	delay := retryBase
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		latchCtx, cancel := context.WithTimeout(ctx, registryEmergencyStopTimeout)
		err := ext.SetRegistryEmergencyStop(latchCtx, enabled, reason, generation)
		cancel()
		if err == nil {
			if onSuccess != nil {
				onSuccess()
			}
			return
		}
		if errors.Is(err, ErrRegistryEmergencyStopStale) || ctx.Err() != nil {
			return
		}
		if delay < retryMax {
			delay *= 2
			if delay > retryMax {
				delay = retryMax
			}
		}
	}
}

func (s *Server) startRegistryLatchReconciler() {
	s.registryLatchLoopMu.Lock()
	if s.registryLatchLoopCancel != nil {
		s.registryLatchLoopMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.registryLatchLoopCtx = ctx
	s.registryLatchLoopCancel = cancel
	s.registryLatchLoopMu.Unlock()
	go s.runRegistryLatchReconciler(ctx)
}

func (s *Server) stopRegistryLatchReconciler() {
	s.registryLatchLoopMu.Lock()
	cancel := s.registryLatchLoopCancel
	s.registryLatchLoopCtx = nil
	s.registryLatchLoopCancel = nil
	s.registryLatchLoopMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.registryLatchRetryMu.Lock()
	cancelRetry := s.registryLatchRetryStop
	s.registryLatchRetryStop = nil
	s.registryLatchRetryMu.Unlock()
	if cancelRetry != nil {
		cancelRetry()
	}
}

func (s *Server) registryLatchBaseContext() context.Context {
	s.registryLatchLoopMu.Lock()
	defer s.registryLatchLoopMu.Unlock()
	if s.registryLatchLoopCtx != nil {
		return s.registryLatchLoopCtx
	}
	return context.Background()
}

func (s *Server) startRegistryLatchRetry(
	ext EmergencyStopExtension,
	enabled bool,
	reason string,
	generation uint64,
) {
	ctx, cancel := context.WithCancel(s.registryLatchBaseContext())
	s.registryLatchRetryMu.Lock()
	if s.registryLatchRetryStop != nil {
		s.registryLatchRetryStop()
	}
	s.registryLatchRetryGen = generation
	s.registryLatchRetryStop = cancel
	s.registryLatchRetryMu.Unlock()
	go func() {
		defer cancel()
		retryRegistryEmergencyStop(
			ctx,
			ext,
			enabled,
			reason,
			generation,
			s.cfg.RegistryEstopRetryBase,
			s.cfg.RegistryEstopRetryMax,
			func() {
				s.markRegistryLatchReconciled(generation, enabled)
			},
		)
	}()
}

func (s *Server) runRegistryLatchReconciler(ctx context.Context) {
	s.reconcileRegistryLatchFromAuthoritative(ctx)
	ticker := time.NewTicker(registryEmergencyStopReconcilerTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.reconcileRegistryLatchFromAuthoritative(ctx)
		}
	}
}

func (s *Server) reconcileRegistryLatchFromAuthoritative(ctx context.Context) {
	if _, ok := s.emergencyStopExtension(); !ok {
		return
	}
	if probe, ok := s.cfg.Backend.(interface{ SupportsEmergencyStop() bool }); ok && !probe.SupportsEmergencyStop() {
		return
	}
	resp, err := s.cfg.Backend.GetSystemPauseStatus(ctx)
	if err != nil || resp == nil || resp.Generation == 0 {
		return
	}
	s.reconcileRegistryEmergencyStop(ctx, resp.EStop && resp.Paused, resp.Reason, resp.Generation, nil)
}

type workerEstopTarget struct {
	appID     string
	processID string
}

type workerEstopOutcome struct {
	ack         run.WorkerEstopAck
	unreachable bool
}

// fanOutEmergencyStop broadcasts the harness-first hard kill to every registered worker with a
// bounded per-worker timeout and concurrency. Unreachable or slow workers are reported explicitly
// instead of delaying the response, and a worker enumeration failure is never mistaken for a
// confirmed zero fan-out: it is surfaced as discovery_failed with the enumeration error.
func (s *Server) fanOutEmergencyStop(ctx context.Context, reason string, generation uint64, resp *run.SystemPauseResp) {
	ext, _ := s.emergencyStopExtension()
	if ext == nil || s.cfg.Workers == nil {
		s.recordWorkerEstopOutcomes(ctx, ext, generation, &run.RecordWorkerEstopOutcomesReq{
			Generation:      generation,
			DiscoveryFailed: true,
			DiscoveryError:  "worker discovery unavailable",
		}, resp)
		return
	}
	listCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workerEmergencyStopTimeout)
	list, err := s.cfg.Workers.ListProcesses(listCtx, &registry.ListProcessesReq{})
	cancel()
	if err != nil || list == nil {
		message := "worker enumeration failed"
		if err != nil {
			message = err.Error()
		}
		s.recordWorkerEstopOutcomes(ctx, ext, generation, &run.RecordWorkerEstopOutcomesReq{
			Generation:      generation,
			DiscoveryFailed: true,
			DiscoveryError:  message,
		}, resp)
		return
	}
	targets := workerEstopTargets(list.Processes)
	outcomes := dispatchWorkerEmergencyStops(ext, context.WithoutCancel(ctx), targets, reason, generation)
	req := &run.RecordWorkerEstopOutcomesReq{Generation: generation}
	mergeOutcomesIntoRequest(req, outcomes)
	s.recordWorkerEstopOutcomes(ctx, ext, generation, req, resp)
}

// recordWorkerEstopOutcomes applies the generation-scoped outcome to the response locally and
// durably records it in the authoritative OperatorActor state so a dashboard reload or CLI status
// read still shows unreachable workers and killed leases.
func (s *Server) recordWorkerEstopOutcomes(
	ctx context.Context,
	ext EmergencyStopExtension,
	generation uint64,
	req *run.RecordWorkerEstopOutcomesReq,
	resp *run.SystemPauseResp,
) {
	if resp != nil {
		applyWorkerEstopReqToResp(resp, req)
	}
	if ext == nil || generation == 0 {
		return
	}
	recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registryEmergencyStopTimeout)
	defer cancel()
	out, err := ext.RecordWorkerEstopOutcomes(recCtx, req)
	if err != nil {
		return
	}
	if resp != nil && out != nil && out.Summary != nil {
		applyWorkerEstopSummary(resp, out.Summary)
	}
}

// workerEstopTargets deduplicates workers by app_id because one Dapr app may host a rotated
// ProcessID. Alive processes win over retired ones.
func workerEstopTargets(processes []registry.ProcessRecord) []workerEstopTarget {
	byApp := make(map[string]workerEstopTarget, len(processes))
	for _, proc := range processes {
		appID := strings.TrimSpace(proc.AppID)
		if appID == "" {
			continue
		}
		candidate := workerEstopTarget{appID: appID, processID: proc.ProcessID}
		existing, exists := byApp[appID]
		if !exists || existing.processID == "" {
			byApp[appID] = candidate
		}
	}
	targets := make([]workerEstopTarget, 0, len(byApp))
	for _, target := range byApp {
		targets = append(targets, target)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].appID < targets[j].appID })
	return targets
}

func dispatchWorkerEmergencyStops(
	ext EmergencyStopExtension,
	baseCtx context.Context,
	targets []workerEstopTarget,
	reason string,
	generation uint64,
) []workerEstopOutcome {
	outcomes := make([]workerEstopOutcome, len(targets))
	sem := make(chan struct{}, workerEmergencyStopParallelism)
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(index int, target workerEstopTarget) {
			defer wg.Done()
			defer func() { <-sem }()
			callCtx, cancel := context.WithTimeout(baseCtx, workerEmergencyStopTimeout)
			defer cancel()
			wresp, err := ext.DispatchWorkerEmergencyStop(callCtx, target.appID, &nibworker.EmergencyStopReq{
				Reason:     reason,
				Generation: generation,
			})
			outcomes[index] = classifyWorkerEstopOutcome(target, wresp, err)
		}(i, target)
	}
	wg.Wait()
	return outcomes
}

func classifyWorkerEstopOutcome(
	target workerEstopTarget,
	resp *nibworker.EmergencyStopResp,
	err error,
) workerEstopOutcome {
	if err != nil || resp == nil || resp.Error != "" {
		return workerEstopOutcome{unreachable: true, ack: run.WorkerEstopAck{WorkerAppID: target.appID}}
	}
	processID := resp.ProcessID
	if processID == "" {
		processID = target.processID
	}
	return workerEstopOutcome{ack: run.WorkerEstopAck{
		WorkerAppID:   target.appID,
		ProcessID:     processID,
		KilledLeases:  resp.KilledLeases,
		KilledTaskIDs: append([]string(nil), resp.KilledTaskIDs...),
	}}
}

func mergeOutcomesIntoRequest(req *run.RecordWorkerEstopOutcomesReq, outcomes []workerEstopOutcome) {
	acks := make([]run.WorkerEstopAck, 0, len(outcomes))
	unreachable := make([]string, 0)
	for _, outcome := range outcomes {
		if outcome.unreachable {
			unreachable = append(unreachable, outcome.ack.WorkerAppID)
			continue
		}
		acks = append(acks, outcome.ack)
		req.KilledLeases += outcome.ack.KilledLeases
	}
	sort.Slice(acks, func(i, j int) bool { return acks[i].WorkerAppID < acks[j].WorkerAppID })
	sort.Strings(unreachable)
	req.WorkerAcks = acks
	req.UnreachableWorkers = unreachable
}

func applyWorkerEstopReqToResp(resp *run.SystemPauseResp, req *run.RecordWorkerEstopOutcomesReq) {
	if resp == nil || req == nil {
		return
	}
	resp.KilledLeases = req.KilledLeases
	resp.WorkerAcks = append(make([]run.WorkerEstopAck, 0, len(req.WorkerAcks)), req.WorkerAcks...)
	resp.UnreachableWorkers = append(make([]string, 0, len(req.UnreachableWorkers)), req.UnreachableWorkers...)
	resp.WorkerDiscoveryError = req.DiscoveryError
	switch {
	case req.DiscoveryFailed:
		resp.WorkerEstopStatus = run.WorkerEstopStatusDiscoveryFailed
	case len(req.UnreachableWorkers) > 0:
		resp.WorkerEstopStatus = run.WorkerEstopStatusUnreachable
	default:
		resp.WorkerEstopStatus = run.WorkerEstopStatusConfirmed
	}
}

func applyWorkerEstopSummary(resp *run.SystemPauseResp, summary *run.SystemPauseResp) {
	if resp == nil || summary == nil {
		return
	}
	resp.KilledLeases = summary.KilledLeases
	resp.WorkerAcks = summary.WorkerAcks
	resp.UnreachableWorkers = summary.UnreachableWorkers
	resp.WorkerEstopStatus = summary.WorkerEstopStatus
	resp.WorkerDiscoveryError = summary.WorkerDiscoveryError
}
