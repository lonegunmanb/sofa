// Package domain implements the pure, lock-free TaskWorker state machine:
// admission, generation fencing, and bounded completion/pause-handoff ledgers.
package domain

import (
	"fmt"
	"maps"
)

const (
	// DefaultLedgerLimit bounds both completion and pause-handoff ledgers.
	DefaultLedgerLimit = 4096

	HTTPStatusOK         = 200
	HTTPStatusConflict   = 409
	HTTPStatusBadGateway = 502
	HTTPStatusTimeout    = 504
)

// ActiveKey computes the deterministic active-entry map key. A non-empty
// lease ID takes precedence so a lease can only ever own one active entry.
func ActiveKey(leaseID string, attempt AttemptIdentity) string {
	if leaseID != "" {
		return "lease:" + leaseID
	}
	return fmt.Sprintf("attempt:%s|g%d|a%d", attempt.TaskID, attempt.Generation, attempt.Attempt)
}

// EntryPhase describes whether an active entry is still reserving or running.
type EntryPhase string

const (
	PhaseReserving EntryPhase = "RESERVING"
	PhaseRunning   EntryPhase = "RUNNING"
)

// InitOutcome enumerates Init transition outcomes.
type InitOutcome string

const (
	InitApplied  InitOutcome = "applied"
	InitRejected InitOutcome = "rejected"
)

// ReserveOutcome enumerates BeginReserve transition outcomes.
type ReserveOutcome string

const (
	ReserveAccepted            ReserveOutcome = "accepted"
	ReserveDuplicate           ReserveOutcome = "duplicate"
	ReserveStaleProcess        ReserveOutcome = "stale_process"
	ReserveCapacityFull        ReserveOutcome = "capacity_full"
	ReserveUnsupportedExecutor ReserveOutcome = "unsupported_executor"
	ReserveInvalidInput        ReserveOutcome = "invalid_input"
	ReserveDraining            ReserveOutcome = "draining"
)

// CommitOutcome enumerates CommitLaunch transition outcomes.
type CommitOutcome string

const (
	CommitAccepted CommitOutcome = "accepted"
	CommitFenced   CommitOutcome = "fenced"
	CommitAborted  CommitOutcome = "aborted"
	CommitMissing  CommitOutcome = "missing"
)

// RollbackOutcome enumerates RollbackReserve transition outcomes.
type RollbackOutcome string

const (
	RollbackReleased RollbackOutcome = "released"
	RollbackIgnored  RollbackOutcome = "ignored"
)

// ControlOutcome enumerates ping, abort, pause, and decision-target outcomes.
type ControlOutcome string

const (
	ControlMatched      ControlOutcome = "matched"
	ControlNotFound     ControlOutcome = "not_found"
	ControlStaleProcess ControlOutcome = "stale_process"
	ControlRetained     ControlOutcome = "retained"
	ControlAmbiguous    ControlOutcome = "ambiguous"
)

// CheckpointOutcome enumerates RecordPauseCheckpoint outcomes.
type CheckpointOutcome string

const (
	CheckpointRecorded CheckpointOutcome = "recorded"
	CheckpointIgnored  CheckpointOutcome = "ignored"
)

// SettleOutcome enumerates SettleActive outcomes.
type SettleOutcome string

const (
	SettleCompleted  SettleOutcome = "completed"
	SettleSuppressed SettleOutcome = "suppressed"
	SettleFenced     SettleOutcome = "fenced"
	SettleNotFound   SettleOutcome = "not_found"
)

// RotateOutcome enumerates SelfFenceRotate outcomes.
type RotateOutcome string

const (
	RotateApplied  RotateOutcome = "applied"
	RotateRejected RotateOutcome = "rejected"
)

// ShutdownOutcome enumerates BeginShutdown outcomes.
type ShutdownOutcome string

const (
	ShutdownApplied  ShutdownOutcome = "applied"
	ShutdownRejected ShutdownOutcome = "rejected"
)

// AttemptIdentity identifies one dispatch attempt of a task.
type AttemptIdentity struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	Attempt    uint64 `json:"attempt"`
}

// ActiveEntry tracks one reserved or running task inside a process.
type ActiveEntry struct {
	Key              string     `json:"key"`
	ProcessID        string     `json:"process_id"`
	LeaseID          string     `json:"lease_id,omitempty"`
	TaskID           string     `json:"task_id"`
	Generation       uint64     `json:"generation"`
	Attempt          uint64     `json:"attempt"`
	Phase            EntryPhase `json:"phase"`
	Paused           bool       `json:"paused,omitempty"`
	PauseEpoch       uint64     `json:"pause_epoch,omitempty"`
	PauseAccepted    bool       `json:"pause_accepted,omitempty"`
	PauseErrReason   string     `json:"pause_err_reason,omitempty"`
	PauseErrTimedOut bool       `json:"pause_err_timed_out,omitempty"`
	Aborted          bool       `json:"aborted,omitempty"`
}

