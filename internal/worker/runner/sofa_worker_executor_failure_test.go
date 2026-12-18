package runner_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func TestSofaWorkerExecutorScrubsFailureMessageWithRehydratedInlineCredentials(t *testing.T) {
	ctx := context.Background()
	const (
		runID       = "run-inline-provider-failure"
		rawAPIKey   = "sk-inline-failure-key-0123456789"
		rawHeader   = "inline-failure-header-0123456789"
		inactiveKey = "sk-inactive-failure-key-0123456789"
	)

	req := newSofaExecWorkerRequest(t, runID, "worker.inline-failure")
	task := newSofaExecWorkerTask(t, req, "task-inline-provider-failure", 1, 1, "lease-inline-provider-failure")

	failingOpener := func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  "work-failing",
				cfg: cfg,
				onTurn: func(string, harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					return harnessruntime.TurnSummary{}, errors.New(
						"provider gateway rejected credential " + rawAPIKey + " with header " + rawHeader,
					)
				},
			}, nil
		}}
	}
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		failingOpener, failingOpener, failingOpener, failingOpener,
	}}
	rig := newSofaExecRig(t, launcher)
	resolved := secrets.NewEmpty()
	rig.runtime.secrets = resolved

	key, digest := putInlineProviderPlanArchive(t, ctx, rig, rawAPIKey, "", rawHeader, inactiveKey)
	task.Spec.Inputs = []model.ArtifactRef{{Name: "plan", BlobKey: key, Digest: digest}}

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.Equal(t, model.TaskStatusFailed, outcome.Status, "runErr=%v", err)
	assert.Contains(t, outcome.ErrorMessage, "provider gateway rejected credential")
	assert.Contains(t, outcome.ErrorMessage, redact.Placeholder)
	sofaExecAssertNoSecrets(t, outcome.ErrorMessage, rawAPIKey, rawHeader, inactiveKey)
	if err != nil {
		sofaExecAssertNoSecrets(t, err.Error(), rawAPIKey, rawHeader, inactiveKey)
	}

	assert.NotContains(t, resolved.Scrub("value="+rawAPIKey), rawAPIKey,
		"rehydrated inline credentials must be registered in the task redactor")
	assert.NotContains(t, resolved.Scrub("value="+rawHeader), rawHeader)
	assert.Nil(t, resolved.ValuesForScope(nibworker.SecretScopeLLMProxy))
	assert.Nil(t, resolved.ValuesForScope(nibworker.SecretScopeHarnessEnv))
	assert.Nil(t, resolved.ValuesForScope(nibworker.SecretScopeRedactOnly))
}

func TestSofaWorkerExecutorStrictlyScrubsShortInlineCredentialsFromFailure(t *testing.T) {
	ctx := context.Background()
	const (
		runID       = "run-inline-provider-short-failure"
		rawAPIKey   = "q9"
		rawHeader   = "x7k"
		inactiveKey = "zz"
	)

	req := newSofaExecWorkerRequest(t, runID, "worker.inline-short-failure")
	task := newSofaExecWorkerTask(t, req, "task-inline-short-provider-failure", 1, 1, "lease-inline-short-provider-failure")

	failingOpener := func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  "work-short-failing",
				cfg: cfg,
				onTurn: func(string, harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					return harnessruntime.TurnSummary{}, errors.New(
						"provider gateway rejected credential " + rawAPIKey + " with header " + rawHeader,
					)
				},
			}, nil
		}}
	}
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		failingOpener, failingOpener, failingOpener, failingOpener,
	}}
	rig := newSofaExecRig(t, launcher)
	resolved := secrets.NewEmpty()
	rig.runtime.secrets = resolved

	key, digest := putInlineProviderPlanArchive(t, ctx, rig, rawAPIKey, "", rawHeader, inactiveKey)
	task.Spec.Inputs = []model.ArtifactRef{{Name: "plan", BlobKey: key, Digest: digest}}

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.Equal(t, model.TaskStatusFailed, outcome.Status, "runErr=%v", err)
	assert.Contains(t, outcome.ErrorMessage, "provider gateway rejected credential")
	assert.Contains(t, outcome.ErrorMessage, redact.Placeholder)
	sofaExecAssertNoSecrets(t, outcome.ErrorMessage, rawAPIKey, rawHeader, inactiveKey)
	sofaExecAssertNoSecrets(t, outcome.OutcomeDigest, rawAPIKey, rawHeader, inactiveKey)
	if err != nil {
		sofaExecAssertNoSecrets(t, err.Error(), rawAPIKey, rawHeader, inactiveKey)
	}

	outcomeEvents := 0
	for _, event := range rig.events.snapshot() {
		if event.Type != "sofa.worker.outcome" {
			continue
		}
		outcomeEvents++
		sofaExecAssertNoSecrets(t, string(event.Payload), rawAPIKey, rawHeader, inactiveKey)
	}
	require.Greater(t, outcomeEvents, 0, "failure path must emit a sofa.worker.outcome event")

	assert.Contains(t, resolved.Scrub("value="+rawAPIKey), rawAPIKey,
		"normal redaction keeps the readability guard for short values")
	assert.NotContains(t, resolved.ScrubStrict("value="+rawAPIKey), rawAPIKey,
		"strict failure redaction must scrub accepted short credentials")
	assert.NotContains(t, resolved.ScrubStrict("value="+rawHeader), rawHeader)
}
