package run

import (
	"errors"
	"fmt"
	"testing"
	"time"

	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/stretchr/testify/assert"
)

func TestIssue131ResumeNodeRecordBumpsFailedGenerationOnly(t *testing.T) {
	issuedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	failed := &nodeStateRecord{
		Kind: "worker", Status: StatusFailed, TaskID: "task-1", Generation: 1,
		ControlVersion: 3, IssuedAt: issuedAt, ErrorMessage: "qc negotiation exhausted",
		WorkBranch: "sofa/work/run/worker.w1", CommitSHA: "deadbeef",
		PendingDecisionID: "card-1", DecisionAnswered: true, NibPaused: true,
	}
	st := &persistedRunState{RunID: "run-1"}
	resumeNodeRecordWithMode(st, "worker.w1", failed, false)
	assert.Equal(t, StatusPending, failed.Status)
	assert.Empty(t, failed.ErrorMessage)
	assert.Empty(t, failed.TaskID, "terminal nib task identity must be invalidated")
	assert.Equal(t, uint64(2), failed.Generation)
	assert.Equal(t, uint64(0), failed.ControlVersion)
	assert.True(t, failed.IssuedAt.IsZero())
	assert.Empty(t, failed.PendingDecisionID)
	assert.False(t, failed.DecisionAnswered)
	assert.Equal(t, "sofa/work/run/worker.w1", failed.WorkBranch, "work branch state is preserved")
	assert.Equal(t, "deadbeef", failed.CommitSHA, "checkpoint commit is preserved")

	paused := &nodeStateRecord{
		Kind: "worker", Status: StatusPaused, TaskID: "task-2", Generation: 1,
		ControlVersion: 4, WorkBranch: "sofa/work/run/worker.w2",
	}
	resumeNodeRecordWithMode(st, "worker.w2", paused, false)
	assert.Equal(t, StatusPending, paused.Status)
	assert.Equal(t, "task-2", paused.TaskID, "paused task keeps its exact identity for ResumeTask")
	assert.Equal(t, uint64(1), paused.Generation)
	assert.Equal(t, uint64(4), paused.ControlVersion)
}

func TestIssue131IsNibResumeNotResumable(t *testing.T) {
	assert.True(t, isNibResumeNotResumable(&nibclient.APIError{
		StatusCode: 409, Code: "RESUME_REJECTED", Message: "task is not resumable",
	}))
	assert.True(t, isNibResumeNotResumable(fmt.Errorf("wrapped: %w", &nibclient.APIError{
		StatusCode: 409, Code: "RESUME_REJECTED", Message: "Task is not resumable",
	})))
	assert.False(t, isNibResumeNotResumable(&nibclient.APIError{
		StatusCode: 409, Code: "RESUME_STALE", Message: "stale control version",
	}))
	assert.False(t, isNibResumeNotResumable(&nibclient.APIError{
		StatusCode: 409, Code: "RESUME_REJECTED", Message: "decision not answered",
	}))
	assert.False(t, isNibResumeNotResumable(errors.New("task is not resumable")))
	assert.False(t, isNibResumeNotResumable(nil))
}
