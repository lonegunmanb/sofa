package server

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
)

// Stable machine-readable REST error codes for run lifecycle and control-plane conflicts.
// Existing clients that only inspect the human-readable "error" field remain fully compatible.
const (
	RESTErrCodeSystemPaused          = run.ErrCodeSystemPaused
	RESTErrCodeRunAlreadyExists      = run.ErrCodeRunAlreadyExists
	RESTErrCodeIdempotencyConflict   = run.ErrCodeIdempotencyConflict
	RESTErrCodeStaleGeneration       = run.ErrCodeStaleGeneration
	RESTErrCodeInvalidState          = run.ErrCodeInvalidState
	RESTErrCodeConfigConflict        = run.ErrCodeConfigConflict
	RESTErrCodeCheckpointUnavailable = run.ErrCodeCheckpointUnavailable

	// Additional stable codes used by existing run/control-plane paths.
	RESTErrCodeNotFound              = run.ErrCodeNotFound
	RESTErrCodeInvalidInput          = run.ErrCodeInvalidInput
	RESTErrCodeNoCheckpoint          = run.ErrCodeNoCheckpoint
	RESTErrCodeGatekeeperUnverified  = run.ErrCodeGatekeeperUnverified
	RESTErrCodeResumeTransient       = run.ErrCodeResumeTransient
	RESTErrCodeForceSucceedTransient = run.ErrCodeForceSucceedTransient
	RESTErrCodeResumeBoardPersist    = "RESUME_BOARD_PERSIST_FAILED"
)

// restErrorEnvelope is the unified structured REST error payload. The legacy "error" string is
// always present; machine-readable fields are additive and omitted when unclassified.
type restErrorEnvelope struct {
	Error                  string         `json:"error"`
	Code                   string         `json:"code,omitempty"`
	ErrorCode              string         `json:"error_code,omitempty"`
	Retryable              *bool          `json:"retryable,omitempty"`
	ExpectedGeneration     *uint64        `json:"expected_generation,omitempty"`
	ActualGeneration       *uint64        `json:"actual_generation,omitempty"`
	ExpectedRevision       *uint64        `json:"expected_revision,omitempty"`
	ActualRevision         *uint64        `json:"actual_revision,omitempty"`
	ExpectedControlVersion *uint64        `json:"expected_control_version,omitempty"`
	ActualControlVersion   *uint64        `json:"actual_control_version,omitempty"`
	ExpectedStatus         string         `json:"expected_status,omitempty"`
	ActualStatus           string         `json:"actual_status,omitempty"`
	RunID                  string         `json:"run_id,omitempty"`
	NodeID                 string         `json:"node_id,omitempty"`
	NodeAddr               string         `json:"node_addr,omitempty"`
	Extra                  map[string]any `json:"-"`
}

func (e restErrorEnvelope) payload() map[string]any {
	payload := map[string]any{"error": e.Error}
	if e.Code != "" {
		payload["code"] = e.Code
	}
	if e.ErrorCode != "" {
		payload["error_code"] = e.ErrorCode
	}
	if e.Retryable != nil {
		payload["retryable"] = *e.Retryable
	}
	if e.ExpectedGeneration != nil {
		payload["expected_generation"] = *e.ExpectedGeneration
	}
	if e.ActualGeneration != nil {
		payload["actual_generation"] = *e.ActualGeneration
	}
	if e.ExpectedRevision != nil {
		payload["expected_revision"] = *e.ExpectedRevision
	}
	if e.ActualRevision != nil {
		payload["actual_revision"] = *e.ActualRevision
	}
	if e.ExpectedControlVersion != nil {
		payload["expected_control_version"] = *e.ExpectedControlVersion
	}
	if e.ActualControlVersion != nil {
		payload["actual_control_version"] = *e.ActualControlVersion
	}
	if e.ExpectedStatus != "" {
		payload["expected_status"] = e.ExpectedStatus
	}
	if e.ActualStatus != "" {
		payload["actual_status"] = e.ActualStatus
	}
	if e.RunID != "" {
		payload["run_id"] = e.RunID
	}
	if e.NodeID != "" {
		payload["node_id"] = e.NodeID
	}
	if e.NodeAddr != "" {
		payload["node_addr"] = e.NodeAddr
	}
	for k, v := range e.Extra {
		if _, exists := payload[k]; !exists {
			payload[k] = v
		}
	}
	return payload
}

