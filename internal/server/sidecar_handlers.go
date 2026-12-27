package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	runnerpkg "github.com/lonegunmanb/sofa/internal/worker/runner"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
)

func clampEpochToInt(v uint64) int {
	if v > math.MaxInt {
		return math.MaxInt
	}
	return int(v)
}

func clampEpochToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

// Coded error codes of the read-only sidecar control plane (slice 172). The set is frozen: the CLI
// (173) and the MCP server (174) branch on these strings, so a new code is a breaking change.
const (
	codeInvalidArgument       = "INVALID_ARGUMENT"
	codeRunNotFound           = "RUN_NOT_FOUND"
	codeNodeNotFound          = "NODE_NOT_FOUND"
	codeSessionNotFound       = "SESSION_NOT_FOUND"
	codeNodeNotRunning        = "NODE_NOT_RUNNING"
	codeSidecarBusy           = "SIDECAR_BUSY"
	codeUnsupportedCapability = "UNSUPPORTED_CAPABILITY"
	codeWorkerUnavailable     = "WORKER_UNAVAILABLE"
)

// sidecarWorkerKinds lists the node kinds that own a live harness worker session and can therefore
// serve a native session fork. Every other kind (merge, module, preserve) is intercepted before the
// NodeActor read so a non-worker node never issues a worker RPC.
var sidecarWorkerKinds = map[string]struct{}{
	"worker":            {},
	"dynamic_worker":    {},
	"serialized_worker": {},
}

// writeCodedJSONError writes the frozen structured error envelope {"code": ..., "error": ...}.
func writeCodedJSONError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"code": code, "error": msg})
}

// sidecarTarget is the resolved worker execution a sidecar request is addressed to: the canonical
// node address plus the leased worker app id and epoch the NodeActor currently reports. Nib-backed
// nodes also carry the task id and generation for the generic Interact SPI.
type sidecarTarget struct {
	runID       string
	nodeAddr    string
	workerAppID string
	epoch       int64
	taskID      string
	generation  uint64
	isNib       bool
}

// sidecarResolution classifies the resolution chain so each verb can answer its own contract: a
// rejected resolution carries the HTTP status and coded error of a hard failure, while
// "not servable" (dead or non-worker node) is reported without an error so GET/DELETE can answer
// optimistically instead of failing.
type sidecarResolution struct {
	target *sidecarTarget
	// servable is false when the node exists but no live harness worker can serve a sidecar.
	servable bool
	// nonWorker reports that the node kind never owns a harness worker session (merge, module), so
	// a POST is a hard capability rejection rather than a transient liveness condition.
	nonWorker bool
	status    int
	code      string
	msg       string
}

type sidecarBridgeError struct {
	status  int
	code    string
	message string
}

func (e *sidecarBridgeError) Error() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.message) != "" {
		return e.message
	}
	return e.code
}

func sidecarStatusForCode(code string) int {
	switch code {
	case codeInvalidArgument:
		return http.StatusBadRequest
	case codeRunNotFound, codeNodeNotFound, codeSessionNotFound:
		return http.StatusNotFound
	case codeNodeNotRunning, codeSidecarBusy:
		return http.StatusConflict
	case codeUnsupportedCapability:
		return http.StatusUnprocessableEntity
	default:
		return http.StatusServiceUnavailable
	}
}

func resolutionBridgeError(res sidecarResolution) *sidecarBridgeError {
	code := strings.TrimSpace(res.code)
	if code == "" {
		code = codeWorkerUnavailable
	}
	status := res.status
	if status < 400 {
		status = sidecarStatusForCode(code)
	}
	return &sidecarBridgeError{status: status, code: code, message: res.msg}
}

