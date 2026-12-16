package model_test

import (
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

func validTaskSpec() model.TaskSpec {
	return model.TaskSpec{
		TaskID:     model.TaskID(model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node-1"}, 3),
		Owner:      model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node-1"},
		Executor:   "sofa.worker.v1",
		Generation: 3,
		Priority:   10,
		Resources: model.ResourceRequest{
			MilliCPU:     500,
			MemoryBytes:  256 << 20,
			GPUCount:     1,
			Architecture: "amd64",
			Affinities:   []model.Affinity{{Attribute: "runtime", Value: "docker", Weight: 50}},
			Tolerations:  []string{"gpu", "canary"},
		},
		Payload:    json.RawMessage(`{"node_addr":"worker.s1"}`),
		Inputs:     []model.ArtifactRef{{Name: "plan", BlobKey: "blobs/plan.zip", Digest: "sha256:abc", SizeBytes: 42}},
		SecretRefs: []model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: "llm_proxy"}},
	}
}

func TestTaskSpecJSONRoundTrip(t *testing.T) {
	spec := validTaskSpec()
	raw, err := json.Marshal(spec)
	require.NoError(t, err)

	var encoded map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &encoded))
	for _, key := range []string{"task_id", "owner", "executor", "generation", "priority", "resources", "payload", "inputs", "secret_refs"} {
		require.Contains(t, encoded, key)
	}

	var decoded model.TaskSpec
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, spec, decoded)
}

func TestSecretRefJSONHasNoPlaintextValueField(t *testing.T) {
	raw, err := json.Marshal(model.SecretRef{Name: "llm", Source: "SOFA_LLM_KEY", Scope: "llm_proxy"})
	require.NoError(t, err)

	var encoded map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &encoded))
	require.Len(t, encoded, 3)
	require.Contains(t, encoded, "name")
	require.Contains(t, encoded, "source")
	require.Contains(t, encoded, "scope")
}

func TestSecretRefUnmarshalRejectsUnknownInlinePlaintextFields(t *testing.T) {
	for _, field := range []string{"value", "plaintext", "secret", "token", "credential"} {
		t.Run(field, func(t *testing.T) {
			raw := []byte(`{"name":"llm","source":"SOFA_LLM_KEY","scope":"llm_proxy","` + field + `":"sk-live-inline"}`)
			var ref model.SecretRef
			require.Error(t, json.Unmarshal(raw, &ref))
		})
	}
}

func TestSecretRefValidateRejectsInlinePlaintextAndInvalidScopes(t *testing.T) {
	valid := model.SecretRef{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}
	require.NoError(t, valid.Validate())

	cases := map[string]func(*model.SecretRef){
		"raw token in name":       func(s *model.SecretRef) { s.Name = "ghp_rawsecret123456" },
		"whitespace in name":      func(s *model.SecretRef) { s.Name = "llm key" },
		"raw token in source":     func(s *model.SecretRef) { s.Source = "sk-live-0123456789" },
		"lowercase source":        func(s *model.SecretRef) { s.Source = "sofa_llm_key" },
		"whitespace source":       func(s *model.SecretRef) { s.Source = "SOFA LLM KEY" },
		"unsupported scope":       func(s *model.SecretRef) { s.Scope = "admin" },
		"empty scope":             func(s *model.SecretRef) { s.Scope = "" },
		"pem marker in source":    func(s *model.SecretRef) { s.Source = "-----BEGIN" },
		"overlong logical name":   func(s *model.SecretRef) { s.Name = string(make([]byte, 300)) },
		"duplicate inline prefix": func(s *model.SecretRef) { s.Name = "sk-live-0123456789" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			ref := valid
			mutate(&ref)
			err := ref.Validate()
			require.Error(t, err)
			require.NotContains(t, err.Error(), "sk-live-0123456789")
			require.NotContains(t, err.Error(), "ghp_rawsecret123456")
		})
	}
}

