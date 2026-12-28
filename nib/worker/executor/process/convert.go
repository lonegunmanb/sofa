package process

import (
	"bytes"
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

func executorSchemasFromProto(in []*nibexecutorv1.ExecutorSchema) []executor.ExecutorSchema {
	var out []executor.ExecutorSchema
	for _, schema := range in {
		if schema == nil {
			continue
		}
		var kinds []executor.TaskKindSchema
		for _, kind := range schema.TaskKinds {
			if converted, ok := taskKindSchemaFromProto(kind); ok {
				kinds = append(kinds, converted)
			}
		}
		out = append(out, executor.ExecutorSchema{
			Service:     schema.Service,
			Executor:    schema.Executor,
			DisplayName: schema.DisplayName,
			Version:     schema.Version,
			TaskKinds:   kinds,
		})
	}
	return out
}

func taskKindSchemaFromProto(kind *nibexecutorv1.TaskKindSchema) (executor.TaskKindSchema, bool) {
	if kind == nil {
		return executor.TaskKindSchema{}, false
	}
	var stages []executor.StageDefinition
	for _, stage := range kind.Stages {
		if stage == nil {
			continue
		}
		stages = append(stages, executor.StageDefinition{ID: stage.Id, Label: stage.Label, Color: stage.Color})
	}
	return executor.TaskKindSchema{
		Kind:          kind.Kind,
		DisplayName:   kind.DisplayName,
		Description:   kind.Description,
		Icon:          kind.Icon,
		PayloadSchema: bytes.Clone(kind.PayloadSchemaJson),
		Stages:        stages,
		Capabilities:  taskCapabilitiesFromProto(kind.Capabilities),
	}, true
}

func taskCapabilitiesFromProto(caps *nibexecutorv1.TaskCapabilities) executor.TaskCapabilities {
	if caps == nil {
		return executor.TaskCapabilities{}
	}
	return executor.TaskCapabilities{
		Checkpoint: caps.Checkpoint,
		Pause:      caps.Pause,
		Decision:   caps.Decision,
		LiveQuery:  caps.LiveQuery,
		Readiness:  caps.Readiness,
	}
}