// resolveSidecarTarget runs the frozen validation order: run, node, non-worker interception, then
// the uncached NodeActor liveness read. It never caches: a stale projection would either hide a
// freshly dispatched worker or resurrect a dead one.
func (s *Server) resolveSidecarTarget(ctx context.Context, runID, nodeAddr string) sidecarResolution {
	runID = strings.TrimSpace(runID)
	nodeAddr = strings.TrimSpace(nodeAddr)
	if runID == "" || nodeAddr == "" {
		return sidecarResolution{status: http.StatusBadRequest, code: codeInvalidArgument, msg: "run_id and node_id are required"}
	}

	st, err := s.cfg.Backend.GetRunState(ctx, runID)
	if err != nil || st == nil {
		if err != nil && !matchesSentinel(err, err.Error(), run.ErrRunNotFound) {
			return sidecarResolution{status: http.StatusServiceUnavailable, code: codeWorkerUnavailable, msg: fmt.Sprintf("read run %q: %v", runID, err)}
		}
		return sidecarResolution{status: http.StatusNotFound, code: codeRunNotFound, msg: fmt.Sprintf("run %q not found", runID)}
	}

	sum := findNodeSummary(st, nodeAddr)
	if sum == nil {
		return sidecarResolution{status: http.StatusNotFound, code: codeNodeNotFound, msg: fmt.Sprintf("node %q not found in run %q", nodeAddr, runID)}
	}
	canonical := strings.TrimSpace(sum.CanonicalAddress)
	if canonical == "" {
		canonical = sum.Address
	}
	if _, ok := sidecarWorkerKinds[sum.Kind]; !ok {
		return sidecarResolution{nonWorker: true}
	}
	if s.isNibBackedNode(sum) {
		return s.resolveNibSidecarTarget(ctx, runID, canonical, sum)
	}

	nodeState, err := s.cfg.Backend.GetNodeState(ctx, runID, canonical)
	if err != nil || nodeState == nil {
		if err != nil && !matchesSentinel(err, err.Error(), run.ErrNodeNotFound) {
			return sidecarResolution{status: http.StatusServiceUnavailable, code: codeWorkerUnavailable, msg: fmt.Sprintf("read node %q: %v", canonical, err)}
		}
		return sidecarResolution{}
	}
	workerAppID := strings.TrimSpace(nodeState.WorkerAppID)
	if nodeState.Status != run.StatusRunning || workerAppID == "" || nodeState.CurrentEpoch == 0 {
		return sidecarResolution{}
	}
	return sidecarResolution{
		servable: true,
		target: &sidecarTarget{
			runID:       runID,
			nodeAddr:    canonical,
			workerAppID: workerAppID,
			epoch:       clampEpochToInt64(nodeState.CurrentEpoch),
		},
	}
}

// resolveNibSidecarTarget resolves the live worker app id and epoch from the nib TaskActor projection
// when the control plane runs in nib mode, where no legacy NodeActor holds the node state.
func (s *Server) resolveNibSidecarTarget(
	ctx context.Context,
	runID, canonical string,
	sum *run.NodeRunSummary,
) sidecarResolution {
	resp, apiErr := s.nibProxy().getTask(ctx, sum.TaskID, sum.Generation)
	if apiErr != nil {
		if apiErr.Status == http.StatusNotFound {
			return sidecarResolution{}
		}
		return sidecarResolution{
			status: http.StatusServiceUnavailable,
			code:   codeWorkerUnavailable,
			msg:    fmt.Sprintf("read nib task %q: %v", sum.TaskID, apiErr),
		}
	}
	if resp == nil || !resp.Found {
		return sidecarResolution{}
	}
	status, ok := nibTaskStatusToNodeStatus(resp.Status)
	if !ok || status != run.StatusRunning {
		return sidecarResolution{}
	}
	workerAppID := strings.TrimSpace(resp.AppID)
	if workerAppID == "" {
		return sidecarResolution{}
	}
	epoch := clampEpochToInt64(sum.CurrentEpoch)
	if epoch == 0 {
		epoch = clampEpochToInt64(resp.Generation)
	}
	generation := resp.Generation
	if generation == 0 {
		generation = sum.Generation
	}
	if epoch == 0 && generation == 0 {
		return sidecarResolution{}
	}
	return sidecarResolution{
		servable: true,
		target: &sidecarTarget{
			runID:       runID,
			nodeAddr:    canonical,
			workerAppID: workerAppID,
			epoch:       epoch,
			taskID:      strings.TrimSpace(sum.TaskID),
			generation:  generation,
			isNib:       true,
		},
	}
}

func freshSidecarError(code, message string) *sidecarBridgeError {
	return &sidecarBridgeError{status: sidecarStatusForCode(code), code: code, message: message}
}

func runnerSidecarErrorToFrozen(code string) string {
	switch code {
	case runnerpkg.SidecarErrorInvalidArgument:
		return codeInvalidArgument
	case runnerpkg.SidecarErrorSessionNotFound:
		return codeSessionNotFound
	case runnerpkg.SidecarErrorNodeNotRunning:
		return codeNodeNotRunning
	case runnerpkg.SidecarErrorBusy:
		return codeSidecarBusy
	case runnerpkg.SidecarErrorUnsupported:
		return codeUnsupportedCapability
	default:
		return codeWorkerUnavailable
	}
}

func normalizeNibSidecarError(code string, httpStatus int) (string, int) {
	upper := strings.ToUpper(strings.TrimSpace(code))
	switch upper {
	case "INVALID_INPUT", codeInvalidArgument:
		return codeInvalidArgument, http.StatusBadRequest
	case codeSessionNotFound:
		return codeSessionNotFound, http.StatusNotFound
	case codeNodeNotRunning, "TASK_NOT_RUNNING", "TASK_NOT_FOUND", "STALE_PROCESS":
		return codeNodeNotRunning, http.StatusConflict
	case codeSidecarBusy, "INTERACT_BUSY":
		return codeSidecarBusy, http.StatusConflict
	case codeUnsupportedCapability:
		return codeUnsupportedCapability, http.StatusUnprocessableEntity
	case "INTERACT_TIMEOUT", "WORKER_STOPPING", "BAD_GATEWAY", "TASK_SERVICE_UNAVAILABLE", "TASK_SERVICE_ERROR":
		return codeWorkerUnavailable, http.StatusServiceUnavailable
	}
	if strings.HasPrefix(upper, "TASK_SERVICE_") {
		return codeWorkerUnavailable, http.StatusServiceUnavailable
	}
	switch httpStatus {
	case http.StatusBadRequest:
		return codeInvalidArgument, http.StatusBadRequest
	case http.StatusNotFound:
		return codeSessionNotFound, http.StatusNotFound
	case http.StatusConflict:
		return codeNodeNotRunning, http.StatusConflict
	case http.StatusUnprocessableEntity:
		return codeUnsupportedCapability, http.StatusUnprocessableEntity
	default:
		return codeWorkerUnavailable, http.StatusServiceUnavailable
	}
}

