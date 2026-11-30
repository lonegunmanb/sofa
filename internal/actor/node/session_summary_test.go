package node_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func refVal(kind, name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal(kind + "." + name),
		"kind":    cty.StringVal(kind),
		"name":    cty.StringVal(name),
	})
}

func TestGetState_SessionSummariesNeverDispatchedAreNil(t *testing.T) {
	rig := newTestRig(t, "run-summary", "worker.never")

	state, err := rig.actor.GetState(context.Background(), &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Nil(t, state.WorkerSession)
	assert.Nil(t, state.QCSession)
}

func TestGetState_WorkerSessionConfiguredWithoutQC(t *testing.T) {
	ctx := context.Background()
	runID, nodeAddr := "run-summary", "worker.only"
	rig := newTestRig(t, runID, nodeAddr)

	req := baseStartReq(runID, nodeAddr)
	req.Worker = workerspec.Config{
		HumanApproval:   "optional",
		Model:           "gpt-5",
		Profile:         "work-profile",
		ReasoningEffort: "high",
		ModelProvider:   refVal("model_provider", "openai"),
		Harness:         refVal("harness", "copilot"),
		Sandbox:         refVal("sandbox", "work"),
	}
	_, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	require.NotNil(t, state.WorkerSession)
	assert.Equal(t, "gpt-5", state.WorkerSession.Model)
	assert.Equal(t, "work-profile", state.WorkerSession.Profile)
	assert.Equal(t, "high", state.WorkerSession.ReasoningEffort)
	assert.Equal(t, "model_provider.openai", state.WorkerSession.ModelProvider)
	assert.Equal(t, "harness.copilot", state.WorkerSession.Harness)
	assert.Equal(t, "sandbox.work", state.WorkerSession.Sandbox)
	assert.Zero(t, state.WorkerSession.MaxQCRounds)
	assert.Nil(t, state.QCSession)
}

func TestGetState_QCSessionInheritsAndOverrides(t *testing.T) {
	ctx := context.Background()
	runID, nodeAddr := "run-summary", "worker.qc"
	rig := newTestRig(t, runID, nodeAddr)

	req := baseStartReq(runID, nodeAddr)
	req.Worker = workerspec.Config{
		HumanApproval:   "optional",
		Model:           "gpt-5",
		Profile:         "work-profile",
		ReasoningEffort: "high",
		ModelProvider:   refVal("model_provider", "openai"),
		Harness:         refVal("harness", "copilot"),
		Sandbox:         refVal("sandbox", "work"),
		QC: &workerspec.QCConfig{
			Model:         "   ",
			Profile:       "",
			ModelProvider: cty.NullVal(cty.EmptyObject),
			Harness:       refVal("harness", "antigravity"),
			Sandbox:       refVal("sandbox", "qc"),
			MaxQCRounds:   4,
			Criteria:      cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
		},
	}
	_, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	require.NotNil(t, state.QCSession)
	assert.Equal(t, "gpt-5", state.QCSession.Model, "blank qc model inherits the worker model")
	assert.Equal(t, "work-profile", state.QCSession.Profile, "blank qc profile inherits the worker profile")
	assert.Equal(t, "high", state.QCSession.ReasoningEffort, "blank qc reasoning_effort inherits the worker effort")
	assert.Equal(t, "model_provider.openai", state.QCSession.ModelProvider, "unset qc model_provider inherits the worker provider")
	assert.Equal(t, "harness.antigravity", state.QCSession.Harness)
	assert.Equal(t, "sandbox.qc", state.QCSession.Sandbox)
	assert.Equal(t, 4, state.QCSession.MaxQCRounds)
}

func TestGetState_QCSessionExplicitNullProviderClearsInheritance(t *testing.T) {
	ctx := context.Background()
	runID, nodeAddr := "run-summary", "worker.qcnull"
	rig := newTestRig(t, runID, nodeAddr)

	req := baseStartReq(runID, nodeAddr)
	req.Worker = workerspec.Config{
		HumanApproval: "optional",
		Model:         "gpt-5",
		ModelProvider: refVal("model_provider", "openai"),
		Harness:       refVal("harness", "copilot"),
		Sandbox:       refVal("sandbox", "work"),
		QC: &workerspec.QCConfig{
			ModelProviderSet: true,
			ModelProvider:    cty.NullVal(cty.EmptyObject),
			Harness:          cty.NullVal(cty.EmptyObject),
			Sandbox:          cty.NullVal(cty.EmptyObject),
			MaxQCRounds:      2,
			Criteria:         cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
		},
	}
	_, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	require.NotNil(t, state.QCSession)
	assert.Empty(t, state.QCSession.ModelProvider, "explicit null qc model_provider must not inherit the worker provider")
	assert.Equal(t, "harness.copilot", state.QCSession.Harness)
	assert.Equal(t, "sandbox.work", state.QCSession.Sandbox)
}

func TestGetState_WorkerBlockReferenceEdgeCases(t *testing.T) {
	ctx := context.Background()
	runID, nodeAddr := "run-summary", "worker.badrefs"
	rig := newTestRig(t, runID, nodeAddr)

	req := baseStartReq(runID, nodeAddr)
	req.Worker = workerspec.Config{
		HumanApproval: "optional",
		Model:         "gpt-5",
		ModelProvider: cty.NullVal(cty.EmptyObject),
		Harness:       cty.StringVal("harness.copilot"),
		Sandbox:       cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("work")}),
	}
	_, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	require.NotNil(t, state.WorkerSession)
	assert.Empty(t, state.WorkerSession.ModelProvider)
	assert.Empty(t, state.WorkerSession.Harness)
	assert.Empty(t, state.WorkerSession.Sandbox)
}

func TestGetNodeStateResp_SessionSummariesJSONRoundTrip(t *testing.T) {
	raw := []byte(`{
		"run_id":"run-1","node_addr":"worker.x","current_epoch":2,"status":"RUNNING",
		"worker_session":{"model":"gpt-5","model_provider":"model_provider.openai","harness":"harness.copilot","sandbox":"sandbox.work"},
		"qc_session":{"model":"gpt-5-mini","max_qc_rounds":3}
	}`)
	var resp node.GetNodeStateResp
	require.NoError(t, json.Unmarshal(raw, &resp))
	require.NotNil(t, resp.WorkerSession)
	require.NotNil(t, resp.QCSession)
	assert.Equal(t, "gpt-5", resp.WorkerSession.Model)
	assert.Equal(t, 3, resp.QCSession.MaxQCRounds)

	encoded, err := json.Marshal(resp)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"worker_session"`)
	assert.Contains(t, string(encoded), `"max_qc_rounds":3`)

	empty, err := json.Marshal(node.GetNodeStateResp{RunID: "run-1"})
	require.NoError(t, err)
	assert.NotContains(t, string(empty), "worker_session")
	assert.NotContains(t, string(empty), "qc_session")
}
