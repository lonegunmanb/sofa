package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	runnerpkg "github.com/lonegunmanb/sofa/internal/worker/runner"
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
// node address plus the leased worker app id and epoch the NodeActor currently reports.
type sidecarTarget struct {
	runID       string
	nodeAddr    string
	workerAppID string
	epoch       int64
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
	epoch := clampEpochToInt64(resp.Generation)
	if epoch == 0 {
		epoch = clampEpochToInt64(sum.CurrentEpoch)
	}
	if epoch == 0 {
		return sidecarResolution{}
	}
	return sidecarResolution{
		servable: true,
		target: &sidecarTarget{
			runID:       runID,
			nodeAddr:    canonical,
			workerAppID: workerAppID,
			epoch:       epoch,
		},
	}
}

// decodeSidecarError maps a sidecar RPC failure onto the frozen HTTP contract. A *SidecarRPCError is
// a business rejection carried inside a successful RPC; anything else is a transport failure and can
// only mean the owning worker daemon is unreachable.
func decodeSidecarError(w http.ResponseWriter, err error) {
	var rpcErr *runnerpkg.SidecarRPCError
	if !errors.As(err, &rpcErr) {
		writeCodedJSONError(w, http.StatusServiceUnavailable, codeWorkerUnavailable, err.Error())
		return
	}
	msg := rpcErr.Message
	if strings.TrimSpace(msg) == "" {
		msg = rpcErr.Error()
	}
	switch rpcErr.Code {
	case runnerpkg.SidecarErrorInvalidArgument:
		writeCodedJSONError(w, http.StatusBadRequest, codeInvalidArgument, msg)
	case runnerpkg.SidecarErrorSessionNotFound:
		writeCodedJSONError(w, http.StatusNotFound, codeSessionNotFound, msg)
	case runnerpkg.SidecarErrorNodeNotRunning:
		writeCodedJSONError(w, http.StatusConflict, codeNodeNotRunning, msg)
	case runnerpkg.SidecarErrorBusy:
		writeCodedJSONError(w, http.StatusConflict, codeSidecarBusy, msg)
	case runnerpkg.SidecarErrorUnsupported:
		writeCodedJSONError(w, http.StatusUnprocessableEntity, codeUnsupportedCapability, msg)
	default:
		writeCodedJSONError(w, http.StatusServiceUnavailable, codeWorkerUnavailable, msg)
	}
}

// sidecarAskBody is the request body of POST .../sidecar-ask.
type sidecarAskBody struct {
	Question    string `json:"question"`
	LLMQuestion string `json:"llm_question"`
	SessionRole string `json:"session_role"`
	Reset       bool   `json:"reset"`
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
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeCodedJSONError(w, http.StatusBadRequest, codeInvalidArgument, fmt.Sprintf("invalid json body: %v", err))
			return
		}
	}
	question := strings.TrimSpace(body.Question)
	if question == "" {
		writeCodedJSONError(w, http.StatusBadRequest, codeInvalidArgument, "question is required")
		return
	}
	role := strings.ToLower(strings.TrimSpace(body.SessionRole))
	if role != "" && role != runnerpkg.SidecarRoleWork && role != runnerpkg.SidecarRoleQC {
		writeCodedJSONError(w, http.StatusBadRequest, codeInvalidArgument,
			fmt.Sprintf("session_role must be empty, %q or %q", runnerpkg.SidecarRoleWork, runnerpkg.SidecarRoleQC))
		return
	}

	resp, err := s.cfg.Backend.SidecarAsk(r.Context(), res.target.workerAppID, runnerpkg.SidecarAskRequest{
		RunID:       res.target.runID,
		NodeAddr:    res.target.nodeAddr,
		Epoch:       res.target.epoch,
		Question:    question,
		LLMQuestion: strings.TrimSpace(body.LLMQuestion),
		SessionRole: role,
		Reset:       body.Reset,
	})
	if err != nil {
		decodeSidecarError(w, err)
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
	if !res.servable {
		writeJSON(w, http.StatusOK, emptySidecarGetResponse())
		return
	}
	resp, err := s.cfg.Backend.SidecarGet(r.Context(), res.target.workerAppID, runnerpkg.SidecarGetRequest{
		RunID:    res.target.runID,
		NodeAddr: res.target.nodeAddr,
		Epoch:    res.target.epoch,
	})
	if err != nil {
		decodeSidecarError(w, err)
		return
	}
	if resp.Roles == nil {
		resp.Roles = []runnerpkg.SidecarSessionStatus{}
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
	if !res.servable {
		writeJSON(w, http.StatusOK, runnerpkg.SidecarResetResponse{Closed: false})
		return
	}
	resp, err := s.cfg.Backend.SidecarReset(r.Context(), res.target.workerAppID, runnerpkg.SidecarResetRequest{
		RunID:    res.target.runID,
		NodeAddr: res.target.nodeAddr,
		Epoch:    res.target.epoch,
	})
	if err != nil {
		decodeSidecarError(w, err)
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
