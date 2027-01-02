package run

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
)

const (
	ErrCodeRunAlreadyExists      = "RUN_ALREADY_EXISTS"
	ErrCodeIdempotencyConflict   = "IDEMPOTENCY_CONFLICT"
	ErrCodeStaleGeneration       = "STALE_GENERATION"
	ErrCodeConfigConflict        = "CONFIG_CONFLICT"
	ErrCodeCheckpointUnavailable = "CHECKPOINT_UNAVAILABLE"
)

var (
	// ErrRunAlreadyExists indicates a create/apply targets an existing Run that cannot be
	// idempotently resumed.
	ErrRunAlreadyExists = fmt.Errorf("%w: run already exists", ErrRunConflict)
	// ErrIdempotencyConflict indicates a retried request reused an identity with a different payload.
	ErrIdempotencyConflict = fmt.Errorf("%w: idempotency conflict", ErrRunConflict)
	// ErrStaleGeneration indicates an optimistic generation or revision guard no longer matches.
	ErrStaleGeneration = fmt.Errorf("%w: stale generation", ErrRunConflict)
	// ErrCheckpointUnavailable indicates a required checkpoint is absent or temporarily unreadable.
	ErrCheckpointUnavailable = errors.New("run: checkpoint unavailable")
)

// ErrorMeta carries optional structured conflict metadata across the Actor RPC boundary.
type ErrorMeta struct {
	ExpectedGeneration *uint64 `json:"expected_generation,omitempty"`
	ActualGeneration   *uint64 `json:"actual_generation,omitempty"`
	ExpectedRevision   *uint64 `json:"expected_revision,omitempty"`
	ActualRevision     *uint64 `json:"actual_revision,omitempty"`
	// ExpectedControlVersion/ActualControlVersion carry the node-level optimistic control fence.
	ExpectedControlVersion *uint64 `json:"expected_control_version,omitempty"`
	ActualControlVersion   *uint64 `json:"actual_control_version,omitempty"`
	ExpectedStatus         string  `json:"expected_status,omitempty"`
	ActualStatus           string  `json:"actual_status,omitempty"`
	RunID                  string  `json:"run_id,omitempty"`
	NodeAddr               string  `json:"node_addr,omitempty"`
	// Retryable overrides the code-default retryability when a caller (for example an optimistic
	// precondition conflict) needs to report a non-retryable conflict.
	Retryable *bool `json:"retryable,omitempty"`
}

// CodedError preserves a stable machine-readable error code and structured metadata while still
// matching the existing domain sentinels through errors.Is.
type CodedError struct {
	Code string
	// LegacyCode retains the pre-Issue-#213 wire code (for example NO_CHECKPOINT or CONFLICT)
	// so existing clients that inspect error_code keep working unchanged.
	LegacyCode string
	Retryable  bool
	Meta       ErrorMeta
	err        error
}

// NewCodedError wraps err with a stable code and optional retryability/metadata.
func NewCodedError(code string, retryable bool, meta ErrorMeta, err error) *CodedError {
	return &CodedError{Code: code, Retryable: retryable, Meta: meta, err: err}
}

// NewRunCodedError builds a CodedError that carries both the stable code and the legacy wire code.
func NewRunCodedError(code, legacyCode string, retryable bool, meta ErrorMeta, err error) *CodedError {
	return &CodedError{Code: code, LegacyCode: legacyCode, Retryable: retryable, Meta: meta, err: err}
}

