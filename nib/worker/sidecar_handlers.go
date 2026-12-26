package worker

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

// Business error codes of the read-only sidecar control plane. They travel inside the successful
// JSON response envelope (error_code/error) so callers can distinguish them from transport errors.
const (
	sidecarCodeInvalidArgument = "INVALID_ARGUMENT"
	sidecarCodeSessionNotFound = "SESSION_NOT_FOUND"
	sidecarCodeNodeNotRunning  = "NODE_NOT_RUNNING"
	sidecarCodeUnsupported     = "UNSUPPORTED_CAPABILITY"
)

// sidecarAskRequest mirrors the frozen "sidecar_ask" Dapr invocation payload.
type sidecarAskRequest struct {
	RunID       string `json:"run_id"`
	NodeAddr    string `json:"node_addr"`
	Epoch       int64  `json:"epoch"`
	Question    string `json:"question"`
	LLMQuestion string `json:"llm_question,omitempty"`
	SessionRole string `json:"session_role,omitempty"`
	Reset       bool   `json:"reset,omitempty"`
}

type sidecarAskResponse struct {
	TurnID           string `json:"turn_id,omitempty"`
	SidecarSessionID string `json:"sidecar_session_id,omitempty"`
	SourceRole       string `json:"source_role,omitempty"`
	SourceSessionID  string `json:"source_session_id,omitempty"`
	ErrorCode        string `json:"error_code,omitempty"`
	Error            string `json:"error,omitempty"`
}

type sidecarSessionStatus struct {
	SessionID           string `json:"session_id"`
	Role                string `json:"role"`
	SupportsSessionFork bool   `json:"supports_session_fork"`
	Active              bool   `json:"active"`
}

type sidecarGetRequest struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    int64  `json:"epoch"`
}

type sidecarGetResponse struct {
	Running    bool                   `json:"running"`
	Supported  bool                   `json:"supported"`
	SessionID  string                 `json:"session_id,omitempty"`
	ActiveRole string                 `json:"active_role,omitempty"`
	Roles      []sidecarSessionStatus `json:"roles"`
	ErrorCode  string                 `json:"error_code,omitempty"`
	Error      string                 `json:"error,omitempty"`
}

type sidecarResetRequest struct {
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Epoch    int64  `json:"epoch"`
}

type sidecarResetResponse struct {
	Closed    bool   `json:"closed"`
	ErrorCode string `json:"error_code,omitempty"`
	Error     string `json:"error,omitempty"`
}

var errSidecarNoSession = errors.New("no live session registered")

// sidecarRegistryFor resolves the active task owned by the given run/node (and epoch, when set)
// and returns its live session registry. The registry itself may be nil while a task starts up.
func (w *TaskWorker) sidecarRegistryFor(runID, nodeAddr string, epoch int64) (*executor.SessionRegistry, bool) {
	if w == nil {
		return nil, false
	}
	runID = strings.TrimSpace(runID)
	nodeAddr = strings.TrimSpace(nodeAddr)
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, key := range slices.Sorted(maps.Keys(w.active)) {
		act := w.active[key]
		if act == nil || act.phase != domain.PhaseRunning || act.fenced {
			continue
		}
		owner := act.assign.Spec.Owner
		if strings.TrimSpace(owner.ID) != runID {
			continue
		}
		if !sidecarOwnerMatchesNode(owner.SubID, nodeAddr) {
			continue
		}
		if epoch > 0 {
			genEpoch, ok := sidecarEpochFromGeneration(act.assign.Generation)
			if !ok || genEpoch != epoch {
				continue
			}
		}
		return act.sessions, true
	}
	return nil, false
}

func sidecarOwnerMatchesNode(subID, nodeAddr string) bool {
	subID = strings.TrimSpace(subID)
	nodeAddr = strings.TrimSpace(nodeAddr)
	if subID == "" || nodeAddr == "" {
		return false
	}
	return subID == nodeAddr
}

