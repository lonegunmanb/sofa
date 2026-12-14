// Package checkpointfailover contains the standalone nib checkpoint/failover
// milestone demo executor and its end-to-end verification harness.
package checkpointfailover

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

// DemoExecutorName is the built-in executor name advertised by the milestone
// example and registered by cmd/nib.
const DemoExecutorName = "nib.demo.v1"

// Payload configures one deterministic demo computation.
type Payload struct {
	TotalSteps  int `json:"total_steps"`
	StepDelayMS int `json:"step_delay_ms,omitempty"`
}

// CheckpointState is the durable checkpoint payload saved after each step.
type CheckpointState struct {
	CompletedSteps int    `json:"completed_steps"`
	TotalSteps     int    `json:"total_steps"`
	ProgressDigest string `json:"progress_digest"`
}

// ResultArtifact is the deterministic terminal artifact written by the demo
// executor.
type ResultArtifact struct {
	TaskID                   string `json:"task_id"`
	Generation               uint64 `json:"generation"`
	Attempt                  uint64 `json:"attempt"`
	TotalSteps               int    `json:"total_steps"`
	CompletedSteps           int    `json:"completed_steps"`
	ProgressDigest           string `json:"progress_digest"`
	ResumedFromCheckpointSeq uint64 `json:"resumed_from_checkpoint_seq"`
	ExecutedStepsThisAttempt int    `json:"executed_steps_this_attempt"`
}

// DemoExecutor is the pure-compute executor used by the milestone demo.
type DemoExecutor struct{}

// NewDemoExecutor returns the demo executor as a TaskExecutor.
func NewDemoExecutor() executor.TaskExecutor { return DemoExecutor{} }

// ProgressDigest returns the deterministic SHA-256 digest of completing steps
// steps starting from the empty progress seed.
func ProgressDigest(steps int) string {
	seed := sha256.Sum256([]byte("nib-demo|progress-seed"))
	digest := hex.EncodeToString(seed[:])
	for step := 1; step <= steps; step++ {
		digest = nextProgressDigest(digest, step)
	}
	return digest
}

func nextProgressDigest(previous string, step int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("nib-demo|step|%d|%s", step, previous)))
	return hex.EncodeToString(sum[:])
}

// Execute runs the demo computation, resuming from a verified checkpoint when
// the assignment carries one.
func (e DemoExecutor) Execute(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	if rt == nil {
		return executor.Outcome{}, errors.New("checkpointfailover: runtime is required")
	}
	payload, err := decodePayload(task.Spec.Payload)
	if err != nil {
		return executor.Outcome{}, err
	}
	initialCompleted, err := resumeCompleted(ctx, task, payload.TotalSteps, rt)
	if err != nil {
		return executor.Outcome{}, err
	}
	completed := initialCompleted
	paused, err := runSteps(ctx, task, payload, &completed, rt)
	if err != nil {
		return executor.Outcome{}, err
	}
	if paused {
		return executor.Outcome{}, nil
	}
	return finishAhead(ctx, task, payload, initialCompleted, completed, rt)
}

func decodePayload(raw json.RawMessage) (Payload, error) {
	var payload Payload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return Payload{}, fmt.Errorf("checkpointfailover: decode payload: %w", err)
	}
	if payload.TotalSteps <= 0 {
		return Payload{}, fmt.Errorf("checkpointfailover: total_steps must be positive, got %d", payload.TotalSteps)
	}
	if payload.StepDelayMS < 0 {
		return Payload{}, fmt.Errorf("checkpointfailover: step_delay_ms must not be negative, got %d", payload.StepDelayMS)
	}
	return payload, nil
}

func resumeCompleted(ctx context.Context, task executor.AssignedTask, totalSteps int, rt executor.Runtime) (int, error) {
	if task.CheckpointSeq == 0 {
		return 0, nil
	}
	checkpoint, err := loadCheckpoint(ctx, task, rt)
	if err != nil {
		return 0, err
	}
	if checkpoint.TotalSteps != totalSteps {
		return 0, fmt.Errorf("checkpointfailover: checkpoint total_steps %d does not match payload %d",
			checkpoint.TotalSteps, totalSteps)
	}
	if checkpoint.CompletedSteps < 0 || checkpoint.CompletedSteps > totalSteps {
		return 0, fmt.Errorf("checkpointfailover: checkpoint completed_steps %d out of range [0,%d]",
			checkpoint.CompletedSteps, totalSteps)
	}
	if checkpoint.ProgressDigest != ProgressDigest(checkpoint.CompletedSteps) {
		return 0, fmt.Errorf("checkpointfailover: checkpoint progress digest %q does not match completed steps %d",
			checkpoint.ProgressDigest, checkpoint.CompletedSteps)
	}
	return checkpoint.CompletedSteps, nil
}

