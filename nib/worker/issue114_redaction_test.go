package worker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func TestIssue114CompletionRedactsArtifactRelPath(t *testing.T) {
	const (
		secret     = "qc114-synthetic-redaction-marker"
		processID  = "proc-qc114"
		taskID     = "task-qc114"
		leaseID    = "lease-qc114"
		secretName = "SOFA_QC114_FIXTURE"
	)
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == secretName {
				return secret, true
			}
			return "", false
		},
	})
	markerRef := model.ArtifactRef{
		Name:    "report-" + secret,
		Type:    "file",
		RelPath: "reports/" + secret + ".json",
		BlobKey: "runs/run-qc114/artifacts/report.zip",
	}
	ordinaryRef := model.ArtifactRef{
		Name:    "summary",
		Type:    "file",
		RelPath: "reports/summary.json",
		BlobKey: "runs/run-qc114/artifacts/summary.zip",
	}
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		return executor.Outcome{
			Status:        model.TaskStatusSucceeded,
			OutcomeDigest: strings.Repeat("a", 64),
			ArtifactRefs:  []model.ArtifactRef{markerRef, ordinaryRef},
		}, nil
	})
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	tasks := &fakeTasks{}
	w, err := NewTaskWorker(Options{
		ProcessID:      processID,
		AppID:          "worker-app",
		Executors:      builtin,
		Capacity:       Capacity{MaxConcurrency: 1},
		Registry:       &fakeRegistry{},
		Tasks:          tasks,
		BlobStore:      mustLocalStore(t),
		SecretResolver: resolver,
		EventSink:      &recordingEventSink{},
	})
	require.NoError(t, err)

	req := StartTaskReq{
		TaskID:     taskID,
		Generation: 1,
		Attempt:    1,
		LeaseID:    leaseID,
		LeaseKey:   "claim-qc114",
		ProcessID:  processID,
		Spec: model.TaskSpec{
			TaskID:     taskID,
			Owner:      model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-qc114"},
			Executor:   "test.exec",
			Generation: 1,
			SecretRefs: []model.SecretRef{{
				Name: "audit", Source: secretName, Scope: model.SecretScopeRedactOnly,
			}},
		},
	}
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, time.Second, 10*time.Millisecond)

	tasks.mu.Lock()
	require.Len(t, tasks.completes, 1)
	complete := *tasks.completes[0]
	complete.ArtifactRefs = append([]model.ArtifactRef(nil), tasks.completes[0].ArtifactRefs...)
	tasks.mu.Unlock()

	require.Equal(t, model.TaskStatusSucceeded, complete.Status)
	require.Len(t, complete.ArtifactRefs, 2)
	redacted := complete.ArtifactRefs[0]
	require.Equal(t, "file", redacted.Type)
	require.NotContains(t, redacted.Name, secret)
	require.Contains(t, redacted.Name, redact.Placeholder)
	require.NotContains(t, redacted.RelPath, secret)
	require.Contains(t, redacted.RelPath, redact.Placeholder)
	require.Equal(t, markerRef.BlobKey, redacted.BlobKey)
	require.Equal(t, ordinaryRef, complete.ArtifactRefs[1])

	serialized, err := json.Marshal(complete)
	require.NoError(t, err)
	require.NotContains(t, string(serialized), secret)
}