func resolveSidecarSession(registry *executor.SessionRegistry, role string) (executor.SessionRegistration, error) {
	if registry == nil {
		return executor.SessionRegistration{}, errSidecarNoSession
	}
	role = strings.TrimSpace(role)
	if role == "" {
		role = strings.TrimSpace(registry.ActiveRole())
	}
	if role == "" {
		snapshot := registry.Snapshot()
		if len(snapshot) > 0 {
			return snapshot[0], nil
		}
		return executor.SessionRegistration{}, errSidecarNoSession
	}
	return registry.Resolve(role)
}

func (w *TaskWorker) hasLiveSidecarOpener() bool {
	if w == nil || w.sidecar == nil {
		return false
	}
	_, closed := w.sidecar.opener.(closedSidecarOpener)
	return !closed
}

func (w *TaskWorker) handleSidecarAsk(wr http.ResponseWriter, r *http.Request) {
	if !w.hasLiveSidecarOpener() {
		w.statelessSidecarAsk(wr, r)
		return
	}
	var req SidecarAskRequest
	if !decodeJSON(wr, r, &req) {
		return
	}
	if err := validateSidecarIdentity(req.RunID, req.NodeAddr); err != nil {
		writeJSON(wr, http.StatusOK, sidecarAskEnvelope(err))
		return
	}
	resp, err := w.sidecar.Ask(r.Context(), req)
	if err != nil {
		writeJSON(wr, http.StatusOK, sidecarAskEnvelope(err))
		return
	}
	writeJSON(wr, http.StatusOK, resp)
}

func (w *TaskWorker) handleSidecarGet(wr http.ResponseWriter, r *http.Request) {
	if !w.hasLiveSidecarOpener() {
		w.statelessSidecarGet(wr, r)
		return
	}
	var req SidecarGetRequest
	if !decodeJSON(wr, r, &req) {
		return
	}
	if err := validateSidecarIdentity(req.RunID, req.NodeAddr); err != nil {
		writeJSON(wr, http.StatusOK, sidecarGetEnvelope(err))
		return
	}
	resp, err := w.sidecar.Get(r.Context(), req)
	if err != nil {
		writeJSON(wr, http.StatusOK, sidecarGetEnvelope(err))
		return
	}
	writeJSON(wr, http.StatusOK, resp)
}

func (w *TaskWorker) handleSidecarReset(wr http.ResponseWriter, r *http.Request) {
	if !w.hasLiveSidecarOpener() {
		w.statelessSidecarReset(wr, r)
		return
	}
	var req SidecarResetRequest
	if !decodeJSON(wr, r, &req) {
		return
	}
	if err := validateSidecarIdentity(req.RunID, req.NodeAddr); err != nil {
		writeJSON(wr, http.StatusOK, sidecarResetEnvelope(err))
		return
	}
	resp, err := w.sidecar.Reset(r.Context(), req)
	if err != nil {
		writeJSON(wr, http.StatusOK, sidecarResetEnvelope(err))
		return
	}
	writeJSON(wr, http.StatusOK, resp)
}

func validateSidecarIdentity(runID, nodeAddr string) error {
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" {
		return NewSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "run_id and node_addr are required")
	}
	return nil
}

func sidecarAskEnvelope(err error) sidecarAskResponse {
	code, message := sidecarErrorCode(err)
	return sidecarAskResponse{ErrorCode: code, Error: message}
}

func sidecarGetEnvelope(err error) sidecarGetResponse {
	code, message := sidecarErrorCode(err)
	return sidecarGetResponse{Roles: []sidecarSessionStatus{}, ErrorCode: code, Error: message}
}

func sidecarResetEnvelope(err error) sidecarResetResponse {
	code, message := sidecarErrorCode(err)
	return sidecarResetResponse{ErrorCode: code, Error: message}
}

