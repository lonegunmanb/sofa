package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

func TestSlice215cStandaloneRegistrationAppID(t *testing.T) {
	cases := []struct {
		name    string
		flag    string
		env     string
		wantApp string
	}{
		{name: "generated sofa default", flag: "", env: "", wantApp: ""},
		{name: "env app id", flag: "", env: "env-worker", wantApp: "env-worker"},
		{name: "flag overrides env app id", flag: "flag-worker", env: "env-worker", wantApp: "flag-worker"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{}
			if tc.env != "" {
				env["APP_ID"] = tc.env
			}
			_, resolvedAppID, _, _, _ := resolveWorkerEndpoints(
				workerCommandConfig{appID: tc.flag}, mapLookupEnv(env))
			assert.Equal(t, tc.wantApp, resolvedAppID)

			opts := captureFactoryOptions(t, func() error {
				return startStandaloneWorker(context.Background(), &cobra.Command{},
					&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
					&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir(), appID: resolvedAppID},
					nil,
					func() daprclient.Client { return &recordingDaprClient{} })
			})
			reg := &qcMatrixRegistry{}
			opts.Registry = reg
			opts.Tasks = &nopWorkerTaskClient{}
			opts.Executors = nibexecutor.NewBuiltinExecutor()
			wd, err := newTaskWorkerFromRuntimeOptions(opts)
			require.NoError(t, err)
			t.Cleanup(wd.Stop)

			_, err = wd.RegisterOnce(context.Background())
			require.NoError(t, err)
			got := reg.registration()
			require.NotNil(t, got)
			require.NotEmpty(t, got.ProcessID)
			if tc.wantApp != "" {
				assert.Equal(t, tc.wantApp, got.AppID)
			} else {
				assert.Equal(t, "sofa-worker-"+got.ProcessID, got.AppID)
			}
			assert.NotContains(t, got.AppID, "nib-worker-")
		})
	}

	t.Run("direct nib construction keeps nib prefix", func(t *testing.T) {
		reg := &qcMatrixRegistry{}
		wd, err := nibworker.NewTaskWorker(nibworker.Options{
			ProcessID: "",
			AppID:     "",
			Executors: nibexecutor.NewBuiltinExecutor(),
			Capacity:  nibworker.Capacity{MaxConcurrency: 1, Arch: "linux/amd64"},
			Registry:  reg,
			Tasks:     &nopWorkerTaskClient{},
		})
		require.NoError(t, err)
		t.Cleanup(wd.Stop)
		_, err = wd.RegisterOnce(context.Background())
		require.NoError(t, err)
		got := reg.registration()
		require.NotNil(t, got)
		require.NotEmpty(t, got.ProcessID)
		assert.Equal(t, "nib-worker-"+got.ProcessID, got.AppID)
	})
}

type qcPresignBoundary struct {
	token   string
	server  *httptest.Server
	mu      sync.Mutex
	presign []nibclient.PresignBlobRequest
	objects map[string][]byte
	puts    int
	gets    int
}