func mapSidecarInteractError(err error) *sidecarBridgeError {
	if err == nil {
		return nil
	}
	var bridge *sidecarBridgeError
	if errors.As(err, &bridge) {
		return bridge
	}
	var apiErr *nibclient.APIError
	if errors.As(err, &apiErr) {
		code, status := normalizeNibSidecarError(apiErr.Code, apiErr.StatusCode)
		msg := strings.TrimSpace(apiErr.Message)
		if msg == "" {
			msg = apiErr.Error()
		}
		return &sidecarBridgeError{status: status, code: code, message: msg}
	}
	var rpcErr *runnerpkg.SidecarRPCError
	if errors.As(err, &rpcErr) {
		msg := strings.TrimSpace(rpcErr.Message)
		if msg == "" {
			msg = rpcErr.Error()
		}
		return freshSidecarError(runnerSidecarErrorToFrozen(rpcErr.Code), msg)
	}
	return freshSidecarError(codeWorkerUnavailable, err.Error())
}

// isNibNoInteractInvoker reports the nib control plane's exact rejection when its configured worker
// client cannot route InteractTask at all. In that legacy deployment shape the sofa bridge falls
// back to the pre-285d worker RPC path instead of surfacing a hard 422.
func isNibNoInteractInvoker(err error) bool {
	var apiErr *nibclient.APIError
	if errors.As(err, &apiErr) && apiErr != nil {
		return apiErr.StatusCode == http.StatusUnprocessableEntity &&
			strings.EqualFold(strings.TrimSpace(apiErr.Code), codeUnsupportedCapability) &&
			strings.TrimSpace(apiErr.Message) == "worker does not support interact_task"
	}
	var bridge *sidecarBridgeError
	if errors.As(err, &bridge) && bridge != nil {
		return bridge.status == http.StatusUnprocessableEntity &&
			strings.EqualFold(strings.TrimSpace(bridge.code), codeUnsupportedCapability) &&
			strings.TrimSpace(bridge.message) == "worker does not support interact_task"
	}
	return false
}

func writeSidecarBridgeError(w http.ResponseWriter, err error) {
	mapped := mapSidecarInteractError(err)
	if mapped == nil {
		mapped = freshSidecarError(codeWorkerUnavailable, "sidecar request failed")
	}
	writeCodedJSONError(w, mapped.status, mapped.code, mapped.message)
}

// sidecarAskBody is the request body of POST .../sidecar-ask.
type sidecarAskBody struct {
	Question    string `json:"question"`
	LLMQuestion string `json:"llm_question"`
	SessionRole string `json:"session_role"`
	Reset       bool   `json:"reset"`
}

func validateSidecarAskInput(question, role string) (string, string, error) {
	trimmedQuestion := strings.TrimSpace(question)
	if trimmedQuestion == "" {
		return "", "", errors.New("question is required")
	}
	normRole := strings.ToLower(strings.TrimSpace(role))
	if normRole != "" && normRole != runnerpkg.SidecarRoleWork && normRole != runnerpkg.SidecarRoleQC {
		return "", "", fmt.Errorf("session_role must be empty, %q or %q", runnerpkg.SidecarRoleWork, runnerpkg.SidecarRoleQC)
	}
	return trimmedQuestion, normRole, nil
}

func (s *Server) sidecarAsk(
	ctx context.Context,
	res sidecarResolution,
	req runnerpkg.SidecarAskRequest,
) (runnerpkg.SidecarAskResponse, error) {
	if res.code != "" {
		return runnerpkg.SidecarAskResponse{}, resolutionBridgeError(res)
	}
	if !res.servable || res.target == nil {
		if res.nonWorker {
			return runnerpkg.SidecarAskResponse{}, freshSidecarError(codeUnsupportedCapability, "sidecar ask is only available on a worker node")
		}
		return runnerpkg.SidecarAskResponse{}, freshSidecarError(codeNodeNotRunning, "node is not running with a live worker lease, so it cannot serve a sidecar turn")
	}
	if res.target.isNib && s.nibProxy().supportsInteract() {
		resp, err := s.nibSidecarAsk(ctx, res.target, req)
		if err == nil || !isNibNoInteractInvoker(err) || s.cfg.Backend == nil {
			return resp, err
		}
	}
	if s.cfg.Backend == nil {
		return runnerpkg.SidecarAskResponse{}, freshSidecarError(codeWorkerUnavailable, errMCPBackendUnavailable.Error())
	}
	resp, err := s.cfg.Backend.SidecarAsk(ctx, res.target.workerAppID, req)
	if err != nil {
		return runnerpkg.SidecarAskResponse{}, mapSidecarInteractError(err)
	}
	return resp, nil
}

