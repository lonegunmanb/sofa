package server_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
)

type fakeTaskEventClient struct {
	*fakeTaskClient
	calls []task.GetTaskEventsReq
	fn    func(context.Context, *task.GetTaskEventsReq) (*task.GetTaskEventsResp, error)
}

func (f *fakeTaskEventClient) GetTaskEvents(ctx context.Context, req *task.GetTaskEventsReq) (*task.GetTaskEventsResp, error) {
	f.calls = append(f.calls, *req)
	if f.fn != nil {
		return f.fn(ctx, req)
	}
	return &task.GetTaskEventsResp{Found: false}, nil
}

func TestTaskEventsEndpointProjectsBoundedLedger(t *testing.T) {
	ts := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	events := &fakeTaskEventClient{
		fakeTaskClient: &fakeTaskClient{},
		fn: func(_ context.Context, req *task.GetTaskEventsReq) (*task.GetTaskEventsResp, error) {
			return &task.GetTaskEventsResp{
				Found:      true,
				TaskID:     req.TaskID,
				Generation: req.Generation,
				Status:     model.TaskStatusRunning,
				Total:      2,
				Truncated:  true,
				Events: []task.TaskLogEvent{
					{Timestamp: ts, RunID: "run-1", NodeAddr: "worker.one", Epoch: 3, Kind: "assistant_message_delta", Text: "hi"},
					{Timestamp: ts.Add(time.Second), RunID: "run-1", NodeAddr: "worker.one", Epoch: 3, Kind: "tool_shell_output", Text: "ok"},
				},
			}, nil
		},
	}
	srv := newTestServer(t, server.Config{Tasks: events})
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodGet,
		"/api/v1/tasks/task-1/events?generation=2&epoch=3&tail_lines=5", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	resp := decodeResponse[task.GetTaskEventsResp](t, rec)
	assert.True(t, resp.Found)
	assert.Equal(t, model.TaskStatusRunning, resp.Status)
	require.Len(t, resp.Events, 2)
	assert.Equal(t, "assistant_message_delta", resp.Events[0].Kind)
	require.Len(t, events.calls, 1)
	assert.Equal(t, task.GetTaskEventsReq{TaskID: "task-1", Generation: 2, Epoch: 3, TailLines: 5}, events.calls[0])

	events.fn = func(context.Context, *task.GetTaskEventsReq) (*task.GetTaskEventsResp, error) {
		return &task.GetTaskEventsResp{Found: false}, nil
	}
	rec = doJSONRequest(t, srv.PublicHandler(), http.MethodGet, "/api/v1/tasks/missing/events", testAPIToken, nil, nil)
	require.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "TASK_NOT_FOUND", decodeResponse[map[string]string](t, rec)["code"])
}

func TestTaskEventsEndpointValidatesQueriesAndUnsupportedClient(t *testing.T) {
	events := &fakeTaskEventClient{fakeTaskClient: &fakeTaskClient{}}
	srv := newTestServer(t, server.Config{Tasks: events})
	h := srv.PublicHandler()
	for _, query := range []string{
		"generation=bad", "epoch=bad", "tail_lines=", "tail_lines=0", "tail_lines=-1", "tail_lines=abc",
	} {
		rec := doJSONRequest(t, h, http.MethodGet, "/api/v1/tasks/t1/events?"+query, testAPIToken, nil, nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code, query)
		assert.Equal(t, "INVALID_INPUT", decodeResponse[map[string]string](t, rec)["code"], query)
	}
	assert.Empty(t, events.calls)

	plain := newTestServer(t, server.Config{Tasks: &fakeTaskClient{}})
	rec := doJSONRequest(t, plain.PublicHandler(), http.MethodGet, "/api/v1/tasks/t1/events", testAPIToken, nil, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "TASK_EVENTS_UNAVAILABLE", decodeResponse[map[string]string](t, rec)["code"])
}
