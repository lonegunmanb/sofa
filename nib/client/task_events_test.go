package client_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestGetTaskEventsBuildsScopedQueryAndDecodes(t *testing.T) {
	ts := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	var gotPath, gotQuery, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(task.GetTaskEventsResp{
			Found:      true,
			TaskID:     "task/1",
			Generation: 2,
			Status:     model.TaskStatusRunning,
			Total:      1,
			Events:     []task.TaskLogEvent{{Timestamp: ts, Kind: "assistant_message_delta", Text: "hi"}},
		})
	}))
	defer srv.Close()

	resp, err := client.New(srv.URL, "secret-token").GetTaskEvents(context.Background(), task.GetTaskEventsReq{
		TaskID: "task/1", Generation: 2, Epoch: 3, TailLines: 5,
	})
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/tasks/task%2F1/events", gotPath)
	assert.Equal(t, "epoch=3&generation=2&tail_lines=5", gotQuery)
	assert.Equal(t, "Bearer secret-token", gotAuth)
	assert.True(t, resp.Found)
	assert.Equal(t, model.TaskStatusRunning, resp.Status)
	require.Len(t, resp.Events, 1)
	assert.Equal(t, "hi", resp.Events[0].Text)
}

func TestGetTaskEventsRejectsInvalidInputBeforeHTTP(t *testing.T) {
	c := client.New("http://127.0.0.1:1", "")
	_, err := c.GetTaskEvents(context.Background(), task.GetTaskEventsReq{TaskID: "  "})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "task_id is required")

	_, err = c.GetTaskEvents(context.Background(), task.GetTaskEventsReq{TaskID: "t1", TailLines: -1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tail_lines must be non-negative")
}

func TestGetTaskEventsPreservesNotFoundAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"TASK_NOT_FOUND","message":"task not found"}`))
	}))
	defer srv.Close()
	_, err := client.New(srv.URL, "").GetTaskEvents(context.Background(), task.GetTaskEventsReq{TaskID: "missing"})
	require.Error(t, err)
	var apiErr *client.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
	assert.Equal(t, "TASK_NOT_FOUND", apiErr.Code)
}
