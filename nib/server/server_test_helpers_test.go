package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
)

const testAPIToken = "test-api-token"

func fixedClock(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

func newTestServer(t *testing.T, cfg server.Config) *server.Server {
	t.Helper()
	if cfg.PublicAddr == "" {
		cfg.PublicAddr = "127.0.0.1:0"
	}
	if cfg.InternalAddr == "" {
		cfg.InternalAddr = "127.0.0.1:0"
	}
	if cfg.APIToken == "" && !cfg.DevMode {
		cfg.APIToken = testAPIToken
	}
	if cfg.BlobSigningKey == nil {
		cfg.BlobSigningKey = []byte("nib-server-test-signing-key")
	}
	if cfg.BlobPresignTTL == 0 {
		cfg.BlobPresignTTL = 5 * time.Minute
	}
	if cfg.Clock == nil {
		cfg.Clock = fixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	}
	srv, err := server.New(cfg)
	require.NoError(t, err)
	return srv
}

func doJSONRequest(
	t *testing.T,
	handler http.Handler,
	method, path, token string,
	body any,
	headers map[string]string,
) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeResponse[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

type fakeTaskClient struct {
	mu sync.Mutex

	submitFn   func(context.Context, *task.SubmitTaskReq) (*task.SubmitTaskResp, error)
	getFn      func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error)
	pauseFn    func(context.Context, *task.PauseTaskReq) (*task.PauseTaskResp, error)
	resumeFn   func(context.Context, *task.ResumeTaskReq) (*task.ResumeTaskResp, error)
	cancelFn   func(context.Context, *task.CancelTaskReq) (*task.CancelTaskResp, error)
	ackFn      func(context.Context, *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error)
	decisionFn func(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error)
	waitFn     func(context.Context, *task.WaitHumanReq) (*task.WaitHumanResp, error)
	bindFn     func(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error)
	pendingFn  func(context.Context, *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error)
	clearFn    func(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error)
	deadFn     func(context.Context, string, *task.WorkerDeadReq) (*task.WorkerDeadResp, error)

	submits       []task.SubmitTaskReq
	gets          []task.GetTaskReq
	pauses        []task.PauseTaskReq
	resumes       []task.ResumeTaskReq
	cancels       []task.CancelTaskReq
	acks          []task.AckTaskTerminalReq
	decisions     []task.SubmitDecisionReq
	waits         []task.WaitHumanReq
	binds         []task.BindLeaseReq
	pendingClaims []task.RecordPendingClaimReq
	clears        []task.ClearPendingClaimReq
	deads         []task.WorkerDeadReq
}

func (f *fakeTaskClient) SubmitTask(ctx context.Context, req *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	f.mu.Lock()
	f.submits = append(f.submits, *req)
	fn := f.submitFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &task.SubmitTaskResp{
		Accepted:   true,
		TaskID:     req.Spec.TaskID,
		Generation: req.Spec.Generation,
		Status:     "QUEUED",
	}, nil
}

func (f *fakeTaskClient) GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	f.mu.Lock()
	f.gets = append(f.gets, *req)
	fn := f.getFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &task.GetTaskResp{Found: false}, nil
}

func (f *fakeTaskClient) PauseTask(ctx context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
	f.mu.Lock()
	f.pauses = append(f.pauses, *req)
	fn := f.pauseFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &task.PauseTaskResp{Accepted: true, Status: "PAUSED"}, nil
}

func (f *fakeTaskClient) ResumeTask(ctx context.Context, req *task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	f.mu.Lock()
	f.resumes = append(f.resumes, *req)
	fn := f.resumeFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &task.ResumeTaskResp{Accepted: true, Status: "QUEUED"}, nil
}

func (f *fakeTaskClient) CancelTask(ctx context.Context, req *task.CancelTaskReq) (*task.CancelTaskResp, error) {
	f.mu.Lock()
	f.cancels = append(f.cancels, *req)
	fn := f.cancelFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &task.CancelTaskResp{Accepted: true, Status: "CANCELED"}, nil
}

