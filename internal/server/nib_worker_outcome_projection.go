package server

import (
	"encoding/json"
	"strings"

	runnerpkg "github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
)

// nibStructuredWorkerOutcomePayload mirrors the worker's durable `sofa.worker.outcome` event
// payload (internal/worker/runner/sofa_worker_executor.go workerOutcomeEvent). The task receipt
// only stores the digest, so the full structured outcome (fallback routing, pause reasons, ...)
// can only be recovered from this fenced event.
type nibStructuredWorkerOutcomePayload struct {
	Kind                string                                `json:"kind"`
	Status              model.TaskStatus                      `json:"status"`
	OutcomeStatus       string                                `json:"outcome_status"`
	TaskID              string                                `json:"task_id"`
	Generation          uint64                                `json:"generation"`
	Attempt             uint64                                `json:"attempt"`
	WorkBranch          string                                `json:"work_branch,omitempty"`
	CommitSHA           string                                `json:"commit_sha,omitempty"`
	ResultJSON          json.RawMessage                       `json:"result_json,omitempty"`
	FallbackName        string                                `json:"fallback_name,omitempty"`
	FallbackTarget      string                                `json:"fallback_target,omitempty"`
	FallbackReason      string                                `json:"fallback_reason,omitempty"`
	PauseReason         string                                `json:"pause_reason,omitempty"`
	FailureReason       string                                `json:"failure_reason,omitempty"`
	DecisionRequest     *session.DecisionRequest              `json:"decision_request,omitempty"`
	ArbitrationDecision *runnerpkg.ArbitrationDecisionPayload `json:"arbitration_decision,omitempty"`
	OutcomeDigest       string                                `json:"outcome_digest"`
}

// structuredWorkerOutcomeFromEvents returns the newest fenced worker outcome event that matches
// the node task generation/attempt (and terminal outcome digest when both are present).
func structuredWorkerOutcomeFromEvents(
	events []task.TaskEvent,
	scope nibTaskHistoryScope,
	snapshot *task.GetTaskResp,
) *runnerpkg.NodeOutcome {
	var terminal *task.TerminalReceipt
	attempt := uint64(0)
	if snapshot != nil && snapshot.Found {
		terminal = snapshot.Terminal
		attempt = snapshot.Attempt
	}
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if event.Type != "sofa.worker.outcome" {
			continue
		}
		var payload nibStructuredWorkerOutcomePayload
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			continue
		}
		if !workerOutcomeEventMatches(event, payload, scope, terminal, attempt) {
			continue
		}
		if outcome := nodeOutcomeFromStructuredPayload(payload); outcome != nil {
			return outcome
		}
	}
	return nil
}

func workerOutcomeEventMatches(
	event task.TaskEvent,
	payload nibStructuredWorkerOutcomePayload,
	scope nibTaskHistoryScope,
	terminal *task.TerminalReceipt,
	activeAttempt uint64,
) bool {
	if scope.TaskID != "" && payload.TaskID != "" && payload.TaskID != scope.TaskID {
		return false
	}
	generation := event.Generation
	if generation == 0 {
		generation = payload.Generation
	}
	if scope.Generation > 0 && generation != 0 && generation != scope.Generation {
		return false
	}
	eventAttempt := event.Attempt
	if eventAttempt == 0 {
		eventAttempt = payload.Attempt
	}
	if activeAttempt > 0 && eventAttempt != 0 && eventAttempt != activeAttempt {
		return false
	}
	if terminal != nil {
		if digest := strings.TrimSpace(terminal.OutcomeDigest); digest != "" {
			payloadDigest := strings.TrimSpace(payload.OutcomeDigest)
			if payloadDigest != "" && payloadDigest != digest {
				return false
			}
		}
	}
	status := strings.TrimSpace(payload.OutcomeStatus)
	return status != "" || strings.TrimSpace(payload.FallbackName) != ""
}

func nodeOutcomeFromStructuredPayload(payload nibStructuredWorkerOutcomePayload) *runnerpkg.NodeOutcome {
	status := runnerpkg.OutcomeStatus(strings.TrimSpace(payload.OutcomeStatus))
	if status == "" {
		switch payload.Status {
		case model.TaskStatusSucceeded:
			status = runnerpkg.StatusSucceeded
		case model.TaskStatusFailed, model.TaskStatusCanceled:
			status = runnerpkg.StatusFailed
		case model.TaskStatusPaused:
			status = runnerpkg.StatusPaused
		case model.TaskStatusWaitingHuman:
			status = runnerpkg.StatusWaitingHuman
		}
	}
	if status == "" {
		return nil
	}
	return &runnerpkg.NodeOutcome{
		Status:              status,
		WorkBranch:          payload.WorkBranch,
		CommitSHA:           payload.CommitSHA,
		ResultJSON:          payload.ResultJSON,
		FallbackName:        payload.FallbackName,
		FallbackTarget:      payload.FallbackTarget,
		FallbackReason:      payload.FallbackReason,
		DecisionRequest:     payload.DecisionRequest,
		PauseReason:         payload.PauseReason,
		FailureReason:       payload.FailureReason,
		ArbitrationDecision: payload.ArbitrationDecision,
	}
}