// State is the complete, JSON-marshalable TaskWorker domain state.
type State struct {
	ProcessID      string                 `json:"process_id"`
	ProcessEpoch   uint64                 `json:"process_epoch"`
	MaxConcurrency int                    `json:"max_concurrency"`
	Draining       bool                   `json:"draining,omitempty"`
	Active         map[string]ActiveEntry `json:"active,omitempty"`
	Completed      CompletedLedger        `json:"completed"`
	ExecCount      map[string]int         `json:"exec_count,omitempty"`
	PauseHandoffs  PauseHandoffLedger     `json:"pause_handoffs"`
	tx             *txLog
}

// BeginTx resets the undo journal for the current turn. The receiver stays a
// value so hookspurity treats State as persisted data state; tx is a shared
// journal pointer created by NewState/Clone.
func (s State) BeginTx() {
	txReset(s.tx)
}

// CommitTx discards the undo journal after a successful turn.
func (s State) CommitTx() {
	txCommit(s.tx)
}

// RollbackTx restores all in-place mutations recorded during the turn.
func (s State) RollbackTx() {
	txRollback(s.tx)
}

// NewState constructs an initialized state with sane defaults.
func NewState(processID string, maxConcurrency, ledgerLimit int) State {
	if maxConcurrency <= 0 {
		maxConcurrency = 1
	}
	if ledgerLimit <= 0 {
		ledgerLimit = DefaultLedgerLimit
	}
	st := State{
		ProcessID:      processID,
		MaxConcurrency: maxConcurrency,
		Active:         make(map[string]ActiveEntry),
		Completed:      newCompletedLedger(ledgerLimit),
		ExecCount:      make(map[string]int),
		PauseHandoffs:  newPauseHandoffLedger(ledgerLimit),
	}
	stateAttachTx(&st, newTxLog())
	return st
}

// Clone returns a deep copy, tolerating the zero State value.
func (s State) Clone() State {
	out := s
	out.tx = nil
	out.Active = maps.Clone(s.Active)
	out.Completed = s.Completed.Clone()
	out.ExecCount = maps.Clone(s.ExecCount)
	out.PauseHandoffs = s.PauseHandoffs.Clone()
	stateAttachTx(&out, newTxLog())
	return out
}

// InitReq initializes the worker process identity. ProcessID is canonicalized
// by trimming surrounding whitespace before both the domain state and control
// projection consume it; a whitespace-only ID is rejected. Initialization is
// one-shot per process incarnation: after the first successful Init, repeated
// calls are rejected and leave State unchanged. Process rotation is modeled by
// SelfFenceRotate, not Init.
type InitReq struct {
	ProcessID      string `json:"process_id"`
	MaxConcurrency int    `json:"max_concurrency"`
	LedgerLimit    int    `json:"ledger_limit"`
}

// InitResp reports the Init outcome.
type InitResp struct {
	Outcome        InitOutcome `json:"outcome"`
	ProcessID      string      `json:"process_id"`
	MaxConcurrency int         `json:"max_concurrency"`
	ProcessEpoch   uint64      `json:"process_epoch"`
}

// BeginReserveReq reserves capacity for a task before container launch.
type BeginReserveReq struct {
	ProcessID         string `json:"process_id"`
	LeaseID           string `json:"lease_id,omitempty"`
	TaskID            string `json:"task_id"`
	Generation        uint64 `json:"generation"`
	Attempt           uint64 `json:"attempt"`
	ExecutorSupported bool   `json:"executor_supported"`
	Key               string `json:"-"`
}

// BeginReserveResp reports the BeginReserve outcome.
type BeginReserveResp struct {
	Outcome   ReserveOutcome `json:"outcome"`
	Key       string         `json:"key,omitempty"`
	ProcessID string         `json:"process_id,omitempty"`
	Duplicate bool           `json:"duplicate,omitempty"`
}

// CommitLaunchReq promotes a reservation to a running active entry.
type CommitLaunchReq struct {
	ProcessID string `json:"process_id"`
	Key       string `json:"key"`
}

// CommitLaunchResp reports the CommitLaunch outcome.
type CommitLaunchResp struct {
	Outcome       CommitOutcome `json:"outcome"`
	Key           string        `json:"key,omitempty"`
	ProcessID     string        `json:"process_id,omitempty"`
	AlreadyPaused bool          `json:"already_paused,omitempty"`
	PauseEpoch    uint64        `json:"pause_epoch,omitempty"`
}