func (s *Server) sidecarGet(ctx context.Context, res sidecarResolution) (runnerpkg.SidecarGetResponse, error) {
	if res.code != "" {
		return emptySidecarGetResponse(), resolutionBridgeError(res)
	}
	if !res.servable || res.target == nil {
		return emptySidecarGetResponse(), nil
	}
	if res.target.isNib && s.nibProxy().supportsInteract() {
		resp, err := s.nibSidecarGet(ctx, res.target)
		if err == nil || !isNibNoInteractInvoker(err) || s.cfg.Backend == nil {
			return resp, err
		}
	}
	if s.cfg.Backend == nil {
		return emptySidecarGetResponse(), freshSidecarError(codeWorkerUnavailable, errMCPBackendUnavailable.Error())
	}
	resp, err := s.cfg.Backend.SidecarGet(ctx, res.target.workerAppID, runnerpkg.SidecarGetRequest{
		RunID:    res.target.runID,
		NodeAddr: res.target.nodeAddr,
		Epoch:    res.target.epoch,
	})
	if err != nil {
		return emptySidecarGetResponse(), mapSidecarInteractError(err)
	}
	if resp.Roles == nil {
		resp.Roles = []runnerpkg.SidecarSessionStatus{}
	}
	return resp, nil
}

func (s *Server) sidecarReset(ctx context.Context, res sidecarResolution) (runnerpkg.SidecarResetResponse, error) {
	if res.code != "" {
		return runnerpkg.SidecarResetResponse{}, resolutionBridgeError(res)
	}
	if !res.servable || res.target == nil {
		return runnerpkg.SidecarResetResponse{Closed: false}, nil
	}
	if res.target.isNib && s.nibProxy().supportsInteract() {
		resp, err := s.nibSidecarReset(ctx, res.target)
		if err == nil || !isNibNoInteractInvoker(err) || s.cfg.Backend == nil {
			return resp, err
		}
	}
	if s.cfg.Backend == nil {
		return runnerpkg.SidecarResetResponse{}, freshSidecarError(codeWorkerUnavailable, errMCPBackendUnavailable.Error())
	}
	resp, err := s.cfg.Backend.SidecarReset(ctx, res.target.workerAppID, runnerpkg.SidecarResetRequest{
		RunID:    res.target.runID,
		NodeAddr: res.target.nodeAddr,
		Epoch:    res.target.epoch,
	})
	if err != nil {
		return runnerpkg.SidecarResetResponse{}, mapSidecarInteractError(err)
	}
	return resp, nil
}

func (s *Server) emitSidecarEvent(ev runnerpkg.SidecarEvent) error {
	if s == nil || s.hub == nil {
		return nil
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return s.hub.HandlePubSubEvent(context.Background(), runnerpkg.SidecarEventsTopic, raw)
}

func forwardSidecarSessionClosed(s *Server, payload json.RawMessage) error {
	var ev runnerpkg.SidecarEvent
	if err := decodeOptionalSidecarEvent(payload, &ev); err != nil {
		return err
	}
	return s.emitSidecarEvent(ev)
}

func decodeOptionalSidecarEvent(raw json.RawMessage, out *runnerpkg.SidecarEvent) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func mapInteractEventError(ev nibclient.InteractEvent) *sidecarBridgeError {
	msg := strings.TrimSpace(ev.ErrorMessage)
	code := strings.TrimSpace(ev.ErrorCode)
	if code != "" {
		frozen, status := normalizeNibSidecarError(code, 0)
		if msg == "" {
			msg = code
		}
		return &sidecarBridgeError{status: status, code: frozen, message: msg}
	}
	if ev.EventType == "rejected" {
		if msg == "" {
			msg = "sidecar request rejected"
		}
		return freshSidecarError(codeInvalidArgument, msg)
	}
	if msg == "" {
		msg = "sidecar interaction failed"
	}
	return freshSidecarError(codeWorkerUnavailable, msg)
}

func isNibSidecarUnavailable(err error) bool {
	var apiErr *nibclient.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(apiErr.Code)) {
	case "TASK_NOT_RUNNING", "TASK_NOT_FOUND", "STALE_PROCESS":
		return true
	default:
		return false
	}
}

func terminalInteractEvent(resp *nibclient.InteractTaskResponse) (*nibclient.InteractEvent, error) {
	if resp == nil {
		return nil, errors.New("sidecar interact returned no response")
	}
	if resp.Terminal != nil {
		return resp.Terminal, nil
	}
	for i := len(resp.Events) - 1; i >= 0; i-- {
		ev := resp.Events[i]
		if ev.Terminal || ev.EventType == "completed" || ev.EventType == "failed" || ev.EventType == "rejected" {
			return &ev, nil
		}
	}
	return nil, errors.New("sidecar interact response is missing a terminal event")
}

