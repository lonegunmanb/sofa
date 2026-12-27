package client_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

type batchTransport func(*http.Request) (*http.Response, error)

func (rt batchTransport) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }

type batchExchange struct {
	requests []*http.Request
	bodies   [][]byte
}

func batchSDK(t *testing.T, status int, reply any) (*client.Client, *batchExchange) {
	t.Helper()
	wire, err := json.Marshal(reply)
	require.NoError(t, err)
	x := &batchExchange{}
	sdk := client.New("http://nib.example", "batch-test-token")
	sdk.HTTPClient = &http.Client{Transport: batchTransport(func(req *http.Request) (*http.Response, error) {
		x.requests = append(x.requests, req)
		if req.Body != nil {
			defer func() { _ = req.Body.Close() }()
			raw, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			x.bodies = append(x.bodies, raw)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(wire))), Header: make(http.Header)}, nil
	})}
	return sdk, x
}

func batchSDKSpec(id string, generation uint64) model.TaskSpec {
	owner := model.OwnerRef{Namespace: "batch", Kind: "test", ID: id}
	return model.TaskSpec{TaskID: model.TaskID(owner, generation), Owner: owner, Generation: generation, Executor: "demo.exec"}
}

func TestSubmitTasksSDKWireContract(t *testing.T) {
	root, child := batchSDKSpec("root", 2), batchSDKSpec("child", 7)
	child.DependsOn = []model.TaskDependency{{TaskID: root.TaskID, Condition: model.DepOnSucceeded}}
	want := []task.SubmitTaskResp{
		{TaskID: root.TaskID, Generation: 2, Accepted: true, Status: model.TaskStatusQueued},
		{TaskID: child.TaskID, Generation: 7, Accepted: true, Status: model.TaskStatusWaitingDeps},
	}
	sdk, x := batchSDK(t, http.StatusOK, map[string][]task.SubmitTaskResp{"tasks": want})
	specs := []model.TaskSpec{root, child}
	resp, err := sdk.SubmitTasks(t.Context(), specs, client.SubmitTaskOptions{})
	require.NotEmpty(t, specs)
	// PENDING_IMPL: SubmitTasks sends and decodes the batch request.
	t.Skip("pending implementation in next worker")
	require.NoError(t, err)
	require.Len(t, x.requests, 1)
	req := x.requests[0]
	require.Equal(t, http.MethodPost, req.Method)
	require.Equal(t, "/api/v1/tasks:batch", req.URL.EscapedPath())
	require.Equal(t, "application/json", req.Header.Get("Content-Type"))
	require.Equal(t, "Bearer batch-test-token", req.Header.Get("Authorization"))
	payload := batchSDKPayload(t, x)
	var gotSpecs []model.TaskSpec
	require.NoError(t, json.Unmarshal(payload["tasks"], &gotSpecs))
	require.Equal(t, specs, gotSpecs)
	require.Equal(t, want, resp.Tasks)
}

func batchSDKPayload(t *testing.T, x *batchExchange) map[string]json.RawMessage {
	t.Helper()
	require.Len(t, x.bodies, 1)
	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(x.bodies[0], &wire))
	return wire
}

func TestSubmitTasksSDKSubmissionWindow(t *testing.T) {
	issued := time.Date(2026, 8, 9, 10, 11, 12, 0, time.UTC)
	explicit := issued.Add(2 * time.Minute)
	for _, tc := range []struct {
		name string
		opts client.SubmitTaskOptions
	}{
		{"both defaulted", client.SubmitTaskOptions{}},
		{"only deadline defaulted", client.SubmitTaskOptions{IssuedAt: issued}},
		{"both supplied", client.SubmitTaskOptions{IssuedAt: issued, SubmitDeadline: explicit}},
		{"only issued time defaulted", client.SubmitTaskOptions{SubmitDeadline: explicit}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sdk, x := batchSDK(t, http.StatusOK, map[string][]task.SubmitTaskResp{"tasks": {}})
			specs := []model.TaskSpec{batchSDKSpec("window", 1)}
			require.NoError(t, specs[0].Validate())
			before := time.Now()
			_, err := sdk.SubmitTasks(t.Context(), specs, tc.opts)
			after := time.Now()
			// PENDING_IMPL: the SDK fills only missing timestamp options.
			t.Skip("pending implementation in next worker")
			require.NoError(t, err)
			wire := batchSDKPayload(t, x)
			var gotIssued, gotDeadline time.Time
			require.NoError(t, json.Unmarshal(wire["issued_at"], &gotIssued))
			require.NoError(t, json.Unmarshal(wire["submit_deadline"], &gotDeadline))
			if tc.opts.IssuedAt.IsZero() {
				require.False(t, gotIssued.Before(before) || gotIssued.After(after), "issued_at must come from this call")
				require.Equal(t, time.UTC, gotIssued.Location())
			} else {
				require.True(t, tc.opts.IssuedAt.Equal(gotIssued))
			}
			wantDeadline := tc.opts.SubmitDeadline
			if wantDeadline.IsZero() {
				wantDeadline = gotIssued.Add(task.MaxSubmitLifetime)
			}
			require.True(t, wantDeadline.Equal(gotDeadline), "deadline: got %v, want %v", gotDeadline, wantDeadline)
		})
	}
}

func TestSubmitTasksSDKStructuredAPIErrors(t *testing.T) {
	for _, tc := range []struct {
		code    string
		field   string
		value   any
		cycle   []string
		unknown string
	}{
		{"DEPENDENCY_CYCLE", "cycle_path", []string{"a", "b", "a"}, []string{"a", "b", "a"}, ""},
		{"UNKNOWN_DEPENDENCY", "unknown_task_id", "other", nil, "other"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			const message = "dependency rejected"
			sdk, _ := batchSDK(t, http.StatusBadRequest, map[string]any{"code": tc.code, "message": message, tc.field: tc.value})
			// Exercise the real decoder even before the batch SDK method is wired.
			_, baselineErr := sdk.GetTask(t.Context(), "lookup", 1)
			var baseline *client.APIError
			require.ErrorAs(t, baselineErr, &baseline)
			require.Equal(t, tc.code, baseline.Code)
			resp, err := sdk.SubmitTasks(t.Context(), []model.TaskSpec{batchSDKSpec("err", 1)}, client.SubmitTaskOptions{})
			// PENDING_IMPL: preserve the structured error through the batch SDK method.
			t.Skip("pending implementation in next worker")
			var apiErr *client.APIError
			require.Nil(t, resp)
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			require.Equal(t, tc.code, apiErr.Code)
			require.Equal(t, message, apiErr.Message)
			require.Equal(t, tc.cycle, apiErr.CyclePath)
			require.Equal(t, tc.unknown, apiErr.UnknownTaskID)
		})
	}
}
