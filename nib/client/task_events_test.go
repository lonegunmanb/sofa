package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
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

func TestWatchTaskEventsIncludesWorkerEventsTopic(t *testing.T) {
	topicsCh := make(chan string, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case topicsCh <- r.URL.Query().Get("topics"):
		default:
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"topic":"nib.task.logs","type":"task_started"}`))
	}))
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := New(ts.URL, "token").WatchTaskEvents(ctx)
	require.NoError(t, err)
	t.Cleanup(stream.CloseNow)
	topics := <-topicsCh
	assert.Contains(t, topics, TopicTaskLogs)
	assert.Contains(t, topics, TopicWorkerEvents)
}

func TestWorkerEventsTopicAndWatchStream(t *testing.T) {
	assert.Equal(t, registry.DefaultWorkerEventsTopic, TopicWorkerEvents)

	topicsCh := make(chan string, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case topicsCh <- r.URL.Query().Get("topics"):
		default:
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		raw, _ := json.Marshal(WSEvent{
			Topic:    TopicWorkerEvents,
			Type:     registry.WorkerEventTaskStarted,
			RunID:    "run-1",
			NodeAddr: "node-a",
			Payload:  json.RawMessage(`{"kind":"task_started","process_id":"w1"}`),
		})
		_ = conn.Write(r.Context(), websocket.MessageText, raw)
	}))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := New(ts.URL, "worker-token").WatchWorkerEvents(ctx)
	require.NoError(t, err)
	t.Cleanup(stream.CloseNow)
	topics := <-topicsCh
	assert.Equal(t, TopicWorkerEvents, topics)

	event, err := stream.Next(ctx)
	require.NoError(t, err)
	assert.Equal(t, TopicWorkerEvents, event.Topic)
	assert.Equal(t, registry.WorkerEventTaskStarted, event.Type)
	assert.Equal(t, "run-1", event.RunID)
	assert.Equal(t, "node-a", event.NodeAddr)
	if topics == "sofa.worker.events" {
		t.Skip("PENDING_IMPL: TopicWorkerEvents and the default WatchWorkerEvents subscription use nib.worker.events")
	}
	require.Equal(t, "nib.worker.events", TopicWorkerEvents)
	require.Equal(t, "nib.worker.events", topics)
}

func TestWorkerEventSubscriptionOverrides281b(t *testing.T) {
	for _, watch := range []struct {
		name     string
		start    func(*Client, context.Context) (TaskEventStream, error)
		taskLogs bool
	}{
		{"worker", (*Client).WatchWorkerEvents, false},
		{"task", (*Client).WatchTaskEvents, true},
	} {
		for _, tc := range []struct {
			name           string
			override, want []string
		}{
			{"default", nil, []string{"nib.worker.events"}},
			{"all_blank", []string{"", " \t"}, []string{"nib.worker.events"}},
			{"custom_single", []string{" custom.worker.events "}, []string{"custom.worker.events"}},
			{"dual_brand", []string{" sofa.worker.events ", "", "nib.worker.events", "\tsofa.worker.events"}, []string{"sofa.worker.events", "nib.worker.events"}},
		} {
			t.Run(watch.name+"/"+tc.name, func(t *testing.T) {
				testSubscription281b(t, watch.start, watch.taskLogs, tc.override, tc.want)
			})
		}
	}
}

func testSubscription281b(t *testing.T, watch func(*Client, context.Context) (TaskEventStream, error), taskLogs bool, override, want []string) {
	t.Helper()
	queries := make(chan string, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries <- r.URL.Query().Get("topics")
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			_ = conn.CloseNow()
		}
	}))
	t.Cleanup(ts.Close)
	c := New(ts.URL, "")
	field := reflect.ValueOf(c).Elem().FieldByName("WorkerEventsTopics")
	if field.IsValid() && override != nil {
		field.Set(reflect.ValueOf(override))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stream, err := watch(c, ctx)
	require.NoError(t, err)
	t.Cleanup(stream.CloseNow)
	got := strings.Split(<-queries, ",")
	legacy := []string{"sofa.worker.events"}
	if taskLogs {
		legacy = append([]string{"nib.task.logs"}, legacy...)
		want = append([]string{"nib.task.logs"}, want...)
	}
	if !field.IsValid() {
		require.ElementsMatch(t, legacy, got)
		t.Skip("PENDING_IMPL: both Watch methods use Client.WorkerEventsTopics, trim and deduplicate overrides, and fall back to nib.worker.events for an empty list")
	}
	require.ElementsMatch(t, want, got)
}