func decodeSidecarTerminalPayload(ev *nibclient.InteractEvent, out any) error {
	if ev == nil {
		return errors.New("sidecar interact response is missing a terminal event")
	}
	if strings.TrimSpace(ev.ErrorCode) != "" {
		return mapInteractEventError(*ev)
	}
	trimmed := strings.TrimSpace(string(ev.Payload))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if err := json.Unmarshal(ev.Payload, out); err != nil {
		return &sidecarBridgeError{
			status:  http.StatusServiceUnavailable,
			code:    codeWorkerUnavailable,
			message: "decode sidecar interact payload: " + err.Error(),
		}
	}
	return nil
}

func (s *Server) nibSidecarGet(ctx context.Context, target *sidecarTarget) (runnerpkg.SidecarGetResponse, error) {
	if !s.nibProxy().supportsInteract() {
		return emptySidecarGetResponse(), freshSidecarError(codeWorkerUnavailable, "nib client does not support interact")
	}
	resp, err := s.nibProxy().interactTask(ctx, target.taskID, &nibclient.InteractTaskRequest{
		Generation: target.generation,
		Method:     "get",
		Channel:    "sidecar",
	})
	if err != nil {
		if isNibSidecarUnavailable(err) {
			return emptySidecarGetResponse(), nil
		}
		return emptySidecarGetResponse(), mapSidecarInteractError(err)
	}
	terminal, err := terminalInteractEvent(resp)
	if err != nil {
		return emptySidecarGetResponse(), freshSidecarError(codeWorkerUnavailable, err.Error())
	}
	var out runnerpkg.SidecarGetResponse
	if err := decodeSidecarTerminalPayload(terminal, &out); err != nil {
		return emptySidecarGetResponse(), mapSidecarInteractError(err)
	}
	if out.Roles == nil {
		out.Roles = []runnerpkg.SidecarSessionStatus{}
	}
	return out, nil
}

func (s *Server) nibSidecarReset(ctx context.Context, target *sidecarTarget) (runnerpkg.SidecarResetResponse, error) {
	if !s.nibProxy().supportsInteract() {
		return runnerpkg.SidecarResetResponse{}, freshSidecarError(codeWorkerUnavailable, "nib client does not support interact")
	}
	resp, err := s.nibProxy().interactTask(ctx, target.taskID, &nibclient.InteractTaskRequest{
		Generation: target.generation,
		Method:     "reset",
	})
	if err != nil {
		if isNibSidecarUnavailable(err) {
			return runnerpkg.SidecarResetResponse{Closed: false}, nil
		}
		return runnerpkg.SidecarResetResponse{}, mapSidecarInteractError(err)
	}
	if resp != nil {
		for _, ev := range resp.Events {
			if ev.EventType == "session_closed" {
				if err := forwardSidecarSessionClosed(s, ev.Payload); err != nil {
					return runnerpkg.SidecarResetResponse{}, mapSidecarInteractError(err)
				}
			}
		}
	}
	terminal, err := terminalInteractEvent(resp)
	if err != nil {
		return runnerpkg.SidecarResetResponse{}, freshSidecarError(codeWorkerUnavailable, err.Error())
	}
	var out runnerpkg.SidecarResetResponse
	if err := decodeSidecarTerminalPayload(terminal, &out); err != nil {
		return runnerpkg.SidecarResetResponse{}, mapSidecarInteractError(err)
	}
	return out, nil
}

type sidecarStreamResult struct {
	resp runnerpkg.SidecarAskResponse
	err  error
}

type sidecarHandshakeState int

const (
	sidecarHandshakePending sidecarHandshakeState = iota
	sidecarHandshakeAccepted
	sidecarHandshakeRejected
)

// sidecarHandshake arbitrates the single acceptance decision between request cancellation and the
// decoded turn_started callback. Once accepted, cancellation of the originating request is ignored;
// once rejected, a late turn_started is suppressed.
type sidecarHandshake struct {
	mu       sync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	state    sidecarHandshakeState
	resultCh chan sidecarStreamResult
}

func newSidecarHandshake(ctx context.Context, cancel context.CancelFunc, resultCh chan sidecarStreamResult) *sidecarHandshake {
	return &sidecarHandshake{ctx: ctx, cancel: cancel, resultCh: resultCh}
}

func (h *sidecarHandshake) tryReject(err error) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state != sidecarHandshakePending {
		return false
	}
	h.state = sidecarHandshakeRejected
	h.resultCh <- sidecarStreamResult{err: err}
	if h.cancel != nil {
		h.cancel()
	}
	return true
}