func TestTaskSpecValidateRejectsUnknownSecretScope(t *testing.T) {
	spec := validTaskSpec()
	spec.SecretRefs[0].Scope = "repository_admin"
	require.Error(t, spec.Validate())
}

func TestTaskStatusClosedEnum(t *testing.T) {
	statuses := []model.TaskStatus{
		model.TaskStatusQueued,
		model.TaskStatusClaiming,
		model.TaskStatusLaunching,
		model.TaskStatusRunning,
		model.TaskStatusWaitingHuman,
		model.TaskStatusDecisionAnswered,
		model.TaskStatusPausing,
		model.TaskStatusPaused,
		model.TaskStatusSucceeded,
		model.TaskStatusFailed,
		model.TaskStatusCanceled,
	}
	require.Len(t, statuses, 11)
	for _, status := range statuses {
		require.True(t, status.Valid(), string(status))
	}
	require.False(t, model.TaskStatus("BOGUS").Valid())
	require.True(t, model.TaskStatusSucceeded.IsTerminal())
	require.True(t, model.TaskStatusFailed.IsTerminal())
	require.True(t, model.TaskStatusCanceled.IsTerminal())
	require.False(t, model.TaskStatusRunning.IsTerminal())
}

func TestTaskIDIsDeterministicAndIdentityScoped(t *testing.T) {
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node-1", CorrelationID: "trace-a"}
	id := model.TaskID(owner, 7)
	require.Equal(t, id, model.TaskID(owner, 7))

	retraced := owner
	retraced.CorrelationID = "trace-b"
	require.Equal(t, id, model.TaskID(retraced, 7), "tracing metadata must not change identity")

	otherGeneration := model.TaskID(owner, 8)
	otherSubID := model.TaskID(model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node-2"}, 7)
	otherKind := model.TaskID(model.OwnerRef{Namespace: "sofa", Kind: "sofa.merge", ID: "run-1", SubID: "node-1"}, 7)
	require.NotEqual(t, id, otherGeneration)
	require.NotEqual(t, id, otherSubID)
	require.NotEqual(t, id, otherKind)
}

func TestTaskSpecValidateAcceptsCompleteSpec(t *testing.T) {
	require.NoError(t, validTaskSpec().Validate())
}

func TestTaskSpecValidateRejectsInvalidSpecs(t *testing.T) {
	cases := map[string]func(*model.TaskSpec){
		"missing task id":      func(s *model.TaskSpec) { s.TaskID = "" },
		"missing owner id":     func(s *model.TaskSpec) { s.Owner.ID = "" },
		"missing executor":     func(s *model.TaskSpec) { s.Executor = " " },
		"malformed payload":    func(s *model.TaskSpec) { s.Payload = json.RawMessage(`{not-json`) },
		"negative cpu":         func(s *model.TaskSpec) { s.Resources.MilliCPU = -1 },
		"negative memory":      func(s *model.TaskSpec) { s.Resources.MemoryBytes = -1 },
		"negative gpu":         func(s *model.TaskSpec) { s.Resources.GPUCount = -1 },
		"invalid toleration":   func(s *model.TaskSpec) { s.Resources.Tolerations = []string{"bad token"} },
		"empty artifact name":  func(s *model.TaskSpec) { s.Inputs[0].Name = "" },
		"empty secret source":  func(s *model.TaskSpec) { s.SecretRefs[0].Source = "" },
		"empty secret scope":   func(s *model.TaskSpec) { s.SecretRefs[0].Scope = "" },
		"negative artifact sz": func(s *model.TaskSpec) { s.Inputs[0].SizeBytes = -1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			spec := validTaskSpec()
			mutate(&spec)
			require.Error(t, spec.Validate())
		})
	}
}

func TestResourceRequestValidateRejectsInvalidAffinity(t *testing.T) {
	require.Error(t, model.ResourceRequest{Affinities: []model.Affinity{{Weight: 500}}}.Validate())
	require.Error(t, model.ResourceRequest{Affinities: []model.Affinity{{Attribute: "x", Weight: -500}}}.Validate())
}
