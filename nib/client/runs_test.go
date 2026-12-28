package client_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

func requireRunsSDKRequest(t *testing.T, exchange *batchExchange, method, escapedPath string) *http.Request {
	t.Helper()
	require.Len(t, exchange.requests, 1)
	req := exchange.requests[0]
	require.Equal(t, method, req.Method)
	require.Equal(t, escapedPath, req.URL.EscapedPath())
	require.Equal(t, "Bearer batch-test-token", req.Header.Get("Authorization"))
	return req
}

func decodeRunsSDKObject(t *testing.T, exchange *batchExchange) map[string]json.RawMessage {
	t.Helper()
	require.Len(t, exchange.bodies, 1)
	var body map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(exchange.bodies[0], &body))
	return body
}

func TestRunsSDKExplicitClearsOnWire(t *testing.T) {
	cases := []struct {
		name     string
		labels   map[string]string
		nodes    []client.PlannedNode
		wantKeys bool
	}{
		{"nil omits", nil, nil, false},
		{"empty clears", map[string]string{}, []client.PlannedNode{}, true},
	}
	t.Run("UpsertRun", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sdk, exchange := batchSDK(t, http.StatusOK, client.RunRecord{RunID: "clear-run", Namespace: "team"})
				_, err := sdk.UpsertRun(t.Context(), client.UpsertRunRequest{
					RunID:        "clear-run",
					Namespace:    "team",
					Labels:       tc.labels,
					PlannedNodes: tc.nodes,
				})
				require.NoError(t, err)
				body := decodeRunsSDKObject(t, exchange)
				requireRunCollections(t, body, tc.wantKeys)
			})
		}
	})
	t.Run("SubmitTasksWithRun", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sdk, exchange := batchSDK(t, http.StatusOK, client.SubmitTasksResponse{Tasks: []task.SubmitTaskResp{}})
				run := &client.UpsertRunRequest{
					RunID:        "clear-run",
					Namespace:    "team",
					Labels:       tc.labels,
					PlannedNodes: tc.nodes,
				}
				_, err := sdk.SubmitTasksWithRun(t.Context(), []model.TaskSpec{batchSDKSpec("clear", 1)}, run, client.SubmitTaskOptions{})
				require.NoError(t, err)
				body := decodeRunsSDKObject(t, exchange)
				rawRun, ok := body["run"]
				require.True(t, ok, "batch payload must include run")
				var runBody map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(rawRun, &runBody))
				requireRunCollections(t, runBody, tc.wantKeys)
			})
		}
	})
}

func requireRunCollections(t *testing.T, body map[string]json.RawMessage, wantKeys bool) {
	t.Helper()
	if !wantKeys {
		require.NotContains(t, body, "labels")
		require.NotContains(t, body, "planned_nodes")
		return
	}
	require.Contains(t, body, "labels")
	require.Contains(t, body, "planned_nodes")
	require.JSONEq(t, "{}", string(body["labels"]))
	require.JSONEq(t, "[]", string(body["planned_nodes"]))
}

func TestRunsSDKUpsertWireContract(t *testing.T) {
	req := client.UpsertRunRequest{RunID: "release", Namespace: "team", Service: "build", RunKind: "release", DisplayName: "Release café", Labels: map[string]string{"stage": "ci"}, PlannedNodes: []client.PlannedNode{{TaskID: "publish"}}}
	created := time.Date(2026, 9, 2, 3, 4, 5, 0, time.UTC)
	want := client.RunRecord{RunID: req.RunID, Namespace: req.Namespace, Service: req.Service, RunKind: req.RunKind, DisplayName: req.DisplayName, Labels: req.Labels, PlannedNodes: req.PlannedNodes, TaskIDs: []string{"validate"}, CreatedAt: created, UpdatedAt: created.Add(time.Minute)}
	sdk, exchange := batchSDK(t, http.StatusOK, want)
	got, err := sdk.UpsertRun(t.Context(), req)
	require.NoError(t, err)
	wire := requireRunsSDKRequest(t, exchange, http.MethodPost, "/api/v1/runs")
	require.Equal(t, "application/json", wire.Header.Get("Content-Type"))
	require.Empty(t, wire.URL.RawQuery)
	require.Len(t, exchange.bodies, 1)
	require.JSONEq(t, `{"run_id":"release","namespace":"team","service":"build","run_kind":"release","display_name":"Release café","labels":{"stage":"ci"},"planned_nodes":[{"task_id":"publish"}]}`, string(exchange.bodies[0]))
	require.Equal(t, &want, got)
}