func (h *sidecarHandshake) tryAccept(res sidecarStreamResult, publish func() error) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state != sidecarHandshakePending {
		return false, nil
	}
	if h.ctx != nil && h.ctx.Err() != nil {
		cancelErr := freshSidecarError(codeWorkerUnavailable, "sidecar request was cancelled before the turn started")
		h.state = sidecarHandshakeRejected
		h.resultCh <- sidecarStreamResult{err: cancelErr}
		if h.cancel != nil {
			h.cancel()
		}
		return false, cancelErr
	}
	if publish != nil {
		if err := publish(); err != nil {
			h.state = sidecarHandshakeRejected
			h.resultCh <- sidecarStreamResult{err: err}
			return false, err
		}
	}
	h.state = sidecarHandshakeAccepted
	h.resultCh <- res
	return true, nil
}

func (h *sidecarHandshake) decided() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state != sidecarHandshakePending
}

func (h *sidecarHandshake) rejected() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state == sidecarHandshakeRejected
}

func (h *sidecarHandshake) wait(ctx context.Context) sidecarStreamResult {
	select {
	case result := <-h.resultCh:
		return result
	case <-ctx.Done():
		cancelErr := freshSidecarError(codeWorkerUnavailable, "sidecar request was cancelled before the turn started")
		if h.tryReject(cancelErr) {
			return sidecarStreamResult{err: cancelErr}
		}
		return <-h.resultCh
	}
}

var errSidecarHandshakeRejected = errors.New("sidecar handshake cancelled before acceptance")

type sidecarStreamMeta struct {
	runID            string
	nodeAddr         string
	epoch            int64
	turnID           string
	sidecarSessionID string
	sourceRole       string
	sourceSessionID  string
}

func sidecarStreamMetaFromEvent(ev runnerpkg.SidecarEvent) sidecarStreamMeta {
	return sidecarStreamMeta{
		runID:            ev.RunID,
		nodeAddr:         ev.NodeAddr,
		epoch:            ev.Epoch,
		turnID:           ev.TurnID,
		sidecarSessionID: ev.SidecarSessionID,
		sourceRole:       ev.SourceRole,
		sourceSessionID:  ev.SourceSessionID,
	}
}

func (m sidecarStreamMeta) merge(decoded runnerpkg.SidecarEvent, kind string) runnerpkg.SidecarEvent {
	out := decoded
	if out.RunID == "" {
		out.RunID = m.runID
	}
	if out.NodeAddr == "" {
		out.NodeAddr = m.nodeAddr
	}
	if out.Epoch == 0 {
		out.Epoch = m.epoch
	}
	if out.TurnID == "" {
		out.TurnID = m.turnID
	}
	if out.SidecarSessionID == "" {
		out.SidecarSessionID = m.sidecarSessionID
	}
	if out.SourceRole == "" {
		out.SourceRole = m.sourceRole
	}
	if out.SourceSessionID == "" {
		out.SourceSessionID = m.sourceSessionID
	}
	out.Kind = kind
	if out.Timestamp.IsZero() {
		out.Timestamp = time.Now().UTC()
	}
	return out
}

func (m sidecarStreamMeta) failedEvent(message string) runnerpkg.SidecarEvent {
	out := m.merge(runnerpkg.SidecarEvent{}, runnerpkg.SidecarEventTurnFailed)
	out.Error = message
	return out
}

func (s *Server) nibSidecarAsk(
	ctx context.Context,
	target *sidecarTarget,
	req runnerpkg.SidecarAskRequest,
) (runnerpkg.SidecarAskResponse, error) {
	if !s.nibProxy().supportsInteract() {
		return runnerpkg.SidecarAskResponse{}, freshSidecarError(codeWorkerUnavailable, "nib client does not support interact")
	}
	baseCtx, release, ok := s.beginSidecarStream()
	if !ok {
		return runnerpkg.SidecarAskResponse{}, freshSidecarError(codeWorkerUnavailable, "server is shutting down")
	}
	interactionID := "sc-" + uuid.NewString()
	streamCtx, cancel := context.WithTimeout(baseCtx, runnerpkg.DefaultSidecarTurnTimeout+30*time.Second)
	payload, err := json.Marshal(req)
	if err != nil {
		cancel()
		release()
		return runnerpkg.SidecarAskResponse{}, freshSidecarError(codeUnavailableOrInternal(), err.Error())
	}
	interactReq := &nibclient.InteractTaskRequest{
		Generation:    target.generation,
		InteractionID: interactionID,
		Channel:       "sidecar-" + interactionID,
		Method:        "ask",
		Payload:       payload,
	}
	if ctx.Err() != nil {
		cancel()
		release()
		return runnerpkg.SidecarAskResponse{}, freshSidecarError(codeWorkerUnavailable, "sidecar request was cancelled before the turn started")
	}
	resultCh := make(chan sidecarStreamResult, 1)
	handshake := newSidecarHandshake(ctx, cancel, resultCh)
	go func() {
		defer release()
		defer cancel()
		driver := &sidecarAskDriver{s: s, handshake: handshake}
		streamErr := s.nibProxy().interactTaskStream(streamCtx, target.taskID, interactReq, driver.handleEvent)
		driver.finish(streamErr)
	}()
	result := handshake.wait(ctx)
	return result.resp, result.err
}