// restErrorOptions carries the optional structured fields of a REST error response.
type restErrorOptions struct {
	Code                   string
	ErrorCode              string
	Retryable              *bool
	ExpectedGeneration     *uint64
	ActualGeneration       *uint64
	ExpectedRevision       *uint64
	ActualRevision         *uint64
	ExpectedControlVersion *uint64
	ActualControlVersion   *uint64
	ExpectedStatus         string
	ActualStatus           string
	RunID                  string
	NodeID                 string
	NodeAddr               string
	Extra                  map[string]any
}

func boolPtr(v bool) *bool       { return &v }
func uint64Ptr(v uint64) *uint64 { return &v }

func restErrorPayload(message string, opts restErrorOptions) map[string]any {
	return restErrorEnvelope{
		Error:                  message,
		Code:                   opts.Code,
		ErrorCode:              opts.ErrorCode,
		Retryable:              opts.Retryable,
		ExpectedGeneration:     opts.ExpectedGeneration,
		ActualGeneration:       opts.ActualGeneration,
		ExpectedRevision:       opts.ExpectedRevision,
		ActualRevision:         opts.ActualRevision,
		ExpectedControlVersion: opts.ExpectedControlVersion,
		ActualControlVersion:   opts.ActualControlVersion,
		ExpectedStatus:         opts.ExpectedStatus,
		ActualStatus:           opts.ActualStatus,
		RunID:                  opts.RunID,
		NodeID:                 opts.NodeID,
		NodeAddr:               opts.NodeAddr,
		Extra:                  opts.Extra,
	}.payload()
}

func writeRESTError(w http.ResponseWriter, status int, message string, opts restErrorOptions) {
	writeJSON(w, status, restErrorPayload(message, opts))
}

func restErrorOptionsForRun(code, legacyCode string, retryable bool, meta *run.ErrorMeta) restErrorOptions {
	resolved := strings.TrimSpace(code)
	legacy := strings.TrimSpace(legacyCode)
	if resolved == "" {
		resolved = run.StableCodeForLegacy(legacy)
	}
	if resolved == "" && legacy == run.ErrCodeConflict {
		resolved = run.ErrCodeInvalidState
	}
	opts := restErrorOptions{
		Code:      resolved,
		ErrorCode: legacy,
		Retryable: boolPtr(retryable),
	}
	if meta != nil {
		if meta.Retryable != nil {
			retryable = *meta.Retryable
			opts.Retryable = boolPtr(retryable)
		}
		opts.ExpectedGeneration = meta.ExpectedGeneration
		opts.ActualGeneration = meta.ActualGeneration
		opts.ExpectedRevision = meta.ExpectedRevision
		opts.ActualRevision = meta.ActualRevision
		opts.ExpectedControlVersion = meta.ExpectedControlVersion
		opts.ActualControlVersion = meta.ActualControlVersion
		opts.ExpectedStatus = meta.ExpectedStatus
		opts.ActualStatus = meta.ActualStatus
		opts.RunID = meta.RunID
		opts.NodeAddr = meta.NodeAddr
	}
	return opts
}