// RollbackReserveReq releases a reservation without recording completion.
type RollbackReserveReq struct {
	ProcessID string `json:"process_id"`
	Key       string `json:"key"`
}

// RollbackReserveResp reports the RollbackReserve outcome.
type RollbackReserveResp struct {
	Outcome  RollbackOutcome `json:"outcome"`
	Released bool            `json:"released,omitempty"`
}

// SelfFenceRotateReq rotates the process identity and fences old entries.
// NewProcessID is canonicalized by trimming surrounding whitespace before both
// the domain state and control projection consume it.
type SelfFenceRotateReq struct {
	NewProcessID string `json:"new_process_id"`
}

// SelfFenceRotateResp reports the SelfFenceRotate outcome.
type SelfFenceRotateResp struct {
	Outcome      RotateOutcome `json:"outcome"`
	OldProcessID string        `json:"old_process_id,omitempty"`
	NewProcessID string        `json:"new_process_id,omitempty"`
	ProcessEpoch uint64        `json:"process_epoch,omitempty"`
	FencedKeys   []string      `json:"fenced_keys"`
}

// CheckPingReq asks whether a process identity is still current.
type CheckPingReq struct {
	ProcessID string `json:"process_id,omitempty"`
}

// CheckPingResp reports the derived active count.
type CheckPingResp struct {
	Outcome     ControlOutcome `json:"outcome"`
	ProcessID   string         `json:"process_id,omitempty"`
	ActiveCount int            `json:"active_count,omitempty"`
}

// ControlReq targets an active or retained entry for abort/pause control.
type ControlReq struct {
	ProcessID  string `json:"process_id,omitempty"`
	LeaseID    string `json:"lease_id,omitempty"`
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	Attempt    uint64 `json:"attempt,omitempty"`
	Key        string `json:"-"`
}

// ControlResp reports abort/pause control outcomes.
type ControlResp struct {
	Outcome    ControlOutcome      `json:"outcome"`
	ProcessID  string              `json:"process_id,omitempty"`
	MatchedKey string              `json:"matched_key,omitempty"`
	Phase      EntryPhase          `json:"phase,omitempty"`
	PauseEpoch uint64              `json:"pause_epoch,omitempty"`
	Retained   *PauseHandoffResult `json:"retained,omitempty"`
}

// RecordPauseCheckpointReq reports completion of the pause checkpoint wait.
// Callers MUST scrub ErrReason with secrets.ScrubStrict before passing it.
type RecordPauseCheckpointReq struct {
	ProcessID  string `json:"process_id"`
	Key        string `json:"key"`
	PauseEpoch uint64 `json:"pause_epoch"`
	Accepted   bool   `json:"accepted"`
	ErrReason  string `json:"err_reason,omitempty"`
	TimedOut   bool   `json:"timed_out,omitempty"`
}

// RecordPauseCheckpointResp reports whether the checkpoint was recorded.
type RecordPauseCheckpointResp struct {
	Outcome  CheckpointOutcome `json:"outcome"`
	Recorded bool              `json:"recorded,omitempty"`
}

// DecisionTargetReq locates the running active entry for a decision.
type DecisionTargetReq struct {
	ProcessID  string `json:"process_id,omitempty"`
	LeaseID    string `json:"lease_id,omitempty"`
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation,omitempty"`
	Attempt    uint64 `json:"attempt,omitempty"`
}

// DecisionTargetResp reports the unique decision target.
type DecisionTargetResp struct {
	Outcome    ControlOutcome `json:"outcome"`
	ProcessID  string         `json:"process_id,omitempty"`
	MatchedKey string         `json:"matched_key,omitempty"`
}

// SettleActiveReq removes an active entry and optionally suppresses completion.
type SettleActiveReq struct {
	ProcessID          string `json:"process_id"`
	Key                string `json:"key"`
	MarkFenced         bool   `json:"mark_fenced,omitempty"`
	SuppressCompletion bool   `json:"suppress_completion,omitempty"`
}

// SettleActiveResp reports settlement outcome and any pause handoff.
type SettleActiveResp struct {
	Outcome SettleOutcome       `json:"outcome"`
	Removed bool                `json:"removed,omitempty"`
	Handoff *PauseHandoffResult `json:"handoff,omitempty"`
}

// BeginShutdownReq requests entry into the draining state for graceful shutdown.
type BeginShutdownReq struct{}

// BeginShutdownResp reports the BeginShutdown outcome.
type BeginShutdownResp struct {
	Outcome ShutdownOutcome `json:"outcome"`
}