func codeUnavailableOrInternal() string { return codeWorkerUnavailable }

type sidecarAskDriver struct {
	s         *Server
	handshake *sidecarHandshake
	meta      *sidecarStreamMeta
	terminal  bool
}

func (d *sidecarAskDriver) reject(err error) {
	if d.handshake == nil {
		return
	}
	d.handshake.tryReject(err)
}

func (d *sidecarAskDriver) handleEvent(ev nibclient.InteractEvent) error {
	if d.meta == nil {
		return d.handlePreHandshake(ev)
	}
	return d.handlePostHandshake(ev)
}

func (d *sidecarAskDriver) handlePreHandshake(ev nibclient.InteractEvent) error {
	switch {
	case ev.EventType == "session_closed":
		if d.handshake != nil && d.handshake.rejected() {
			return errSidecarHandshakeRejected
		}
		return forwardSidecarSessionClosed(d.s, ev.Payload)
	case ev.EventType == "turn_started":
		return d.acceptHandshake(ev)
	case ev.ErrorCode != "" || ev.EventType == "rejected" || ev.EventType == "failed" || ev.Terminal:
		err := mapInteractEventError(ev)
		d.reject(err)
		return err
	default:
		return nil
	}
}

func (d *sidecarAskDriver) acceptHandshake(ev nibclient.InteractEvent) error {
	var payload runnerpkg.SidecarTurnStartedPayload
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		mapped := freshSidecarError(codeWorkerUnavailable, "decode sidecar turn_started payload: "+err.Error())
		d.reject(mapped)
		return mapped
	}
	accepted, err := d.handshake.tryAccept(sidecarStreamResult{resp: payload.Response}, func() error {
		if emitErr := d.s.emitSidecarEvent(payload.Event); emitErr != nil {
			return freshSidecarError(codeWorkerUnavailable, emitErr.Error())
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !accepted {
		return errSidecarHandshakeRejected
	}
	meta := sidecarStreamMetaFromEvent(payload.Event)
	d.meta = &meta
	return nil
}

func (d *sidecarAskDriver) handlePostHandshake(ev nibclient.InteractEvent) error {
	if d.terminal {
		return nil
	}
	out, terminal, err := mapPostHandshakeInteractEvent(ev, d.meta)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := d.s.emitSidecarEvent(*out); err != nil {
		return err
	}
	d.terminal = terminal
	return nil
}

func (d *sidecarAskDriver) finish(streamErr error) {
	if d.meta == nil {
		if d.handshake != nil && d.handshake.decided() {
			return
		}
		if streamErr == nil {
			d.reject(freshSidecarError(codeWorkerUnavailable, "sidecar interact stream ended before turn_started"))
			return
		}
		d.reject(mapSidecarInteractError(streamErr))
		return
	}
	if d.terminal || d.s.sidecarStreamsClosed() {
		return
	}
	msg := "sidecar interact stream ended before terminal event"
	if streamErr != nil && strings.TrimSpace(streamErr.Error()) != "" {
		msg = streamErr.Error()
	}
	_ = d.s.emitSidecarEvent(d.meta.failedEvent(msg))
}

func mapPostHandshakeInteractEvent(
	ev nibclient.InteractEvent,
	meta *sidecarStreamMeta,
) (*runnerpkg.SidecarEvent, bool, error) {
	if meta == nil {
		return nil, false, nil
	}
	if ev.ErrorCode != "" && ev.EventType != "failed" {
		out := meta.failedEvent(interactErrorMessage(ev))
		return &out, true, nil
	}
	switch ev.EventType {
	case "session_closed":
		decoded, err := decodePostHandshakeEvent(ev.Payload)
		if err != nil {
			return nil, false, err
		}
		out := meta.merge(decoded, runnerpkg.SidecarEventSessionClosed)
		return &out, false, nil
	case "delta":
		decoded, err := decodePostHandshakeEvent(ev.Payload)
		if err != nil {
			return nil, false, err
		}
		out := meta.merge(decoded, runnerpkg.SidecarEventDelta)
		return &out, false, nil
	case "reasoning_delta":
		decoded, err := decodePostHandshakeEvent(ev.Payload)
		if err != nil {
			return nil, false, err
		}
		out := meta.merge(decoded, runnerpkg.SidecarEventReasoningDelta)
		return &out, false, nil
	case "tool_event":
		return mapPostHandshakeToolEvent(ev, meta)
	case "completed":
		decoded, err := decodePostHandshakeEvent(ev.Payload)
		if err != nil {
			return nil, false, err
		}
		out := meta.merge(decoded, runnerpkg.SidecarEventTurnCompleted)
		return &out, true, nil
	case "failed":
		return mapPostHandshakeFailedEvent(ev, meta)
	case "rejected":
		out := meta.failedEvent(interactErrorMessage(ev))
		return &out, true, nil
	default:
		return nil, false, nil
	}
}

func decodePostHandshakeEvent(raw json.RawMessage) (runnerpkg.SidecarEvent, error) {
	var ev runnerpkg.SidecarEvent
	if err := decodeOptionalSidecarEvent(raw, &ev); err != nil {
		return runnerpkg.SidecarEvent{}, err
	}
	return ev, nil
}

func interactErrorMessage(ev nibclient.InteractEvent) string {
	msg := strings.TrimSpace(ev.ErrorMessage)
	if msg != "" {
		return msg
	}
	if code := strings.TrimSpace(ev.ErrorCode); code != "" {
		return code
	}
	return "sidecar interaction failed"
}

func mapPostHandshakeToolEvent(ev nibclient.InteractEvent, meta *sidecarStreamMeta) (*runnerpkg.SidecarEvent, bool, error) {
	decoded, err := decodePostHandshakeEvent(ev.Payload)
	if err != nil {
		return nil, false, err
	}
	kind := decoded.Kind
	if kind == "" {
		kind = runnerpkg.SidecarEventToolStart
	}
	out := meta.merge(decoded, kind)
	return &out, false, nil
}

func mapPostHandshakeFailedEvent(ev nibclient.InteractEvent, meta *sidecarStreamMeta) (*runnerpkg.SidecarEvent, bool, error) {
	decoded, err := decodePostHandshakeEvent(ev.Payload)
	if err != nil {
		return nil, false, err
	}
	out := meta.merge(decoded, runnerpkg.SidecarEventTurnFailed)
	if strings.TrimSpace(out.Error) == "" {
		out.Error = strings.TrimSpace(ev.ErrorMessage)
	}
	if strings.TrimSpace(out.Error) == "" {
		out.Error = "sidecar turn failed"
	}
	return &out, true, nil
}

// handleSidecarAsk accepts one read-only sidecar turn on the owning worker daemon.
func (s *Server) handleSidecarAsk(w http.ResponseWriter, r *http.Request) {
	res := s.resolveSidecarTarget(r.Context(), chi.URLParam(r, "run_id"), decodeNodeIDParam(r))
	if res.code != "" {
		writeCodedJSONError(w, res.status, res.code, res.msg)
		return
	}
	if !res.servable {
		if res.nonWorker {
			writeCodedJSONError(w, http.StatusUnprocessableEntity, codeUnsupportedCapability,
				"sidecar ask is only available on a worker node")
			return
		}
		writeCodedJSONError(w, http.StatusConflict, codeNodeNotRunning,
			"node is not running with a live worker lease, so it cannot serve a sidecar turn")
		return
	}

	var body sidecarAskBody
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeOptionalSingleJSON(r.Body, &body); err != nil {
			writeCodedJSONError(w, http.StatusBadRequest, codeInvalidArgument, fmt.Sprintf("invalid json body: %v", err))
			return
		}
	}
	question, role, err := validateSidecarAskInput(body.Question, body.SessionRole)
	if err != nil {
		writeCodedJSONError(w, http.StatusBadRequest, codeInvalidArgument, err.Error())
		return
	}
	resp, err := s.sidecarAsk(r.Context(), res, runnerpkg.SidecarAskRequest{
		RunID:       res.target.runID,
		NodeAddr:    res.target.nodeAddr,
		Epoch:       res.target.epoch,
		Question:    question,
		LLMQuestion: strings.TrimSpace(body.LLMQuestion),
		SessionRole: role,
		Reset:       body.Reset,
	})
	if err != nil {
		writeSidecarBridgeError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, resp)
}

// handleSidecarGet returns the live capability and history projection of one node's sidecar.
func (s *Server) handleSidecarGet(w http.ResponseWriter, r *http.Request) {
	res := s.resolveSidecarTarget(r.Context(), chi.URLParam(r, "run_id"), decodeNodeIDParam(r))
	if res.code != "" {
		writeCodedJSONError(w, res.status, res.code, res.msg)
		return
	}
	resp, err := s.sidecarGet(r.Context(), res)
	if err != nil {
		writeSidecarBridgeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleSidecarReset tears the node's live sidecar session down. It is idempotent: a node without a
// live sidecar, a dead node and a non-worker node all answer 200 {"closed": false}.
func (s *Server) handleSidecarReset(w http.ResponseWriter, r *http.Request) {
	res := s.resolveSidecarTarget(r.Context(), chi.URLParam(r, "run_id"), decodeNodeIDParam(r))
	if res.code != "" {
		writeCodedJSONError(w, res.status, res.code, res.msg)
		return
	}
	resp, err := s.sidecarReset(r.Context(), res)
	if err != nil {
		writeSidecarBridgeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// emptySidecarGetResponse is the optimistic-empty projection of a node that cannot serve a sidecar:
// the caller learns the capability is absent instead of receiving an error it must special-case.
func emptySidecarGetResponse() runnerpkg.SidecarGetResponse {
	return runnerpkg.SidecarGetResponse{
		Running:   false,
		Supported: false,
		Roles:     []runnerpkg.SidecarSessionStatus{},
		Turns:     []runnerpkg.SidecarTurnRecord{},
	}
}
