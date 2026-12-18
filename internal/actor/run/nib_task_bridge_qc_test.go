package run

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestQC213bPayloadRejectsSensitivePromptBeforeHTTP(t *testing.T) {
	t.Parallel()
	srv := newNibBridgeTestServer(t)
	bridge := NewNibTaskBridge(nibclient.New(srv.server.URL, ""), nil)

	markedSecret := "qc213b-marked-prompt-secret"
	marked := workerspec.Config{
		UpstreamURL:  "https://example.test/repo.git",
		SystemPrompt: cty.StringVal("safe system prompt"),
		Prompt:       cty.StringVal("run with " + markedSecret).Mark(golden.SensitiveMark),
	}
	rec := &nodeStateRecord{CanonicalAddress: "worker.w1"}
	sysPrompt, prompt, sysSensitive, promptSensitive, err := workerPrompts(WorkerConfig{
		SystemPrompt: marked.SystemPrompt,
		Prompt:       marked.Prompt,
	}, rec)
	require.NoError(t, err)
	require.True(t, promptSensitive)
	require.False(t, sysSensitive)
	require.Contains(t, prompt, markedSecret)

	matJSON, err := json.Marshal(marked)
	require.NoError(t, err)
	require.Contains(t, string(matJSON), markedSecret, "the existing JSON codec unmarks values before transport")

	req := &node.StartOrResumeReq{
		RunID:                 "run-qc-sensitive",
		NodeAddr:              "worker.w1",
		Namespace:             "dev",
		Worker:                matJSON,
		SystemPrompt:          sysPrompt,
		Prompt:                prompt,
		SystemPromptSensitive: sysSensitive,
		PromptSensitive:       promptSensitive,
	}
	_, _, err = bridge.DispatchWorker(context.Background(), 1, 1, req)
	require.ErrorIs(t, err, ErrNibTaskPayloadSensitive)
	assert.Empty(t, srv.snapshot(), "no plaintext or rejected TaskSpec may reach HTTP")

	varValue := "qc213b-sensitive-var-value"
	cleanRaw, err := json.Marshal(workerspec.Config{
		UpstreamURL: "https://example.test/repo.git",
	})
	require.NoError(t, err)
	varReq := &node.StartOrResumeReq{
		RunID:              "run-qc-sensitive-var",
		NodeAddr:           "worker.w1",
		Namespace:          "dev",
		Worker:             cleanRaw,
		Prompt:             "deploy with " + varValue,
		SensitiveVarValues: []string{varValue},
	}
	_, _, err = bridge.DispatchWorker(context.Background(), 1, 1, varReq)
	require.ErrorIs(t, err, ErrNibTaskPayloadSensitive)
	assert.Empty(t, srv.snapshot())

	sysReq := &node.StartOrResumeReq{
		RunID:                 "run-qc-sensitive-system",
		NodeAddr:              "worker.w1",
		Namespace:             "dev",
		Worker:                cleanRaw,
		SystemPrompt:          markedSecret,
		SystemPromptSensitive: true,
	}
	_, _, err = bridge.DispatchWorker(context.Background(), 1, 1, sysReq)
	require.ErrorIs(t, err, ErrNibTaskPayloadSensitive)
	assert.Empty(t, srv.snapshot())

	_, err = bridge.BuildTaskSpec(NibTaskRequest{
		RunID:           "run-qc-sensitive",
		NodeAddr:        "worker.w1",
		Role:            NibTaskRoleQC,
		Generation:      1,
		Payload:         json.RawMessage(`{"qc":"` + varValue + `"}`),
		SensitiveValues: []string{varValue},
	})
	require.ErrorIs(t, err, ErrNibTaskPayloadSensitive)
	assert.Empty(t, srv.snapshot())
}

