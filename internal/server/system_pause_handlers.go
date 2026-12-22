package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
)

const systemPauseEventsTopic = run.DefaultSystemEventsTopic

// systemPausedAdmissionError carries the durable pause summary from a late admission re-check so
// callers can render the 409 SYSTEM_PAUSED payload with the configured reason.
type systemPausedAdmissionError struct {
	Resp *run.SystemPauseResp
}

func (e *systemPausedAdmissionError) Error() string {
	return "system is globally paused; resume the system before starting or resuming runs"
}

func (e *systemPausedAdmissionError) Unwrap() error { return run.ErrSystemPaused }

// errSystemPauseGateRead marks a failed durable pause-state read during late admission checks so
// callers map it to 503 instead of a generic 400.
var errSystemPauseGateRead = errors.New("system pause gate read failed")

// decisionResumeAdmissionTimeout bounds one serialized Operator admission round trip taken while
// answering a decision card, so a stuck Operator cannot stall the decision response indefinitely.
const decisionResumeAdmissionTimeout = 5 * time.Second

// errSchedulingAdmissionUnsupported reports that a caching wrapper could not delegate admission
// because its inner backend does not implement SchedulingAdmissionBackend.
var errSchedulingAdmissionUnsupported = errors.New("server: scheduling admission extension unsupported")

// beginDecisionResumeAdmission asks OperatorActor for a scheduling admission lease before a
// decision-triggered task resume. A denied or unreadable gate returns admitted=false so the
// caller keeps the decision answer durable and skips the direct nib resume. Backends without the
// extension fall back to the durable pause status read.
func (s *Server) beginDecisionResumeAdmission(ctx context.Context, runID string) (string, bool) {
	if s.cfg.Backend == nil {
		return "", true
	}
	if gate, ok := s.cfg.Backend.(SchedulingAdmissionBackend); ok {
		admitCtx, cancel := context.WithTimeout(ctx, decisionResumeAdmissionTimeout)
		resp, err := gate.BeginSchedulingAdmission(admitCtx, &run.BeginSchedulingAdmissionReq{RunID: runID})
		cancel()
		if err == nil {
			if resp == nil || !resp.Granted {
				return "", false
			}
			return resp.LeaseID, true
		}
		if !errors.Is(err, errSchedulingAdmissionUnsupported) {
			return "", false
		}
	}
	_, paused, err := s.rejectIfSystemPaused(ctx)
	if err != nil || paused {
		return "", false
	}
	return "", true
}

// endDecisionResumeAdmission releases an admission lease best-effort. A failed release is covered
// by the Operator's bounded lease TTL and the durable pause finalize reminder.
func (s *Server) endDecisionResumeAdmission(ctx context.Context, leaseID string) {
	if strings.TrimSpace(leaseID) == "" || s.cfg.Backend == nil {
		return
	}
	gate, ok := s.cfg.Backend.(SchedulingAdmissionBackend)
	if !ok {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), decisionResumeAdmissionTimeout)
	defer cancel()
	_, _ = gate.EndSchedulingAdmission(releaseCtx, &run.EndSchedulingAdmissionReq{LeaseID: leaseID})
}

// rejectIfSystemPaused reports whether the durable global pause lock is active. A status read
// failure is surfaced as an error so callers fail closed instead of admitting work while the
// durable gate is unreadable.
func (s *Server) rejectIfSystemPaused(ctx context.Context) (*run.SystemPauseResp, bool, error) {
	if s.cfg.Backend == nil {
		return nil, false, nil
	}
	resp, err := s.cfg.Backend.GetSystemPauseStatus(ctx)
	if err != nil {
		return nil, false, err
	}
	if resp == nil || !resp.Paused {
		return nil, false, nil
	}
	return resp, true, nil
}

func systemPausedPayload(resp *run.SystemPauseResp) map[string]any {
	message := "system is globally paused; resume the system before starting or resuming runs"
	if resp != nil && strings.TrimSpace(resp.Reason) != "" {
		message = fmt.Sprintf("system is globally paused (%s); resume the system first", strings.TrimSpace(resp.Reason))
	}
	return map[string]any{
		"error":      message,
		"error_code": run.ErrCodeSystemPaused,
	}
}