func (e *CodedError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *CodedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// Is keeps backward-compatible sentinel matching for callers that still check ErrRunConflict.
func (e *CodedError) Is(target error) bool {
	if e == nil || target == nil {
		return false
	}
	if target == ErrRunConflict {
		switch e.Code {
		case ErrCodeRunAlreadyExists, ErrCodeIdempotencyConflict, ErrCodeStaleGeneration, ErrCodeInvalidState:
			return true
		}
	}
	switch target {
	case ErrRunAlreadyExists:
		return e.Code == ErrCodeRunAlreadyExists
	case ErrIdempotencyConflict:
		return e.Code == ErrCodeIdempotencyConflict
	case ErrStaleGeneration:
		return e.Code == ErrCodeStaleGeneration
	case ErrInvalidState:
		return e.Code == ErrCodeInvalidState
	case ErrInvalidInput:
		return e.Code == ErrCodeInvalidInput || e.LegacyCode == ErrCodeInvalidInput
	case ErrSystemPaused:
		return e.Code == ErrCodeSystemPaused
	case ErrCheckpointUnavailable:
		return e.Code == ErrCodeCheckpointUnavailable
	case ErrGatekeeperUnverified:
		return e.LegacyCode == ErrCodeGatekeeperUnverified
	case ErrNoCheckpoint:
		return e.Code == ErrCodeCheckpointUnavailable && e.LegacyCode == ErrCodeNoCheckpoint
	case ErrResumeLookupTransient:
		return e.Code == ErrCodeCheckpointUnavailable && e.LegacyCode == ErrCodeResumeTransient
	case ErrForceSucceedLookupTransient:
		return e.Code == ErrCodeCheckpointUnavailable && e.LegacyCode == ErrCodeForceSucceedTransient
	}
	return false
}

// ErrorCodeOf extracts the stable code from a CodedError, returning "" when absent.
func ErrorCodeOf(err error) string {
	var coded *CodedError
	if errors.As(err, &coded) {
		return coded.Code
	}
	return ""
}

// LegacyErrorCodeOf extracts the pre-Issue-#213 wire code, returning "" when absent.
func LegacyErrorCodeOf(err error) string {
	var coded *CodedError
	if errors.As(err, &coded) {
		return coded.LegacyCode
	}
	return ""
}

// StableCodeForLegacy maps legacy actor codes onto the unified stable REST code vocabulary.
// Generic CONFLICT is intentionally left unmapped so callers can keep it unclassified unless a
// lifecycle path explicitly supplies a more precise code.
func StableCodeForLegacy(code string) string {
	switch strings.TrimSpace(code) {
	case ErrCodeSystemPaused:
		return ErrCodeSystemPaused
	case ErrCodeRunAlreadyExists:
		return ErrCodeRunAlreadyExists
	case ErrCodeIdempotencyConflict:
		return ErrCodeIdempotencyConflict
	case ErrCodeStaleGeneration, ErrCodeStaleEpoch:
		return ErrCodeStaleGeneration
	case ErrCodeInvalidState:
		return ErrCodeInvalidState
	case ErrCodeNotFound:
		return ErrCodeNotFound
	case ErrCodeInvalidInput:
		return ErrCodeInvalidInput
	case ErrCodeGatekeeperUnverified:
		return ErrCodeGatekeeperUnverified
	case ErrCodeConfigConflict:
		return ErrCodeConfigConflict
	case ErrCodeCheckpointUnavailable, ErrCodeNoCheckpoint, ErrCodeResumeTransient, ErrCodeForceSucceedTransient:
		return ErrCodeCheckpointUnavailable
	default:
		return ""
	}
}

// ErrCheckpointUnavailableLegacyTransient marks a transient checkpoint lookup when only a stable
// CHECKPOINT_UNAVAILABLE code is available.
const ErrCheckpointUnavailableLegacyTransient = "CHECKPOINT_LOOKUP_TRANSIENT"

// RetryableForRunCode reports the default retryability for a stable run error code.
func RetryableForRunCode(code, legacyCode string) bool {
	switch code {
	case ErrCodeSystemPaused, ErrCodeStaleGeneration:
		return true
	case ErrCodeCheckpointUnavailable:
		return legacyCode == ErrCodeResumeTransient || legacyCode == ErrCodeForceSucceedTransient ||
			legacyCode == ErrCheckpointUnavailableLegacyTransient
	default:
		return false
	}
}

// DecodeRunError preserves both stable and legacy codes while restoring the Go sentinel identity.
func DecodeRunError(stableCode, legacyCode, msg string, meta ErrorMeta) error {
	legacyCode = strings.TrimSpace(legacyCode)
	stableCode = strings.TrimSpace(stableCode)
	if stableCode == "" {
		stableCode = StableCodeForLegacy(legacyCode)
	}
	var sentinel error
	if legacyCode == ErrCodeNotFound {
		if meta.NodeAddr != "" || strings.Contains(strings.ToLower(msg), "node") {
			sentinel = ErrNodeNotFound
		} else {
			sentinel = ErrRunNotFound
		}
	} else if legacyCode != "" && legacyCode != ErrCodeInvalidInput {
		sentinel = legacySentinelForDecodedError(legacyCode)
	}
	if sentinel == nil && legacyCode != ErrCodeInvalidInput {
		sentinel = runSentinelForDecodedError(stableCode, legacyCode)
	}
	var wrapped error
	if sentinel != nil {
		if msg != "" {
			wrapped = fmt.Errorf("%w: %s", sentinel, msg)
		} else {
			wrapped = sentinel
		}
	} else if msg != "" {
		wrapped = errors.New(msg)
	} else if legacyCode != "" {
		wrapped = fmt.Errorf("run: error %s", legacyCode)
	} else {
		wrapped = ErrRunConflict
	}
	retryable := RetryableForRunCode(stableCode, legacyCode)
	if meta.Retryable != nil {
		retryable = *meta.Retryable
	}
	return &CodedError{
		Code:       stableCode,
		LegacyCode: legacyCode,
		Retryable:  retryable,
		Meta:       meta,
		err:        wrapped,
	}
}

func runSentinelForDecodedError(stableCode, legacyCode string) error {
	switch stableCode {
	case ErrCodeSystemPaused:
		return ErrSystemPaused
	case ErrCodeRunAlreadyExists:
		return ErrRunAlreadyExists
	case ErrCodeIdempotencyConflict:
		return ErrIdempotencyConflict
	case ErrCodeStaleGeneration:
		return ErrStaleGeneration
	case ErrCodeInvalidState:
		return ErrInvalidState
	case ErrCodeCheckpointUnavailable:
		switch legacyCode {
		case ErrCodeNoCheckpoint:
			return ErrNoCheckpoint
		case ErrCodeResumeTransient:
			return ErrResumeLookupTransient
		case ErrCodeForceSucceedTransient:
			return ErrForceSucceedLookupTransient
		case ErrCheckpointUnavailableLegacyTransient:
			return ErrResumeLookupTransient
		default:
			return ErrCheckpointUnavailable
		}
	}
	switch legacyCode {
	case ErrCodeNotFound:
		return ErrRunNotFound
	case ErrCodeConflict:
		return ErrRunConflict
	case ErrCodeSystemPaused:
		return ErrSystemPaused
	case ErrCodeNoCheckpoint:
		return ErrNoCheckpoint
	case ErrCodeGatekeeperUnverified:
		return ErrGatekeeperUnverified
	case ErrCodeResumeTransient:
		return ErrResumeLookupTransient
	case ErrCodeForceSucceedTransient:
		return ErrForceSucceedLookupTransient
	case ErrCodeInvalidInput:
		return ErrInvalidInput
	case ErrCodeInvalidState:
		return ErrInvalidState
	case ErrCodeStaleEpoch:
		return checkpoint.ErrStaleEpoch
	}
	return nil
}

func legacySentinelForDecodedError(legacyCode string) error {
	switch legacyCode {
	case ErrCodeConflict:
		return ErrRunConflict
	case ErrCodeSystemPaused:
		return ErrSystemPaused
	case ErrCodeNoCheckpoint:
		return ErrNoCheckpoint
	case ErrCodeGatekeeperUnverified:
		return ErrGatekeeperUnverified
	case ErrCodeResumeTransient:
		return ErrResumeLookupTransient
	case ErrCodeForceSucceedTransient:
		return ErrForceSucceedLookupTransient
	case ErrCodeInvalidState:
		return ErrInvalidState
	case ErrCodeStaleEpoch:
		return checkpoint.ErrStaleEpoch
	default:
		return nil
	}
}

func uint64Ptr(v uint64) *uint64 { return &v }

func retryablePtr(v bool) *bool { return &v }

// normalizeExpectedStatus canonicalizes a caller-supplied expected_status for comparison and
// structured error metadata.
func normalizeExpectedStatus(raw string) string {
	return strings.ToUpper(strings.TrimSpace(raw))
}

// RetryableOf reports whether a CodedError is marked retryable.
func RetryableOf(err error) bool {
	var coded *CodedError
	if errors.As(err, &coded) {
		return coded.Retryable
	}
	return false
}

// ErrorMetaOf extracts structured metadata from a CodedError.
func ErrorMetaOf(err error) ErrorMeta {
	var coded *CodedError
	if errors.As(err, &coded) {
		return coded.Meta
	}
	return ErrorMeta{}
}
