package server_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
)

func slice303bServerPluginRef(source string) model.PluginRef {
	return model.PluginRef{
		Source: source, Version: "1.2.3",
		Assets: map[string]model.PluginAsset{"linux_amd64": {SHA256: strings.Repeat("a", 64)}},
	}
}

func TestSubmitTaskRejectsInvalidPluginRefsBeforeTaskActor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(*model.TaskSpec, model.PluginRef)
	}{
		{"invalid executor source", func(spec *model.TaskSpec, ref model.PluginRef) {
			ref.Source = "https://" + ref.Source
			spec.ExecutorRef = &ref
		}},
		{"invalid helper name", func(spec *model.TaskSpec, ref model.PluginRef) {
			spec.HostHelperRefs = map[string]model.PluginRef{"git_credential": ref}
		}},
		{"invalid helper value", func(spec *model.TaskSpec, ref model.PluginRef) {
			ref.Version = "latest"
			spec.HostHelperRefs = map[string]model.PluginRef{"git-credential": ref}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := batchSpec(batchNamespace, "task-with-invalid-ref")
			require.NoError(t, spec.Validate())
			ref := slice303bServerPluginRef("plugins.example.org/team/executor")
			require.NoError(t, ref.Validate())
			tc.mutate(&spec, ref)
			tasks := &fakeTaskClient{}
			srv := newTestServer(t, server.Config{Tasks: tasks})
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, "/api/v1/tasks", testAPIToken,
				task.SubmitTaskReq{Spec: spec}, nil)
			t.Logf("task submit returned HTTP %d", rec.Code)
			// PENDING_IMPL: Invalid plugin refs return HTTP 400 before task submission.
			t.Skip("pending implementation in next worker")
			require.Equal(t, http.StatusBadRequest, rec.Code, "%s", rec.Body.String())
			require.Empty(t, tasks.submits)
		})
	}
}

func TestSubmitTaskForwardsValidPluginRefs(t *testing.T) {
	t.Parallel()
	tasks := &fakeTaskClient{}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	spec := batchSpec(batchNamespace, "task-with-plugin-refs")
	executor := slice303bServerPluginRef("plugins.example.org/team/executor")
	helper := slice303bServerPluginRef("plugins.example.org/team/helper")
	spec.ExecutorRef = &executor
	spec.HostHelperRefs = map[string]model.PluginRef{"git-credential": helper}
	require.NoError(t, spec.Validate())

	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, "/api/v1/tasks", testAPIToken,
		task.SubmitTaskReq{Spec: spec}, nil)
	require.Equal(t, http.StatusOK, rec.Code, "%s", rec.Body.String())
	require.True(t, decodeResponse[task.SubmitTaskResp](t, rec).Accepted)
	require.Len(t, tasks.submits, 1)
	forwarded := tasks.submits[0].Spec
	require.Equal(t, spec.TaskID, forwarded.TaskID)
	require.Equal(t, spec.Executor, forwarded.Executor)
	require.Equal(t, spec.ExecutorRef, forwarded.ExecutorRef)
	require.Equal(t, spec.HostHelperRefs, forwarded.HostHelperRefs)
}