func loadCheckpoint(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (CheckpointState, error) {
	if task.CheckpointBlobKey == "" {
		return CheckpointState{}, errors.New("checkpointfailover: checkpoint blob key is required to resume")
	}
	artifacts := rt.Artifacts()
	if artifacts == nil {
		return CheckpointState{}, errors.New("checkpointfailover: artifact store is required to resume")
	}
	reader, _, err := artifacts.Get(ctx, task.CheckpointBlobKey, task.CheckpointDigest)
	if err != nil {
		return CheckpointState{}, fmt.Errorf("checkpointfailover: load checkpoint blob: %w", err)
	}
	raw, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return CheckpointState{}, fmt.Errorf("checkpointfailover: read checkpoint blob: %w", err)
	}
	var checkpoint CheckpointState
	if err := json.Unmarshal(raw, &checkpoint); err != nil {
		return CheckpointState{}, fmt.Errorf("checkpointfailover: decode checkpoint blob: %w", err)
	}
	return checkpoint, nil
}

func runSteps(ctx context.Context, task executor.AssignedTask, payload Payload, completed *int, rt executor.Runtime) (bool, error) {
	for step := *completed + 1; step <= payload.TotalSteps; step++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if pauseRequested(rt.PauseRequested()) {
			return true, nil
		}
		*completed = step
		if err := saveStepCheckpoint(ctx, task, payload, step, rt); err != nil {
			return false, err
		}
		if step == payload.TotalSteps {
			continue
		}
		paused, err := waitStepDelay(ctx, payload.StepDelayMS, rt.PauseRequested())
		if err != nil {
			return false, err
		}
		if paused {
			return true, nil
		}
	}
	return false, nil
}

func saveStepCheckpoint(ctx context.Context, task executor.AssignedTask, payload Payload, step int, rt executor.Runtime) error {
	store := rt.Checkpoints()
	if store == nil {
		return errors.New("checkpointfailover: checkpoint store is required")
	}
	state := CheckpointState{
		CompletedSteps: step,
		TotalSteps:     payload.TotalSteps,
		ProgressDigest: ProgressDigest(step),
	}
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("checkpointfailover: encode checkpoint: %w", err)
	}
	if _, err := store.Save(ctx, executor.Checkpoint{Data: data}); err != nil {
		return fmt.Errorf("checkpointfailover: save checkpoint for %s step %d: %w", task.TaskID, step, err)
	}
	return nil
}

func waitStepDelay(ctx context.Context, delayMS int, pause <-chan struct{}) (bool, error) {
	if delayMS <= 0 {
		return false, ctx.Err()
	}
	timer := time.NewTimer(time.Duration(delayMS) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-pause:
		return true, nil
	case <-timer.C:
		return false, nil
	}
}

func pauseRequested(pause <-chan struct{}) bool {
	if pause == nil {
		return false
	}
	select {
	case <-pause:
		return true
	default:
		return false
	}
}

func finishAhead(ctx context.Context, task executor.AssignedTask, payload Payload, initialCompleted, completed int, rt executor.Runtime) (executor.Outcome, error) {
	artifacts := rt.Artifacts()
	if artifacts == nil {
		return executor.Outcome{}, errors.New("checkpointfailover: artifact store is required")
	}
	digest := ProgressDigest(completed)
	result := ResultArtifact{
		TaskID:                   task.TaskID,
		Generation:               task.Generation,
		Attempt:                  task.Attempt,
		TotalSteps:               payload.TotalSteps,
		CompletedSteps:           completed,
		ProgressDigest:           digest,
		ResumedFromCheckpointSeq: task.CheckpointSeq,
		ExecutedStepsThisAttempt: completed - initialCompleted,
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return executor.Outcome{}, fmt.Errorf("checkpointfailover: encode result artifact: %w", err)
	}
	sum := sha256.Sum256(raw)
	key := fmt.Sprintf("%s/g%d-a%d/artifacts/result.json", task.TaskID, task.Generation, task.Attempt)
	meta, err := artifacts.Put(ctx, key, bytes.NewReader(raw), hex.EncodeToString(sum[:]))
	if err != nil {
		return executor.Outcome{}, fmt.Errorf("checkpointfailover: put result artifact: %w", err)
	}
	return executor.Outcome{
		Status:        model.TaskStatusSucceeded,
		OutcomeDigest: digest,
		ArtifactRefs: []model.ArtifactRef{{
			Name:      "result",
			BlobKey:   meta.Key,
			Digest:    meta.SHA256,
			SizeBytes: meta.SizeBytes,
		}},
		FinishedAt: time.Now().UTC(),
	}, nil
}