func (f *fakeTaskClient) AckTaskTerminal(ctx context.Context, req *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	f.mu.Lock()
	f.acks = append(f.acks, *req)
	fn := f.ackFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (f *fakeTaskClient) SubmitDecision(ctx context.Context, req *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	f.mu.Lock()
	f.decisions = append(f.decisions, *req)
	fn := f.decisionFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &task.SubmitDecisionResp{Accepted: true}, nil
}

func (f *fakeTaskClient) WaitHuman(ctx context.Context, req *task.WaitHumanReq) (*task.WaitHumanResp, error) {
	f.mu.Lock()
	f.waits = append(f.waits, *req)
	fn := f.waitFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &task.WaitHumanResp{Accepted: true, Status: model.TaskStatusWaitingHuman}, nil
}

func (f *fakeTaskClient) BindLease(ctx context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	f.mu.Lock()
	f.binds = append(f.binds, *req)
	fn := f.bindFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &task.BindLeaseResp{Accepted: true, Attempt: req.Attempt}, nil
}

func (f *fakeTaskClient) RecordPendingClaim(ctx context.Context, req *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
	f.mu.Lock()
	f.pendingClaims = append(f.pendingClaims, *req)
	fn := f.pendingFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &task.RecordPendingClaimResp{Accepted: true}, nil
}

func (f *fakeTaskClient) ClearPendingClaim(ctx context.Context, req *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
	f.mu.Lock()
	f.clears = append(f.clears, *req)
	fn := f.clearFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &task.ClearPendingClaimResp{Accepted: true}, nil
}

func (f *fakeTaskClient) WorkerDead(ctx context.Context, taskID string, req *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
	f.mu.Lock()
	f.deads = append(f.deads, *req)
	fn := f.deadFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, taskID, req)
	}
	return &task.WorkerDeadResp{Accepted: true, Requeued: true}, nil
}

type fakeRegistryClient struct {
	mu sync.Mutex

	listFn    func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error)
	claimFn   func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error)
	releaseFn func(context.Context, *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error)
	suspectFn func(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error)
	taintFn   func(context.Context, *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error)

	claims   []registry.ClaimSlotReq
	releases []registry.ReleaseSlotReq
	suspects []registry.ReportSuspectReq
	taints   []registry.UpdateTaintsReq
	lists    []registry.ListProcessesReq
}

func (f *fakeRegistryClient) ClaimSlot(ctx context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	f.mu.Lock()
	f.claims = append(f.claims, *req)
	fn := f.claimFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &registry.ClaimSlotResp{Granted: true, LeaseID: "lease-1", ProcessID: "proc-1", AppID: "app-1"}, nil
}

func (f *fakeRegistryClient) ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	f.mu.Lock()
	f.releases = append(f.releases, *req)
	fn := f.releaseFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &registry.ReleaseSlotResp{Released: true}, nil
}

func (f *fakeRegistryClient) ReportSuspect(ctx context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	f.mu.Lock()
	f.suspects = append(f.suspects, *req)
	fn := f.suspectFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

func (f *fakeRegistryClient) ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	f.mu.Lock()
	f.lists = append(f.lists, *req)
	fn := f.listFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &registry.ListProcessesResp{}, nil
}

func (f *fakeRegistryClient) UpdateTaints(ctx context.Context, req *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
	f.mu.Lock()
	f.taints = append(f.taints, *req)
	fn := f.taintFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &registry.UpdateTaintsResp{ProcessID: req.ProcessID, Taints: req.Taints, Tainted: len(req.Taints) > 0, Updated: true}, nil
}

type fakeWorkerInvoker struct {
	mu sync.Mutex

	startFn func(context.Context, string, *worker.StartTaskReq) (*worker.StartTaskResp, error)
	pauseFn func(context.Context, string, *worker.ControlTaskReq) (*worker.ControlTaskResp, error)
	abortFn func(context.Context, string, *worker.ControlTaskReq) (*worker.ControlTaskResp, error)

	starts []startTaskCall
	pauses []controlTaskCall
	aborts []controlTaskCall
}

type startTaskCall struct {
	appID string
	req   worker.StartTaskReq
}

type controlTaskCall struct {
	appID string
	req   worker.ControlTaskReq
}