func TestQC213bSecretRefsMatchConsumerLookups(t *testing.T) {
	t.Parallel()
	bridge := NewNibTaskBridge(nil, nil)
	workerRaw, err := json.Marshal(workerspec.Config{
		UpstreamURL:   "https://example.test/repo.git",
		ModelProvider: cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("model_provider.default")}),
	})
	require.NoError(t, err)
	req := &node.StartOrResumeReq{
		RunID:           "run-qc-secrets",
		NodeAddr:        "worker.w1",
		TokenRef:        strPtr("GH_PAT"),
		RequiredEnvKeys: []string{"AUDIT_KEY", "GH_PAT", "OPENAI_KEY"},
		Worker:          workerRaw,
		ModelProviders: map[string]provider.Config{
			"default": {APIKeyRef: strPtr("OPENAI_KEY"), BearerTokenRef: strPtr("BEARER_TOK")},
		},
	}
	spec, err := bridge.BuildWorkerTaskSpec(1, 1, req)
	require.NoError(t, err)

	byScope := map[string]map[string]string{}
	for _, ref := range spec.SecretRefs {
		if byScope[ref.Scope] == nil {
			byScope[ref.Scope] = map[string]string{}
		}
		byScope[ref.Scope][ref.Name] = ref.Source
	}
	assert.Equal(t, "GH_PAT", byScope[model.SecretScopeGitCredHelper]["GH_PAT"],
		"gitHostHelperRequest looks up GH_PAT in the git_cred_helper scope")
	assert.Equal(t, "OPENAI_KEY", byScope[model.SecretScopeLLMProxy]["OPENAI_KEY"],
		"llm_proxy filters SecretRefs to the llm_proxy scope by Name")
	assert.Equal(t, "BEARER_TOK", byScope[model.SecretScopeLLMProxy]["BEARER_TOK"])
	assert.Equal(t, "AUDIT_KEY", byScope[model.SecretScopeRedactOnly]["AUDIT_KEY"],
		"an env ref not declared by a selected harness must remain redact_only")
	assert.NotContains(t, byScope[model.SecretScopeHarnessEnv], "AUDIT_KEY")
	assert.NotContains(t, byScope[model.SecretScopeHarnessEnv], "GH_PAT",
		"credential references must not be exposed through harness_env")
	assert.NotContains(t, byScope[model.SecretScopeHarnessEnv], "OPENAI_KEY")
	assert.NotContains(t, byScope[model.SecretScopeRedactOnly], "GH_PAT",
		"credential references must not downgrade to redact_only")
	assert.NotContains(t, byScope[model.SecretScopeRedactOnly], "OPENAI_KEY")
	_, duplicate := byScope[model.SecretScopeRedactOnly]["OPENAI_KEY"]
	assert.False(t, duplicate)

	sshReq := *req
	sshReq.TokenRef = nil
	sshReq.SSHKeyRef = strPtr("DEPLOY_KEY")
	sshReq.Auth.TokenRef = strPtr("DEPLOY_KEY")
	sshSpec, err := bridge.BuildWorkerTaskSpec(1, 1, &sshReq)
	require.NoError(t, err)
	foundSSH := false
	for _, ref := range sshSpec.SecretRefs {
		if ref.Name == "DEPLOY_KEY" && ref.Source == "DEPLOY_KEY" && ref.Scope == model.SecretScopeGitCredHelper {
			foundSSH = true
		}
	}
	assert.True(t, foundSSH, "ssh_key must be indexed by its logical reference name in git_cred_helper scope")
}

func TestQC213bResourcesFromWorkerSandboxObject(t *testing.T) {
	t.Parallel()
	bridge := NewNibTaskBridge(nil, nil)
	sb := sandboxspec.SandboxConfig{
		Runtime: sandboxspec.HostRuntime,
		Resources: &sandboxspec.ResourcesSpec{
			CPUs:    "2",
			Memory:  "1Gib",
			Devices: []sandboxspec.DeviceSpec{{Name: "nvidia/gpu", Count: 2}},
		},
		Affinities: []sandboxspec.AffinitySpec{
			{Attribute: "zone", Value: "a", Weight: 100},
		},
	}
	sandboxes := map[string]sandboxspec.SandboxConfig{"sandbox.gpu": sb}

	objectWorker := workerspec.Config{
		Sandbox: cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("sandbox.gpu"),
		}),
	}
	objectRaw, err := json.Marshal(objectWorker)
	require.NoError(t, err)
	spec, err := bridge.BuildWorkerTaskSpec(1, 1, &node.StartOrResumeReq{
		RunID:        "run-qc-resources",
		NodeAddr:     "worker.w1",
		RequiredArch: "amd64",
		Worker:       objectRaw,
		Sandboxes:    sandboxes,
	})
	require.NoError(t, err)
	assert.True(t, spec.Resources.HostOnly, "a host sandbox must gate scheduling to host workers")
	assert.Equal(t, int64(2000), spec.Resources.MilliCPU)
	assert.Equal(t, int64(1<<30), spec.Resources.MemoryBytes)
	assert.Equal(t, 2, spec.Resources.GPUCount)
	assert.Equal(t, "amd64", spec.Resources.Architecture)
	require.Len(t, spec.Resources.Affinities, 1)
	assert.Equal(t, "zone", spec.Resources.Affinities[0].Attribute)
	assert.Equal(t, "a", spec.Resources.Affinities[0].Value)

	stringWorker := workerspec.Config{Sandbox: cty.StringVal("sandbox.gpu")}
	stringRaw, err := json.Marshal(stringWorker)
	require.NoError(t, err)
	strSpec, err := bridge.BuildWorkerTaskSpec(1, 1, &node.StartOrResumeReq{
		RunID:     "run-qc-resources",
		NodeAddr:  "worker.w2",
		Worker:    stringRaw,
		Sandboxes: sandboxes,
	})
	require.NoError(t, err)
	assert.True(t, strSpec.Resources.HostOnly)
	assert.Equal(t, 2, strSpec.Resources.GPUCount)
}

func TestQC213bDecisionFenceRequiresAuthoritativePendingKey(t *testing.T) {
	t.Parallel()
	req := NibResumeRequest{
		TaskID:                "task-1",
		Generation:            1,
		AppliedControlVersion: 0,
		ControlVersion:        1,
		RequireDecision:       true,
		PendingDecisionID:     "",
		DecisionID:            "card-1",
	}
	require.ErrorIs(t, validateNibResumeFence(req), ErrNibResumeFenceInvalid,
		"a supplied decision id without an authoritative stored key must be rejected")
	req.PendingDecisionID = "card-1"
	require.NoError(t, validateNibResumeFence(req))
	req.RequireDecision = false
	req.PendingDecisionID = ""
	require.ErrorIs(t, validateNibResumeFence(req), ErrNibResumeFenceInvalid,
		"a decision id must never bypass the authoritative pending key")
}