func TestRunsSDKListFilterWireContract(t *testing.T) {
	for _, tc := range []struct {
		name   string
		filter client.RunFilter
		query  url.Values
	}{
		{"escaped and trimmed", client.RunFilter{Namespace: " team ", Service: " build+test & verify ", RunKind: " release / café ", Status: " RUNNING ", Limit: 17}, url.Values{"namespace": {"team"}, "service": {"build+test & verify"}, "run_kind": {"release / café"}, "status": {"RUNNING"}, "limit": {"17"}}},
		{"blank omitted", client.RunFilter{Namespace: " ", Service: "\t", RunKind: " ", Status: " ", Limit: 0}, url.Values{}},
		{"server validates negative limit", client.RunFilter{Limit: -1}, url.Values{"limit": {"-1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := client.ListRunsResponse{Runs: []client.RunSummary{{RunRecord: client.RunRecord{RunID: "r", Namespace: "team"}, Status: "RUNNING", TaskCounts: map[string]int{"QUEUED": 2}}}}
			sdk, exchange := batchSDK(t, http.StatusOK, want)
			got, err := sdk.ListRuns(t.Context(), tc.filter)
			require.NoError(t, err)
			wire := requireRunsSDKRequest(t, exchange, http.MethodGet, "/api/v1/runs")
			require.Equal(t, tc.query, wire.URL.Query())
			require.Empty(t, exchange.bodies)
			require.Equal(t, &want, got)
		})
	}
}

func TestRunsSDKDetailAndTopologyEscapeRunID(t *testing.T) {
	const id, path = "team/release ?#% café", "/api/v1/runs/team%2Frelease%20%3F%23%25%20caf%C3%A9"
	summary := client.RunSummary{RunRecord: client.RunRecord{RunID: id, Namespace: "team"}, Status: "RUNNING"}
	t.Run("detail", func(t *testing.T) {
		sdk, exchange := batchSDK(t, http.StatusOK, summary)
		got, err := sdk.GetRun(t.Context(), id)
		require.NoError(t, err)
		wire := requireRunsSDKRequest(t, exchange, http.MethodGet, path)
		require.Empty(t, wire.URL.RawQuery)
		require.Equal(t, &summary, got)
	})
	t.Run("topology", func(t *testing.T) {
		want := client.RunTopologyResponse{Run: summary, Nodes: []client.TopologyNode{{TaskID: "real", Status: "RUNNING", StageSnapshot: json.RawMessage(`{"step":"build"}`)}, {TaskID: "planned", Status: "PLANNED", Planned: true}}, Edges: []client.TopologyEdge{{From: "real", To: "planned", EdgeKind: "logical"}}}
		sdk, exchange := batchSDK(t, http.StatusOK, want)
		got, err := sdk.GetRunTopology(t.Context(), id)
		require.NoError(t, err)
		wire := requireRunsSDKRequest(t, exchange, http.MethodGet, path+"/topology")
		require.Empty(t, wire.URL.RawQuery)
		require.Equal(t, &want, got)
	})
}

func TestSubmitTasksWithRunSDKWireContract(t *testing.T) {
	spec := batchSDKSpec("root", 7)
	want := client.SubmitTasksResponse{Tasks: []task.SubmitTaskResp{{TaskID: spec.TaskID, Generation: 7, Accepted: true, Status: model.TaskStatusQueued}}}
	run := &client.UpsertRunRequest{RunID: "build", Service: "ci", RunKind: "release", Labels: map[string]string{"ref": "main"}, PlannedNodes: []client.PlannedNode{{TaskID: "future"}}}
	issued := time.Date(2026, 9, 2, 3, 4, 5, 0, time.UTC)
	opts := client.SubmitTaskOptions{IssuedAt: issued, SubmitDeadline: issued.Add(time.Minute)}
	sdk, exchange := batchSDK(t, http.StatusOK, want)
	got, err := sdk.SubmitTasksWithRun(t.Context(), []model.TaskSpec{spec}, run, opts)
	old, older := batchSDK(t, http.StatusOK, want)
	legacy, legacyErr := old.SubmitTasks(t.Context(), []model.TaskSpec{spec}, opts)
	require.NoError(t, legacyErr)
	require.Equal(t, &want, legacy)
	legacyWire := batchSDKPayload(t, older)
	require.NotContains(t, legacyWire, "run")
	require.NoError(t, err)
	wire := requireRunsSDKRequest(t, exchange, http.MethodPost, "/api/v1/tasks:batch")
	require.Equal(t, "application/json", wire.Header.Get("Content-Type"))
	body := batchSDKPayload(t, exchange)
	require.JSONEq(t, `{"run_id":"build","namespace":"","service":"ci","run_kind":"release","labels":{"ref":"main"},"planned_nodes":[{"task_id":"future"}]}`, string(body["run"]))
	delete(body, "run")
	require.Equal(t, legacyWire, body)
	require.Equal(t, &want, got)
}

func TestRunsSDKDecodesAPIErrors(t *testing.T) {
	req := client.UpsertRunRequest{RunID: "run", Namespace: "team"}
	spec := batchSDKSpec("batch", 1)
	for _, tc := range []struct {
		name, code string
		status     int
		call       func(*client.Client) error
	}{
		{"upsert", "RUN_NAMESPACE_CONFLICT", 409, func(c *client.Client) error { _, err := c.UpsertRun(t.Context(), req); return err }},
		{"list", "INVALID_INPUT", 400, func(c *client.Client) error {
			_, err := c.ListRuns(t.Context(), client.RunFilter{Limit: -1})
			return err
		}},
		{"detail", "RUN_NOT_FOUND", 404, func(c *client.Client) error { _, err := c.GetRun(t.Context(), req.RunID); return err }},
		{"topology", "TASK_SERVICE_ERROR", 502, func(c *client.Client) error { _, err := c.GetRunTopology(t.Context(), req.RunID); return err }},
		{"batch", "BATCH_PARTIAL_RETRYABLE", 503, func(c *client.Client) error {
			_, err := c.SubmitTasksWithRun(t.Context(), []model.TaskSpec{spec}, &req, client.SubmitTaskOptions{})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sdk, exchange := batchSDK(t, tc.status, map[string]string{"code": tc.code, "message": "message from server"})
			err := tc.call(sdk)
			var apiErr *client.APIError
			require.ErrorAs(t, err, &apiErr)
			require.Len(t, exchange.requests, 1)
			require.Equal(t, &client.APIError{StatusCode: tc.status, Code: tc.code, Message: "message from server"}, apiErr)
		})
	}
}