func (s *Server) handleGetSystemPause(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Backend == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "server backend unavailable")
		return
	}
	resp, err := s.cfg.Backend.GetSystemPauseStatus(r.Context())
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	// Reconcile the durable registry latch from the authoritative Operator generation so a latch
	// write that failed during an outage is repaired on the next status read or dashboard reload.
	if resp != nil && resp.Generation > 0 {
		s.reconcileRegistryEmergencyStop(r.Context(), resp.EStop && resp.Paused, resp.Reason, resp.Generation, resp)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSystemPause(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Backend == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "server backend unavailable")
		return
	}
	req, ok := parseSystemPauseRequest(w, r)
	if !ok {
		return
	}
	resp, err := s.cfg.Backend.SystemPause(r.Context(), &req)
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	if resp != nil && resp.ErrorCode != "" {
		if resp.ErrorCode == run.ErrCodeInvalidInput {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":      resp.ErrorMessage,
				"error_code": resp.ErrorCode,
			})
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":      resp.ErrorMessage,
			"error_code": resp.ErrorCode,
		})
		return
	}
	s.publishSystemPauseChanged(resp)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSystemResume(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Backend == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "server backend unavailable")
		return
	}
	resp, err := s.cfg.Backend.SystemResume(r.Context(), &run.SystemResumeReq{})
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	var generation uint64
	if resp != nil {
		generation = resp.Generation
	}
	s.reconcileRegistryEmergencyStop(r.Context(), false, "", generation, resp)
	s.publishSystemPauseChanged(resp)
	writeJSON(w, http.StatusOK, resp)
}

func parseSystemPauseRequest(w http.ResponseWriter, r *http.Request) (run.SystemPauseReq, bool) {
	const unsupportedMode = "pause mode is no longer supported; use grace_seconds or immediate"
	var req run.SystemPauseReq
	var q url.Values
	if r.URL != nil {
		parsed, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid query: %v", err))
			return req, false
		}
		q = parsed
	}
	if q.Has("mode") {
		writeJSONError(w, http.StatusBadRequest, unsupportedMode)
		return req, false
	}
	var body struct {
		Reason       string `json:"reason"`
		GraceSeconds *int   `json:"grace_seconds"`
		Immediate    bool   `json:"immediate"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			message := fmt.Sprintf("invalid json body: %v", err)
			if strings.Contains(err.Error(), `unknown field "mode"`) {
				message = unsupportedMode
			}
			writeJSONError(w, http.StatusBadRequest, message)
			return req, false
		}
	}
	if q != nil {
		if q.Has("grace_seconds") {
			raw := q.Get("grace_seconds")
			parsed, err := strconv.Atoi(raw)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid grace_seconds %q", raw))
				return req, false
			}
			body.GraceSeconds = &parsed
		}
		if q.Has("immediate") {
			raw := q.Get("immediate")
			parsed, err := strconv.ParseBool(raw)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid immediate %q", raw))
				return req, false
			}
			body.Immediate = parsed
		}
		if q.Has("reason") {
			body.Reason = q.Get("reason")
		}
	}
	if body.GraceSeconds != nil && *body.GraceSeconds <= 0 {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid grace_seconds %d (must be > 0)", *body.GraceSeconds))
		return req, false
	}
	if body.Immediate && body.GraceSeconds != nil {
		writeJSONError(w, http.StatusBadRequest, "immediate and grace_seconds are mutually exclusive")
		return req, false
	}
	req.Reason = body.Reason
	req.GraceSeconds = body.GraceSeconds
	req.Immediate = body.Immediate
	return req, true
}

func (s *Server) publishSystemPauseChanged(resp *run.SystemPauseResp) {
	if s.hub == nil || resp == nil {
		return
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return
	}
	s.hub.Publish(WSEvent{
		Topic:     systemPauseEventsTopic,
		Type:      "system_pause_changed",
		Timestamp: time.Now().UTC(),
		Payload:   raw,
	})
}
