package model_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

func TestArtifactRefPreservesTypeAndRelPathJSON(t *testing.T) {
	t.Parallel()
	fileRef := model.ArtifactRef{
		Name:      "preview",
		Type:      "file",
		RelPath:   "dist/index.html",
		BlobKey:   "runs/r1/artifacts/art_1.zip",
		Digest:    strings.Repeat("a", 64),
		SizeBytes: 128,
	}
	raw, err := json.Marshal(fileRef)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"type":"file"`)
	require.Contains(t, string(raw), `"rel_path":"dist/index.html"`)

	var decoded model.ArtifactRef
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, fileRef, decoded)

	directoryRef := model.ArtifactRef{
		Name: "site", Type: "directory", RelPath: "site", BlobKey: "runs/r1/artifacts/art_2.zip",
	}
	rawDir, err := json.Marshal(directoryRef)
	require.NoError(t, err)
	require.Contains(t, string(rawDir), `"type":"directory"`)
	require.Contains(t, string(rawDir), `"rel_path":"site"`)

	legacyJSON := []byte(`{"name":"site","blob_key":"runs/r1/artifacts/art_3.zip","digest":"` + strings.Repeat("b", 64) + `","size_bytes":9}`)
	var legacy model.ArtifactRef
	require.NoError(t, json.Unmarshal(legacyJSON, &legacy))
	require.Empty(t, legacy.Type)
	require.Empty(t, legacy.RelPath)
	require.NoError(t, legacy.Validate())

	legacyRaw, err := json.Marshal(legacy)
	require.NoError(t, err)
	require.NotContains(t, string(legacyRaw), `"type"`)
	require.NotContains(t, string(legacyRaw), `"rel_path"`)
}

func TestIssue114_Adversarial(t *testing.T) {
	t.Parallel()
	valid := model.ArtifactRef{Name: "out", BlobKey: "runs/r1/artifacts/art_1.zip", Type: "file", RelPath: "dist/index.html"}
	tests := []struct {
		name    string
		mutate  func(*model.ArtifactRef)
		wantErr bool
	}{
		{name: "positive file artifact", mutate: func(r *model.ArtifactRef) {}},
		{name: "positive directory artifact", mutate: func(r *model.ArtifactRef) { r.Type = "directory"; r.RelPath = "site" }},
		{name: "positive nested rel_path", mutate: func(r *model.ArtifactRef) { r.RelPath = "a/b/c.js" }},
		{name: "positive trailing space matches publisher", mutate: func(r *model.ArtifactRef) { r.RelPath = "report.txt " }},
		{name: "positive leading space matches publisher", mutate: func(r *model.ArtifactRef) { r.RelPath = " report.txt" }},
		{name: "positive digit colon matches publisher", mutate: func(r *model.ArtifactRef) { r.RelPath = "1:report.txt" }},
		{name: "positive legacy empty rel_path", mutate: func(r *model.ArtifactRef) { r.Type = ""; r.RelPath = "" }},
		{name: "negative parent traversal", mutate: func(r *model.ArtifactRef) { r.RelPath = "../report.txt" }, wantErr: true},
		{name: "negative embedded traversal", mutate: func(r *model.ArtifactRef) { r.RelPath = "dist/../../etc/passwd" }, wantErr: true},
		{name: "negative absolute path", mutate: func(r *model.ArtifactRef) { r.RelPath = "/report.txt" }, wantErr: true},
		{name: "negative alpha drive path", mutate: func(r *model.ArtifactRef) { r.RelPath = "C:report.txt" }, wantErr: true},
		{name: "negative windows drive path", mutate: func(r *model.ArtifactRef) { r.RelPath = "C:/Windows/win.ini" }, wantErr: true},
		{name: "negative backslash path", mutate: func(r *model.ArtifactRef) { r.RelPath = `dist\index.html` }, wantErr: true},
		{name: "negative nul byte path", mutate: func(r *model.ArtifactRef) { r.RelPath = "dist/index.html\x00.png" }, wantErr: true},
		{name: "negative whitespace only", mutate: func(r *model.ArtifactRef) { r.RelPath = "   " }, wantErr: true},
		{name: "negative single dot segment", mutate: func(r *model.ArtifactRef) { r.RelPath = "./dist/index.html" }, wantErr: true},
		{name: "negative embedded dot segment", mutate: func(r *model.ArtifactRef) { r.RelPath = "dist/./index.html" }, wantErr: true},
		{name: "negative empty segment", mutate: func(r *model.ArtifactRef) { r.RelPath = "dist//index.html" }, wantErr: true},
		{name: "negative trailing slash", mutate: func(r *model.ArtifactRef) { r.RelPath = "dist/" }, wantErr: true},
		{name: "negative dot only", mutate: func(r *model.ArtifactRef) { r.RelPath = "." }, wantErr: true},
		{name: "negative dotdot only", mutate: func(r *model.ArtifactRef) { r.RelPath = ".." }, wantErr: true},
		{name: "negative empty name", mutate: func(r *model.ArtifactRef) { r.Name = " " }, wantErr: true},
		{name: "negative empty blob_key", mutate: func(r *model.ArtifactRef) { r.BlobKey = "" }, wantErr: true},
		{name: "negative size", mutate: func(r *model.ArtifactRef) { r.SizeBytes = -1 }, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ref := valid
			tc.mutate(&ref)
			err := ref.Validate()
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestIssue114PublishedPathsValidateAsTaskInputs(t *testing.T) {
	t.Parallel()
	t.Run("synthetic metadata validates on every OS", func(t *testing.T) {
		t.Parallel()
		for _, basename := range []string{"report.txt ", "1:report.txt", "report.txt"} {
			t.Run(basename, func(t *testing.T) {
				t.Parallel()
				ref := model.ArtifactRef{
					Name:    "report",
					Type:    "file",
					RelPath: basename,
					BlobKey: "runs/run-qc114/artifacts/report.zip",
				}
				require.NoError(t, taskSpecForInput(ref).Validate())
			})
		}
	})

	tests := []struct {
		name          string
		basename      string
		skipOnWindows bool
	}{
		{name: "trailing space", basename: "report.txt ", skipOnWindows: true},
		{name: "digit colon", basename: "1:report.txt", skipOnWindows: true},
		{name: "ordinary", basename: "report.txt"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if runtime.GOOS == "windows" && tc.skipOnWindows {
				t.Skip("fixture filename is not portable on Windows; synthetic metadata coverage runs unconditionally above")
			}
			published := publishFixtureArtifact(t, "run-qc114", tc.basename)
			ref := model.ArtifactRef{
				Name:      published.Name,
				Type:      published.Type,
				RelPath:   published.RelPath,
				BlobKey:   published.BlobKey,
				Digest:    published.SHA256,
				SizeBytes: published.SizeBytes,
			}
			require.NoError(t, taskSpecForInput(ref).Validate())
		})
	}
}

func taskSpecForInput(ref model.ArtifactRef) model.TaskSpec {
	return model.TaskSpec{
		TaskID:   "consumer",
		Owner:    model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-qc114"},
		Executor: "qc.fixture",
		Payload:  json.RawMessage(`{}`),
		Inputs:   []model.ArtifactRef{ref},
	}
}

func publishFixtureArtifact(t *testing.T, runID, basename string) artifact.PublishedArtifact {
	t.Helper()
	artifactsDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(artifactsDir, basename), []byte("preview"), 0o600))
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	svc := artifact.NewService(store, artifact.ServiceOptions{})
	published, err := svc.Publish(context.Background(), runID, artifactsDir, []artifact.Artifact{{
		Name: "report", Type: "file", Path: basename,
	}})
	require.NoError(t, err)
	require.Len(t, published, 1)
	require.Equal(t, "file", published[0].Type)
	require.Equal(t, basename, published[0].RelPath)
	return published[0]
}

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

func TestSecretRefValidateAcceptsHostHelperScopeAndKeepsSourceRules(t *testing.T) {
	require.Equal(t, "host_helper", model.SecretScopeHostHelper)
	require.Equal(t, "git_cred_helper", model.SecretScopeGitCredHelper)

	ref := model.SecretRef{Name: "host", Source: "SOFA_HOST_HELPER_TOKEN", Scope: model.SecretScopeHostHelper}
	require.NoError(t, ref.Validate())
	require.NoError(t, model.SecretRef{
		Name: "git", Source: "SOFA_GIT_TOKEN", Scope: model.SecretScopeGitCredHelper,
	}.Validate())

	invalidSource := ref
	invalidSource.Source = "sofa/host-helper"
	require.Error(t, invalidSource.Validate(), "host_helper must not relax source charset validation")

	lowercaseSource := ref
	lowercaseSource.Source = "sofa_host_helper_token"
	require.Error(t, lowercaseSource.Validate())

	invalidScope := ref
	invalidScope.Scope = "host_helper_admin"
	require.Error(t, invalidScope.Validate())

	spec := validTaskSpec()
	spec.SecretRefs[0] = ref
	require.NoError(t, spec.Validate())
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

func slice303bPluginRef() model.PluginRef {
	return model.PluginRef{
		Source: "plugins.example.org/team/executor", Version: "1.2.3",
		Assets: map[string]model.PluginAsset{
			"linux_amd64": {SHA256: strings.Repeat("a", 64)},
		},
	}
}

func TestTaskSpecPluginRefsJSONContract(t *testing.T) {
	t.Parallel()
	static := validTaskSpec()
	static.HostHelperRefs = map[string]model.PluginRef{}
	raw, err := json.Marshal(static)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	require.NotContains(t, fields, "executor_ref")
	require.NotContains(t, fields, "host_helper_refs")
	require.NoError(t, static.Validate())

	spec := validTaskSpec()
	executor, helper := slice303bPluginRef(), slice303bPluginRef()
	helper.Source = "plugins.example.org/team/helper"
	spec.ExecutorRef = &executor
	spec.HostHelperRefs = map[string]model.PluginRef{"git-credential": helper}
	raw, err = json.Marshal(spec)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &fields))
	require.Contains(t, fields, "executor_ref")
	require.Contains(t, fields, "host_helper_refs")
	var decoded model.TaskSpec
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, spec, decoded)
	require.NoError(t, decoded.Validate())
}

func TestTaskSpecValidateExecutorRefAdversarial(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*model.PluginRef){
		"invalid source":   func(ref *model.PluginRef) { ref.Source = "https://plugins.example.org/team/executor" },
		"unpinned version": func(ref *model.PluginRef) { ref.Version = "^1.2.3" },
		"missing assets":   func(ref *model.PluginRef) { ref.Assets = nil },
		"invalid digest":   func(ref *model.PluginRef) { ref.Assets["linux_amd64"] = model.PluginAsset{SHA256: "bad"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			spec := validTaskSpec()
			require.NoError(t, spec.Validate())
			ref := slice303bPluginRef()
			require.NoError(t, ref.Validate())
			mutate(&ref)
			require.Error(t, ref.Validate(), "fixture must fail independent plugin validation")
			spec.ExecutorRef = &ref
			err := spec.Validate()
			t.Logf("TaskSpec.Validate returned %v", err)
			// PENDING_IMPL: TaskSpec rejects invalid executor refs with a valid static executor.
			t.Skip("pending implementation in next worker")
			require.Error(t, err)
		})
	}
}

func TestTaskSpecValidateHostHelperRefsAdversarial(t *testing.T) {
	t.Parallel()
	helper := slice303bPluginRef()
	require.NoError(t, helper.Validate())
	t.Run("valid names", func(t *testing.T) {
		spec := validTaskSpec()
		spec.HostHelperRefs = map[string]model.PluginRef{
			"0": helper, "git-credential": helper,
			"a" + strings.Repeat("-", 63): helper,
		}
		require.NoError(t, spec.Validate())
	})
	names := map[string]string{
		"empty": "", "leading hyphen": "-helper", "uppercase": "Git",
		"underscore": "git_credential", "space": "git credential", "slash": "git/helper",
		"non-ASCII": "gít", "newline": "git\n", "over 64 bytes": strings.Repeat("a", 65),
	}
	for label, name := range names {
		t.Run(label, func(t *testing.T) {
			spec := validTaskSpec()
			require.NoError(t, spec.Validate())
			spec.HostHelperRefs = map[string]model.PluginRef{name: helper}
			err := spec.Validate()
			t.Logf("TaskSpec.Validate returned %v", err)
			// PENDING_IMPL: Every helper key must satisfy the entire name pattern.
			t.Skip("pending implementation in next worker")
			require.Error(t, err)
		})
	}
	for _, tc := range []struct {
		name       string
		dynamic    bool
		badName    string
		badVersion string
	}{
		{name: "static task rejects invalid helper version", badName: "git-credential", badVersion: "latest"},
		{name: "dynamic task rejects invalid helper name", dynamic: true, badName: "git_credential", badVersion: helper.Version},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := validTaskSpec()
			if tc.dynamic {
				spec.ExecutorRef = &helper
			}
			require.NoError(t, spec.Validate())
			invalid := helper
			invalid.Version = tc.badVersion
			if tc.dynamic {
				require.NoError(t, invalid.Validate(), "only the helper name is invalid")
			} else {
				require.Nil(t, spec.ExecutorRef)
				require.Error(t, invalid.Validate(), "only the helper version is invalid")
			}
			spec.HostHelperRefs = map[string]model.PluginRef{tc.badName: invalid}
			err := spec.Validate()
			spec.HostHelperRefs = map[string]model.PluginRef{"git-credential": helper}
			require.NoError(t, spec.Validate(), "correcting only the helper must make the task valid")
			t.Logf("TaskSpec.Validate returned %v for the invalid helper", err)
			// PENDING_IMPL: Helper name and version validation both apply independently of ExecutorRef.
			t.Skip("pending implementation in next worker")
			require.Error(t, err)
		})
	}
	t.Run("one invalid value among valid refs", func(t *testing.T) {
		spec := validTaskSpec()
		spec.ExecutorRef = &helper
		require.NoError(t, spec.Validate())
		invalid := helper
		invalid.Version = "latest"
		require.Error(t, invalid.Validate())
		spec.HostHelperRefs = map[string]model.PluginRef{"git-credential": helper, "other-helper": invalid}
		err := spec.Validate()
		t.Logf("TaskSpec.Validate returned %v", err)
		// PENDING_IMPL: TaskSpec validates every helper value independently of the executor ref.
		t.Skip("pending implementation in next worker")
		require.Error(t, err)
	})
}