func runErrorHTTPStatus(code, legacyCode string, retryable bool) int {
	switch code {
	case run.ErrCodeSystemPaused, run.ErrCodeRunAlreadyExists, run.ErrCodeIdempotencyConflict,
		run.ErrCodeStaleGeneration, run.ErrCodeInvalidState, run.ErrCodeConfigConflict:
		return http.StatusConflict
	case run.ErrCodeCheckpointUnavailable:
		if retryable {
			return http.StatusServiceUnavailable
		}
		return http.StatusConflict
	case run.ErrCodeInvalidInput:
		return http.StatusBadRequest
	case run.ErrCodeNotFound:
		return http.StatusNotFound
	case run.ErrCodeGatekeeperUnverified:
		return http.StatusConflict
	case RESTErrCodeResumeBoardPersist:
		return http.StatusServiceUnavailable
	}
	switch legacyCode {
	case run.ErrCodeNotFound:
		return http.StatusNotFound
	case run.ErrCodeConflict, run.ErrCodeNoCheckpoint, run.ErrCodeSystemPaused,
		run.ErrCodeGatekeeperUnverified, run.ErrCodeInvalidState:
		return http.StatusConflict
	case run.ErrCodeResumeTransient, run.ErrCodeForceSucceedTransient:
		return http.StatusServiceUnavailable
	case run.ErrCodeInvalidInput:
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// classifyRunError maps domain, config, and structured CodedError values onto the unified REST
// contract. It returns ok=false only for unclassified internal failures, which keep the legacy
// bare {"error": "..."} envelope.
func classifyRunError(err error) (int, restErrorOptions, bool) {
	if err == nil {
		return 0, restErrorOptions{}, false
	}
	var coded *run.CodedError
	if errors.As(err, &coded) {
		code := strings.TrimSpace(coded.Code)
		if code == "" {
			code = run.StableCodeForLegacy(coded.LegacyCode)
		}
		if code == "" && strings.TrimSpace(coded.LegacyCode) == run.ErrCodeConflict {
			code = run.ErrCodeInvalidState
		}
		retryable := coded.Retryable
		if coded.Meta.Retryable != nil {
			retryable = *coded.Meta.Retryable
		}
		status := runErrorHTTPStatus(code, coded.LegacyCode, retryable)
		opts := restErrorOptionsForRun(code, coded.LegacyCode, retryable, &coded.Meta)
		return status, opts, true
	}
	conflict := func(code, legacy string, retryable bool) (int, restErrorOptions, bool) {
		opts := restErrorOptionsForRun(code, legacy, retryable, nil)
		return runErrorHTTPStatus(code, legacy, retryable), opts, true
	}
	switch {
	case errors.Is(err, run.ErrSystemPaused):
		return conflict(run.ErrCodeSystemPaused, run.ErrCodeSystemPaused, true)
	case errors.Is(err, config.ErrKindConflict):
		return conflict(run.ErrCodeConfigConflict, "", false)
	case errors.Is(err, run.ErrRunAlreadyExists):
		return conflict(run.ErrCodeRunAlreadyExists, "", false)
	case errors.Is(err, run.ErrIdempotencyConflict):
		return conflict(run.ErrCodeIdempotencyConflict, "", false)
	case errors.Is(err, run.ErrStaleGeneration):
		return conflict(run.ErrCodeStaleGeneration, "", true)
	case errors.Is(err, run.ErrInvalidState):
		return conflict(run.ErrCodeInvalidState, "", false)
	case errors.Is(err, run.ErrNoCheckpoint):
		return conflict(run.ErrCodeCheckpointUnavailable, run.ErrCodeNoCheckpoint, false)
	case errors.Is(err, run.ErrResumeLookupTransient):
		return conflict(run.ErrCodeCheckpointUnavailable, run.ErrCodeResumeTransient, true)
	case errors.Is(err, run.ErrForceSucceedLookupTransient):
		return conflict(run.ErrCodeCheckpointUnavailable, run.ErrCodeForceSucceedTransient, true)
	case errors.Is(err, run.ErrCheckpointUnavailable):
		return conflict(run.ErrCodeCheckpointUnavailable, "", false)
	case errors.Is(err, run.ErrGatekeeperUnverified):
		return conflict(run.ErrCodeGatekeeperUnverified, run.ErrCodeGatekeeperUnverified, false)
	case errors.Is(err, errResumeBoardPersist):
		return conflict(RESTErrCodeResumeBoardPersist, RESTErrCodeResumeBoardPersist, true)
	case errors.Is(err, run.ErrRunNotFound), errors.Is(err, run.ErrNodeNotFound):
		return conflict(run.ErrCodeNotFound, "", false)
	case errors.Is(err, run.ErrInvalidInput),
		errors.Is(err, config.ErrInvalidKeyName),
		errors.Is(err, config.ErrInvalidScope),
		errors.Is(err, config.ErrInvalidVarValue):
		return conflict(run.ErrCodeInvalidInput, "", false)
	case errors.Is(err, run.ErrRunConflict):
		return conflict(run.ErrCodeInvalidState, "", false)
	case errors.Is(err, errSystemPauseGateRead):
		return http.StatusServiceUnavailable, restErrorOptions{Retryable: boolPtr(true)}, true
	default:
		return 0, restErrorOptions{}, false
	}
}

func decodeRunBackendError(w http.ResponseWriter, err error) {
	var pausedErr *systemPausedAdmissionError
	if errors.As(err, &pausedErr) {
		writeJSON(w, http.StatusConflict, systemPausedPayload(pausedErr.Resp))
		return
	}
	if errors.Is(err, run.ErrSystemPaused) {
		writeJSON(w, http.StatusConflict, systemPausedPayload(nil))
		return
	}
	if status, opts, ok := classifyRunError(err); ok {
		writeRESTError(w, status, err.Error(), opts)
		return
	}
	slog.Error("unexpected run backend error", "error", err)
	writeJSONError(w, http.StatusInternalServerError, err.Error())
}

// runBackendAPIError maps a run backend failure onto the REST contract, preserving the typed cause so
// the MCP port can react to it.
func runBackendAPIError(err error) *apiError {
	var pausedErr *systemPausedAdmissionError
	if errors.As(err, &pausedErr) {
		return &apiError{Status: http.StatusConflict, Payload: systemPausedPayload(pausedErr.Resp), Cause: err}
	}
	if errors.Is(err, run.ErrSystemPaused) {
		return &apiError{Status: http.StatusConflict, Payload: systemPausedPayload(nil), Cause: err}
	}
	if status, opts, ok := classifyRunError(err); ok {
		return &apiError{Status: status, Payload: restErrorPayload(err.Error(), opts), Cause: err}
	}
	return &apiError{Status: http.StatusInternalServerError, Payload: errorPayload(err.Error()), Cause: err}
}

// varsBackendAPIError maps a variable/config backend failure onto the REST contract.
func varsBackendAPIError(err error) *apiError { return runBackendAPIError(err) }

// writeRunRespError translates a structured Actor response error (legacy ErrorCode plus optional
// StableCode/ErrorMeta) into the unified REST envelope.
func writeRunRespError(w http.ResponseWriter, legacyCode, stableCode, message string, meta *run.ErrorMeta, fallbackMessage string) bool {
	if strings.TrimSpace(legacyCode) == "" && strings.TrimSpace(stableCode) == "" {
		return false
	}
	decoded := run.DecodeRunError(stableCode, legacyCode, message, errorMetaValue(meta))
	if message == "" && fallbackMessage != "" {
		message = fallbackMessage
	}
	status, opts, ok := classifyRunError(decoded)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, message)
		return true
	}
	if message != "" {
		writeRESTError(w, status, message, opts)
		return true
	}
	writeRESTError(w, status, decoded.Error(), opts)
	return true
}

func errorMetaValue(meta *run.ErrorMeta) run.ErrorMeta {
	if meta == nil {
		return run.ErrorMeta{}
	}
	return *meta
}
