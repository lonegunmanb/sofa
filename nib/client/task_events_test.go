package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListTaskEventsEncodesQueryAndDecodesResponse(t *testing.T) {
	var gotPath, gotQuery, gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		resp := task.ListTaskEventsResp{
			TaskID: "task-1", Generation: 2, Truncated: true,
			Events: []task.TaskEvent{{
				EventID: "e1", TaskID: "task-1", Generation: 2, Type: "harness.assistant_message",
				CreatedAt: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
			}},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	resp, err := New(ts.URL, "secret-token").ListTaskEvents(context.Background(), "task-1", 2, 5)
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/tasks/task-1/events", gotPath)
	assert.Equal(t, "generation=2&tail_lines=5", gotQuery)
	assert.Equal(t, "Bearer secret-token", gotAuth)
	assert.Equal(t, uint64(2), resp.Generation)
	assert.True(t, resp.Truncated)
	require.Len(t, resp.Events, 1)
	assert.Equal(t, "e1", resp.Events[0].EventID)
	assert.Equal(t, TopicTaskLogs, "nib.task.logs")
}

func TestListTaskEventsPropagatesAPIError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"TASK_NOT_FOUND","message":"missing"}`))
	}))
	defer ts.Close()
	_, err := New(ts.URL, "").ListTaskEvents(context.Background(), "missing", 0, 0)
	require.Error(t, err)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}
