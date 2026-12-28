package process

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func taskToProto(task executor.AssignedTask) (*nibexecutorv1.AssignedTask, error) {
	specJSON, err := json.Marshal(task.Spec)
	if err != nil {
		return nil, fmt.Errorf("process executor: encode task spec: %w", err)
	}
	return &nibexecutorv1.AssignedTask{
		TaskId:             task.TaskID,
		SpecJson:           specJSON,
		Generation:         task.Generation,
		Attempt:            task.Attempt,
		LeaseId:            task.LeaseID,
		LeaseKey:           task.LeaseKey,
		ProcessId:          task.ProcessID,
		AppId:              task.AppID,
		CheckpointSeq:      task.CheckpointSeq,
		CheckpointDigest:   task.CheckpointDigest,
		CheckpointBlobKey:  task.CheckpointBlobKey,
		DecisionAnswerJson: append([]byte(nil), task.DecisionAnswer...),
		LastAttemptReason:  strings.ToValidUTF8(task.LastAttemptReason, "\uFFFD"),
	}, nil
}

func outcomeFromProto(outcome *nibexecutorv1.Outcome) (executor.Outcome, error) {
	if outcome == nil {
		return executor.Outcome{}, errors.New("plugin returned an empty outcome")
	}
	status := model.TaskStatus(outcome.Status)
	if !status.Valid() {
		return executor.Outcome{}, fmt.Errorf("plugin returned invalid outcome status %q", outcome.Status)
	}
	refs := make([]model.ArtifactRef, 0, len(outcome.ArtifactRefs))
	for _, ref := range outcome.ArtifactRefs {
		if ref == nil {
			continue
		}
		refs = append(refs, model.ArtifactRef{
			Name:      ref.Name,
			BlobKey:   ref.BlobKey,
			Digest:    ref.Digest,
			SizeBytes: ref.SizeBytes,
		})
	}
	result := executor.Outcome{
		Status:        status,
		OutcomeDigest: outcome.OutcomeDigest,
		ArtifactRefs:  refs,
	}
	if outcome.FinishedAtUnixNano != 0 {
		result.FinishedAt = time.Unix(0, outcome.FinishedAtUnixNano).UTC()
	}
	if err := executor.ValidateOutcome(result); err != nil {
		return executor.Outcome{}, err
	}
	return result, nil
}

func outcomeFromEvent(event *nibexecutorv1.ExecuteEvent) (executor.Outcome, bool, error) {
	if event == nil {
		return executor.Outcome{}, false, errors.New("plugin streamed an empty execute event")
	}
	terminal, ok := event.Kind.(*nibexecutorv1.ExecuteEvent_Outcome)
	if !ok {
		return executor.Outcome{}, false, nil
	}
	outcome, err := outcomeFromProto(terminal.Outcome)
	return outcome, true, err
}