func (w *TaskWorker) statelessSidecarAsk(wr http.ResponseWriter, r *http.Request) {
	var req sidecarAskRequest
	if !decodeJSON(wr, r, &req) {
		return
	}
	if strings.TrimSpace(req.RunID) == "" || strings.TrimSpace(req.NodeAddr) == "" || strings.TrimSpace(req.Question) == "" {
		writeJSON(wr, http.StatusOK, sidecarAskResponse{
			ErrorCode: sidecarCodeInvalidArgument,
			Error:     "run_id, node_addr and question are required",
		})
		return
	}
	registry, ok := w.sidecarRegistryFor(req.RunID, req.NodeAddr, req.Epoch)
	if !ok {
		writeJSON(wr, http.StatusOK, sidecarAskResponse{
			ErrorCode: sidecarCodeNodeNotRunning,
			Error:     "node is not running on this worker",
		})
		return
	}
	reg, err := resolveSidecarSession(registry, req.SessionRole)
	if err != nil {
		writeJSON(wr, http.StatusOK, sidecarAskResponse{
			ErrorCode: sidecarCodeSessionNotFound,
			Error:     err.Error(),
		})
		return
	}
	if !reg.SupportsSessionFork {
		writeJSON(wr, http.StatusOK, sidecarAskResponse{
			ErrorCode: sidecarCodeUnsupported,
			Error:     "session does not support native fork",
		})
		return
	}
	writeJSON(wr, http.StatusOK, sidecarAskResponse{
		TurnID:           "sturn-" + uuid.NewString(),
		SidecarSessionID: "sidecar-" + uuid.NewString(),
		SourceRole:       reg.Role,
		SourceSessionID:  reg.SessionID,
	})
}

func (w *TaskWorker) statelessSidecarGet(wr http.ResponseWriter, r *http.Request) {
	var req sidecarGetRequest
	if !decodeJSON(wr, r, &req) {
		return
	}
	if strings.TrimSpace(req.RunID) == "" || strings.TrimSpace(req.NodeAddr) == "" {
		writeJSON(wr, http.StatusOK, sidecarGetResponse{
			Running:   false,
			Supported: false,
			Roles:     []sidecarSessionStatus{},
			ErrorCode: sidecarCodeInvalidArgument,
			Error:     "run_id and node_addr are required",
		})
		return
	}
	registry, ok := w.sidecarRegistryFor(req.RunID, req.NodeAddr, req.Epoch)
	if !ok {
		writeJSON(wr, http.StatusOK, sidecarGetResponse{
			Running:   false,
			Supported: false,
			Roles:     []sidecarSessionStatus{},
		})
		return
	}
	resp := sidecarGetResponse{
		Running: true,
		Roles:   []sidecarSessionStatus{},
	}
	if registry == nil {
		writeJSON(wr, http.StatusOK, resp)
		return
	}
	activeRole := strings.TrimSpace(registry.ActiveRole())
	resp.ActiveRole = activeRole
	for _, reg := range registry.Snapshot() {
		active := activeRole != "" && reg.Role == activeRole
		if active && resp.SessionID == "" {
			resp.SessionID = reg.SessionID
		}
		if reg.SupportsSessionFork {
			resp.Supported = true
		}
		resp.Roles = append(resp.Roles, sidecarSessionStatus{
			SessionID:           reg.SessionID,
			Role:                reg.Role,
			SupportsSessionFork: reg.SupportsSessionFork,
			Active:              active,
		})
	}
	if resp.SessionID == "" && activeRole != "" {
		if reg, err := registry.Resolve(activeRole); err == nil {
			resp.SessionID = reg.SessionID
		}
	}
	writeJSON(wr, http.StatusOK, resp)
}

func (w *TaskWorker) statelessSidecarReset(wr http.ResponseWriter, r *http.Request) {
	var req sidecarResetRequest
	if !decodeJSON(wr, r, &req) {
		return
	}
	if strings.TrimSpace(req.RunID) == "" || strings.TrimSpace(req.NodeAddr) == "" {
		writeJSON(wr, http.StatusOK, sidecarResetResponse{
			ErrorCode: sidecarCodeInvalidArgument,
			Error:     "run_id and node_addr are required",
		})
		return
	}
	registry, ok := w.sidecarRegistryFor(req.RunID, req.NodeAddr, req.Epoch)
	writeJSON(wr, http.StatusOK, sidecarResetResponse{Closed: ok && registry != nil})
}