func (f *fakeWorkerInvoker) StartTask(ctx context.Context, appID string, req *worker.StartTaskReq) (*worker.StartTaskResp, error) {
	f.mu.Lock()
	f.starts = append(f.starts, startTaskCall{appID: appID, req: *req})
	fn := f.startFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, appID, req)
	}
	return &worker.StartTaskResp{Accepted: true, ProcessID: req.ProcessID}, nil
}

func (f *fakeWorkerInvoker) PauseTask(ctx context.Context, appID string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	f.mu.Lock()
	f.pauses = append(f.pauses, controlTaskCall{appID: appID, req: *req})
	fn := f.pauseFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, appID, req)
	}
	return &worker.ControlTaskResp{Accepted: true, ProcessID: req.ProcessID}, nil
}

func (f *fakeWorkerInvoker) AbortTask(ctx context.Context, appID string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	f.mu.Lock()
	f.aborts = append(f.aborts, controlTaskCall{appID: appID, req: *req})
	fn := f.abortFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, appID, req)
	}
	return &worker.ControlTaskResp{Accepted: true, ProcessID: req.ProcessID}, nil
}

func (f *fakeWorkerInvoker) EnqueueDecision(_ context.Context, _ string, _ *worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error) {
	return &worker.EnqueueDecisionResp{Accepted: true, Found: true}, nil
}

type presignGetCall struct {
	key string
	ttl time.Duration
}

type presignPutCall struct {
	key    string
	sha256 string
	size   int64
	ttl    time.Duration
}

type fakePresigningStore struct {
	mu        sync.Mutex
	getCalls  []presignGetCall
	headCalls []presignGetCall
	putCalls  []presignPutCall
	err       error
	expires   time.Time
}

func (f *fakePresigningStore) Put(context.Context, string, io.Reader, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, errors.New("fake presigning store: Put not expected")
}

func (f *fakePresigningStore) Get(context.Context, string, string) (io.ReadCloser, blob.ObjectMeta, error) {
	return nil, blob.ObjectMeta{}, errors.New("fake presigning store: Get not expected")
}

func (f *fakePresigningStore) Stat(context.Context, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, errors.New("fake presigning store: Stat not expected")
}

func (f *fakePresigningStore) Delete(context.Context, string) error {
	return errors.New("fake presigning store: Delete not expected")
}

func (f *fakePresigningStore) DeletePrefix(context.Context, string) error {
	return errors.New("fake presigning store: DeletePrefix not expected")
}

func (f *fakePresigningStore) PresignGet(_ context.Context, key string, ttl time.Duration) (blob.PresignedURL, error) {
	f.mu.Lock()
	f.getCalls = append(f.getCalls, presignGetCall{key: key, ttl: ttl})
	f.mu.Unlock()
	if f.err != nil {
		return blob.PresignedURL{}, f.err
	}
	return blob.PresignedURL{
		URL:       "https://s3.example/" + key + "?sig=get",
		Method:    http.MethodGet,
		ExpiresAt: f.expires,
		Headers:   map[string]string{"X-Test": "get"},
	}, nil
}

func (f *fakePresigningStore) PresignHead(_ context.Context, key string, ttl time.Duration) (blob.PresignedURL, error) {
	f.mu.Lock()
	f.headCalls = append(f.headCalls, presignGetCall{key: key, ttl: ttl})
	f.mu.Unlock()
	if f.err != nil {
		return blob.PresignedURL{}, f.err
	}
	return blob.PresignedURL{
		URL:       "https://s3.example/" + key + "?sig=head",
		Method:    http.MethodHead,
		ExpiresAt: f.expires,
	}, nil
}

func (f *fakePresigningStore) PresignPut(_ context.Context, key, sha256Hex string, sizeBytes int64, ttl time.Duration) (blob.PresignedURL, error) {
	f.mu.Lock()
	f.putCalls = append(f.putCalls, presignPutCall{key: key, sha256: sha256Hex, size: sizeBytes, ttl: ttl})
	f.mu.Unlock()
	if f.err != nil {
		return blob.PresignedURL{}, f.err
	}
	return blob.PresignedURL{
		URL:       "https://s3.example/" + key + "?sig=put",
		Method:    http.MethodPut,
		ExpiresAt: f.expires,
		Headers:   map[string]string{"X-Amz-Meta-Sofa-Sha256": sha256Hex},
	}, nil
}
