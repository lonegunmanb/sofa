package runner_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIssue167_RequestedWritablePathsStrictlyScrubbedFromWaitingHumanOutcome verifies QC-003: the
// agent-controlled requested_writable_paths prefill is strictly scrubbed before the durable
// WAITING_HUMAN worker outcome event is serialized, while ordinary requested paths stay intact.
func TestIssue167_RequestedWritablePathsStrictlyScrubbedFromWaitingHumanOutcome(t *testing.T) {
	t.Parallel()
	const secret = "proxy-scope-secret-0123456789"
	req := newSofaExecWorkerRequest(t, "run-requested-redact", "worker.requested")
	launcher := sofaExecSingleWorkLauncher("work-requested-redact", func(_ runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		invokeToolMustOK(t, cfg, session.ToolSofaRequestDecision, map[string]any{
			"question": "May I write these generated paths?",
			"context":  "Scope expansion requires operator approval.",
			"options":  []string{"approve", "deny"},
			"requested_writable_paths": []string{
				"generated/" + secret + "/report.txt",
				"docs/report.txt",
			},
		})
		return harnessruntime.TurnSummary{FinalContent: "paused"}, nil
	})
	rig := newSofaExecRig(t, launcher)
	rig.runtime.proxy = &sofaExecLLMProxy{
		socketPath:          filepath.Join(t.TempDir(), "llm-proxy.sock"),
		containerSocketPath: "/.nib/llm-proxy.sock",
		virtualToken:        sofaExecVirtualToken,
		upstreamHost:        "api.openai.com",
	}
	rig.runtime.secrets = newSofaExecSecrets(map[string]map[string]string{
		nibworker.SecretScopeLLMProxy: {"openai_key": secret},
	})
	task := newSofaExecWorkerTask(t, req, "task-requested-redact", 1, 1, "lease-requested-redact")
	outcome, err := rig.executor.Execute(t.Context(), task, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusWaitingHuman, outcome.Status, outcome.ErrorMessage)

	for _, event := range rig.events.snapshot() {
		assert.NotContains(t, string(event.Payload), secret)
	}
	events := sofaExecEventPayloads(t, rig.events.snapshot(), "sofa.worker.outcome")
	require.Len(t, events, 1)
	decision, ok := events[0]["decision_request"].(map[string]any)
	require.True(t, ok)
	paths, ok := decision["requested_writable_paths"].([]any)
	require.True(t, ok)
	rendered := fmt.Sprint(paths)
	assert.Contains(t, paths, "docs/report.txt", "ordinary requested paths must remain intact")
	assert.NotContains(t, rendered, secret)
	assert.Contains(t, rendered, redact.Placeholder)
}