func newQCPresignBoundary(t *testing.T, token string) *qcPresignBoundary {
	t.Helper()
	b := &qcPresignBoundary{token: token, objects: map[string][]byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/blobs/presign", b.handlePresign)
	mux.HandleFunc("/blob", b.handleBlob)
	b.server = httptest.NewServer(mux)
	t.Cleanup(b.server.Close)
	return b
}

func (b *qcPresignBoundary) handlePresign(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+b.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req nibclient.PresignBlobRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	b.mu.Lock()
	b.presign = append(b.presign, req)
	b.mu.Unlock()
	resp := nibclient.PresignBlobResponse{
		URL:       fmt.Sprintf("%s/blob?key=%s", b.server.URL, url.QueryEscape(req.Key)),
		Method:    req.Method,
		ExpiresAt: time.Now().Add(time.Hour),
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (b *qcPresignBoundary) handleBlob(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	switch r.Method {
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		b.mu.Lock()
		b.objects[key] = data
		b.puts++
		b.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case http.MethodGet, http.MethodHead:
		b.mu.Lock()
		data, ok := b.objects[key]
		if ok {
			data = append([]byte(nil), data...)
		}
		b.gets++
		b.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		digest := sha256.Sum256(data)
		w.Header().Set("X-Amz-Meta-Sofa-Sha256", hex.EncodeToString(digest[:]))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (b *qcPresignBoundary) requests() []nibclient.PresignBlobRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]nibclient.PresignBlobRequest(nil), b.presign...)
}

func (b *qcPresignBoundary) putCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.puts
}

type qcArchiveExecutor struct{}

func (*qcArchiveExecutor) Execute(ctx context.Context, _ nibexecutor.AssignedTask, rt nibexecutor.Runtime) (nibexecutor.Outcome, error) {
	text := strings.Repeat("x", 1024)
	for i := 0; i < 40000; i++ {
		raw := json.RawMessage(fmt.Sprintf(
			`{"event_id":"reason-%d","kind":"assistant_reasoning_delta","text":"%s"}`, i, text))
		err := rt.Events().Emit(ctx, nibexecutor.Event{
			Type:      "harness.assistant_reasoning_delta",
			Payload:   raw,
			CreatedAt: time.Now().UTC(),
		})
		if err != nil {
			return nibexecutor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: err.Error()}, err
		}
	}
	final := json.RawMessage(`{"event_id":"final-frame","kind":"assistant_message","text":"archive-final","session_role":"worker","session_id":"qc-archive"}`)
	if err := rt.Events().Emit(ctx, nibexecutor.Event{
		Type:      "harness.assistant_message",
		Payload:   final,
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		return nibexecutor.Outcome{Status: model.TaskStatusFailed, ErrorMessage: err.Error()}, err
	}
	return nibexecutor.Outcome{Status: model.TaskStatusSucceeded}, nil
}

type qcArchiveTasks struct {
	nibworker.TaskClient
	mu        sync.Mutex
	completed *task.CompleteTaskReq
	done      chan struct{}
	once      sync.Once
}

func newQCArchiveTasks() *qcArchiveTasks {
	return &qcArchiveTasks{done: make(chan struct{})}
}

func (*qcArchiveTasks) BindLease(_ context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return &task.BindLeaseResp{Accepted: true, Attempt: req.Attempt}, nil
}

func (*qcArchiveTasks) StartExecution(context.Context, *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return &task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (*qcArchiveTasks) Checkpoint(context.Context, *task.CheckpointReq) (*task.CheckpointResp, error) {
	return &task.CheckpointResp{Accepted: true}, nil
}

func (t *qcArchiveTasks) CompleteTask(_ context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	t.mu.Lock()
	t.completed = req
	t.mu.Unlock()
	t.once.Do(func() { close(t.done) })
	return &task.CompleteTaskResp{Accepted: true, Terminal: true}, nil
}

func (*qcArchiveTasks) WaitForHuman(context.Context, *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	return &task.WaitForHumanResp{Accepted: false, Status: model.TaskStatusRunning}, nil
}

func (*qcArchiveTasks) SubmitDecision(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return &task.SubmitDecisionResp{Accepted: false}, nil
}

func (*qcArchiveTasks) GetTask(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
}

func (t *qcArchiveTasks) await(tb *testing.T) *task.CompleteTaskReq {
	tb.Helper()
	select {
	case <-t.done:
	case <-time.After(60 * time.Second):
		tb.Fatal("archive task worker did not complete")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	require.NotNil(tb, t.completed)
	return t.completed
}

func qcBuildArchiveWorker(t *testing.T, opts workerRuntimeOptions, exec nibexecutor.TaskExecutor) (*nibworker.TaskWorker, *qcArchiveTasks) {
	t.Helper()
	builtin := nibexecutor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("qc.archive", exec))
	opts.Executors = builtin
	opts.Registry = &qcMatrixRegistry{}
	tasks := newQCArchiveTasks()
	opts.Tasks = tasks
	if opts.TempDir == "" {
		opts.TempDir = t.TempDir()
	}
	wd, err := newTaskWorkerFromRuntimeOptions(opts)
	require.NoError(t, err)
	t.Cleanup(wd.Stop)
	return wd, tasks
}

func qcDispatchArchiveTask(t *testing.T, wd *nibworker.TaskWorker, tasks *qcArchiveTasks, payload string) {
	t.Helper()
	req := nibworker.StartTaskReq{
		TaskID:     "task-qc-archive",
		Generation: 1,
		Attempt:    1,
		LeaseID:    "lease-qc-archive",
		LeaseKey:   "claim-qc-archive",
		ProcessID:  wd.ProcessID(),
		Spec: model.TaskSpec{
			TaskID:     "task-qc-archive",
			Executor:   "qc.archive",
			Generation: 1,
			Payload:    json.RawMessage(payload),
		},
	}
	body, err := json.Marshal(req)
	require.NoError(t, err)
	httpReq := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	wd.Handler().ServeHTTP(rec, httpReq)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	completed := tasks.await(t)
	require.Equal(t, model.TaskStatusSucceeded, completed.Status, completed.ErrorMessage)
}

func qcCaptureArchiveFactoryOptions(t *testing.T, mode string, boundary *qcPresignBoundary) workerRuntimeOptions {
	t.Helper()
	if mode == "standalone" {
		t.Setenv("SOFA_SERVER_ADDR", boundary.server.URL)
		t.Setenv("SOFA_API_TOKEN", boundary.token)
		return captureFactoryOptions(t, func() error {
			return startStandaloneWorker(context.Background(), &cobra.Command{},
				&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
				&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
				func() daprclient.Client { return &recordingDaprClient{} })
		})
	}
	client := nibclient.New(boundary.server.URL, boundary.token)
	return captureFactoryOptions(t, func() error {
		_, err := newEmbeddedNibWorker(devServerConfig{AllowHostSandbox: true},
			&devEnvironment{maxConc: 2, tempDir: t.TempDir()},
			func() daprclient.Client { return &recordingDaprClient{} },
			newWorkerStartupSignal(), client)
		return err
	})
}

func TestSlice215cProductionTaskScopedArchive(t *testing.T) {
	for _, mode := range []string{"standalone", "embedded"} {
		t.Run(mode, func(t *testing.T) {
			boundary := newQCPresignBoundary(t, "archive-token")
			opts := qcCaptureArchiveFactoryOptions(t, mode, boundary)
			require.Nil(t, opts.BlobStore)
			require.NotNil(t, opts.TaskBlobStore)

			baseResolver := opts.TaskBlobStore
			var mu sync.Mutex
			var scopes []string
			opts.TaskBlobStore = func(ctx context.Context, runID, nodeAddr string, epoch uint64) (blob.Store, error) {
				mu.Lock()
				scopes = append(scopes, fmt.Sprintf("%s/%s/e%d", runID, nodeAddr, epoch))
				mu.Unlock()
				return baseResolver(ctx, runID, nodeAddr, epoch)
			}
			wd, tasks := qcBuildArchiveWorker(t, opts, &qcArchiveExecutor{})
			qcDispatchArchiveTask(t, wd, tasks, `{"run_id":"r","node_addr":"worker.a","epoch":1}`)

			mu.Lock()
			gotScopes := append([]string(nil), scopes...)
			mu.Unlock()
			assert.Equal(t, []string{"r/worker.a/e1"}, gotScopes)

			key := runner.NodeLogBlobKey("r", "worker.a", 1)
			assert.Equal(t, "runs/r/logs/worker_a_51dc5787/e1.jsonl", key)
			ctx := context.Background()
			fresh, err := baseResolver(ctx, "r", "worker.a", 1)
			require.NoError(t, err)
			require.NotNil(t, fresh)
			rc, _, err := fresh.Get(ctx, key, "")
			require.NoError(t, err)
			raw, err := io.ReadAll(rc)
			require.NoError(t, err)
			require.NoError(t, rc.Close())

			var sawTruncated, sawFinal bool
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				if line == "" {
					continue
				}
				var rec struct {
					Kind string `json:"kind"`
					Text string `json:"text"`
				}
				require.NoError(t, json.Unmarshal([]byte(line), &rec))
				if rec.Kind == "log_truncated" && strings.Contains(rec.Text, "truncated") {
					sawTruncated = true
				}
				if rec.Kind == "assistant_message" && rec.Text == "archive-final" {
					sawFinal = true
				}
			}
			assert.True(t, sawTruncated, "reasoning flood must leave a truncation marker")
			assert.True(t, sawFinal, "final assistant_message must be retained")

			_, err = fresh.Put(ctx, runner.NodeLogBlobKey("r", "worker.b", 1), strings.NewReader("denied"), "")
			require.Error(t, err)
			_, err = fresh.Put(ctx, runner.NodeLogBlobKey("r", "worker.a", 2), strings.NewReader("denied"), "")
			require.Error(t, err)

			reqs := boundary.requests()
			require.NotEmpty(t, reqs)
			sawPut := false
			sawGet := false
			for _, req := range reqs {
				assert.Equal(t, key, req.Key, "presign must stay within this task shard")
				switch strings.ToUpper(req.Method) {
				case http.MethodPut:
					sawPut = true
				case http.MethodGet:
					sawGet = true
				}
			}
			assert.True(t, sawPut, "archive must mint a PUT capability")
			assert.True(t, sawGet, "fresh reader must mint a GET capability")
			assert.GreaterOrEqual(t, boundary.putCount(), 1)
		})
	}
}

func TestSlice215cProductionArchiveUnavailableStoreRetainsNothing(t *testing.T) {
	for _, mode := range []string{"standalone", "embedded"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("SOFA_SERVER_ADDR", "")
			t.Setenv("SOFA_API_TOKEN", "")
			var opts workerRuntimeOptions
			switch mode {
			case "standalone":
				opts = captureFactoryOptions(t, func() error {
					return startStandaloneWorker(context.Background(), &cobra.Command{},
						&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
						&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
						func() daprclient.Client { return &recordingDaprClient{} })
				})
			default:
				opts = captureFactoryOptions(t, func() error {
					_, err := newEmbeddedNibWorker(devServerConfig{AllowHostSandbox: true},
						&devEnvironment{maxConc: 2, tempDir: t.TempDir()},
						func() daprclient.Client { return &recordingDaprClient{} },
						newWorkerStartupSignal())
					return err
				})
			}
			require.Nil(t, opts.BlobStore)
			require.NotNil(t, opts.TaskBlobStore)
			resolved, err := opts.TaskBlobStore(context.Background(), "r", "worker.a", 1)
			require.NoError(t, err)
			require.Nil(t, resolved)

			wd, tasks := qcBuildArchiveWorker(t, opts, &qcArchiveExecutor{})
			qcDispatchArchiveTask(t, wd, tasks, `{"run_id":"r","node_addr":"worker.a","epoch":1}`)
		})
	}
}