func TestQC213bDeleteSelectorUsesNonterminalOwnedTasks(t *testing.T) {
	t.Parallel()
	const runID = "run-qc-delete-selector"
	const canon = "worker.w1"
	taskID := nibTaskID(runID, canon, NibTaskRoleWorker, 1)
	for _, tc := range []struct {
		status node.NodeStatus
		want   bool
	}{
		{status: node.StatusPaused, want: true},
		{status: node.StatusWaitingHuman, want: true},
		{status: node.StatusQueuedSlot, want: true},
		{status: node.StatusSucceeded, want: false},
		{status: node.StatusFailed, want: false},
	} {
		rec := &nodeStateRecord{Kind: "worker", Status: tc.status, TaskID: taskID}
		assert.Equal(t, tc.want, nibTaskCancelableOnDelete(rec), "status %s", tc.status)
	}
}

func TestQC213bResumeWritebackCASPreservesSupersedingState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const runID = "run-qc-cas"
	const canon = "worker.w1"
	taskID := nibTaskID(runID, canon, NibTaskRoleWorker, 1)
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			canon: {
				Address:          canon,
				CanonicalAddress: canon,
				Kind:             "worker",
				Status:           node.StatusPending,
				CurrentEpoch:     1,
				TaskID:           taskID,
				Generation:       1,
				ControlVersion:   1,
			},
		},
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{})
	st, ok, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	req, eligible := nibResumeRequestForNode(st.Nodes[canon])
	require.True(t, eligible)
	require.Equal(t, uint64(2), req.ControlVersion)
	require.Equal(t, uint64(1), req.AppliedControlVersion)

	require.NoError(t, a.mutateNode(ctx, canon, func(rec *nodeStateRecord) {
		rec.ControlVersion = 3
		rec.Status = node.StatusWaitingHuman
		rec.PendingDecisionID = "card-new"
		rec.DecisionAnswered = true
	}))
	require.NoError(t, a.recordNibTaskResumed(ctx, canon, req, model.TaskStatusQueued))

	cur, ok, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	rec := cur.Nodes[canon]
	assert.Equal(t, uint64(3), rec.ControlVersion, "a delayed resume reply must not roll back a newer control version")
	assert.Equal(t, node.StatusWaitingHuman, rec.Status, "a delayed resume reply must not clear a newer pending decision")
	assert.Equal(t, "card-new", rec.PendingDecisionID)
	assert.True(t, rec.DecisionAnswered)
}

type failingSaveStateManager struct {
	*probeStateManager
	fail atomic.Bool
}

func (f *failingSaveStateManager) Save(ctx context.Context) error {
	if f.fail.Load() {
		return errors.New("injected save failure")
	}
	return f.probeStateManager.Save(ctx)
}

func TestQC213bResumeAndControlSaveErrorsPropagate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const runID = "run-qc-save"
	const canon = "worker.w1"
	taskID := nibTaskID(runID, canon, NibTaskRoleWorker, 1)
	sm := &failingSaveStateManager{probeStateManager: newProbeStateManager()}
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			canon: {
				Address:          canon,
				CanonicalAddress: canon,
				Kind:             "worker",
				Status:           node.StatusPending,
				CurrentEpoch:     1,
				TaskID:           taskID,
				Generation:       1,
				ControlVersion:   1,
			},
		},
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{})
	targets, err := a.reserveNibResumeTargets(ctx)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	req := targets[0].req

	sm.fail.Store(true)
	require.Error(t, a.recordNibTaskResumed(ctx, canon, req, model.TaskStatusQueued),
		"a failed resume writeback must propagate its save error")
	require.Error(t, a.mutateNode(ctx, canon, func(rec *nodeStateRecord) {
		rec.Status = node.StatusQueuedSlot
	}))
	_, err = a.advanceNibControlTargets(ctx, []string{canon})
	require.Error(t, err, "failed control-version persistence must be reported")
}

func TestQC213bAdvanceControlTargetsReconstructsPreSubmitIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const runID = "run-qc-presubmit"
	const canon = "worker.w1"
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			canon: {
				Address:          canon,
				CanonicalAddress: canon,
				Kind:             "worker",
				Status:           node.StatusQueuedSlot,
				CurrentEpoch:     1,
				Generation:       1,
			},
		},
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{})
	targets, err := a.advanceNibControlTargets(ctx, []string{canon})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	assert.Equal(t, nibTaskID(runID, canon, NibTaskRoleWorker, 1), targets[0].taskID)
	assert.Equal(t, uint64(1), targets[0].generation)
	assert.Equal(t, uint64(1), targets[0].controlVersion)
	cur, _, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	assert.Equal(t, targets[0].taskID, cur.Nodes[canon].TaskID,
		"the deterministic pre-submit identity must be persisted for later folding")
}
