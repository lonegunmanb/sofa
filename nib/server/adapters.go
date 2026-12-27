package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	daprclient "github.com/dapr/go-sdk/client"

	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

// DaprClientProvider returns the authenticated Dapr client for the current
// process, or nil while the sidecar is still starting.
type DaprClientProvider = worker.DaprClientProvider

func resolveDaprClient(provider DaprClientProvider, purpose string) (daprclient.Client, error) {
	if provider == nil {
		return nil, fmt.Errorf("nib server: dapr client provider is not configured for %s", purpose)
	}
	client := provider()
	if client == nil {
		return nil, fmt.Errorf("nib server: dapr client is unavailable for %s", purpose)
	}
	return client, nil
}

func invokeActorJSON(
	ctx context.Context,
	provider DaprClientProvider,
	actorType, actorID, method string,
	req, resp any,
) error {
	client, err := resolveDaprClient(provider, actorType+"/"+method)
	if err != nil {
		return err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("nib server: encode %s request: %w", method, err)
	}
	raw, err := client.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Method:    method,
		Data:      body,
	})
	if err != nil {
		return fmt.Errorf("nib server: invoke %s/%s %s: %w", actorType, actorID, method, err)
	}
	if resp == nil || raw == nil || len(raw.Data) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw.Data, resp); err != nil {
		return fmt.Errorf("nib server: decode %s/%s %s response: %w", actorType, actorID, method, err)
	}
	return nil
}

// DaprTaskClient adapts a Dapr client to the TaskActor boundary.
type DaprTaskClient struct {
	ClientProvider DaprClientProvider
}

func (c DaprTaskClient) invoke(ctx context.Context, taskID, method string, req, resp any) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("nib server: task id is required for TaskActor/%s", method)
	}
	return invokeActorJSON(ctx, c.ClientProvider, task.ActorType, taskID, method, req, resp)
}

// SubmitTask implements TaskClient.
func (c DaprTaskClient) SubmitTask(ctx context.Context, req *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	if req == nil {
		return nil, errors.New("nib server: SubmitTask request is nil")
	}
	var resp task.SubmitTaskResp
	if err := c.invoke(ctx, req.Spec.TaskID, "SubmitTask", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetTask implements TaskClient.
func (c DaprTaskClient) GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	if req == nil {
		return nil, errors.New("nib server: GetTask request is nil")
	}
	var resp task.GetTaskResp
	if err := c.invoke(ctx, req.TaskID, "GetTask", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PauseTask implements TaskClient.
func (c DaprTaskClient) PauseTask(ctx context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
	if req == nil {
		return nil, errors.New("nib server: PauseTask request is nil")
	}
	var resp task.PauseTaskResp
	if err := c.invoke(ctx, req.TaskID, "PauseTask", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ResumeTask implements TaskClient.
func (c DaprTaskClient) ResumeTask(ctx context.Context, req *task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	if req == nil {
		return nil, errors.New("nib server: ResumeTask request is nil")
	}
	var resp task.ResumeTaskResp
	if err := c.invoke(ctx, req.TaskID, "ResumeTask", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CancelTask implements TaskClient.
func (c DaprTaskClient) CancelTask(ctx context.Context, req *task.CancelTaskReq) (*task.CancelTaskResp, error) {
	if req == nil {
		return nil, errors.New("nib server: CancelTask request is nil")
	}
	var resp task.CancelTaskResp
	if err := c.invoke(ctx, req.TaskID, "CancelTask", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AckTaskTerminal implements TaskClient.
func (c DaprTaskClient) AckTaskTerminal(ctx context.Context, req *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	if req == nil {
		return nil, errors.New("nib server: AckTaskTerminal request is nil")
	}
	var resp task.AckTaskTerminalResp
	if err := c.invoke(ctx, req.TaskID, "AckTaskTerminal", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SubmitDecision implements TaskClient.
func (c DaprTaskClient) SubmitDecision(ctx context.Context, req *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	if req == nil {
		return nil, errors.New("nib server: SubmitDecision request is nil")
	}
	var resp task.SubmitDecisionResp
	if err := c.invoke(ctx, req.TaskID, "SubmitDecision", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// WaitHuman implements TaskClient.
func (c DaprTaskClient) WaitHuman(ctx context.Context, req *task.WaitHumanReq) (*task.WaitHumanResp, error) {
	if req == nil {
		return nil, errors.New("nib server: WaitHuman request is nil")
	}
	var resp task.WaitHumanResp
	if err := c.invoke(ctx, req.TaskID, "WaitHuman", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// BindLease implements TaskClient.
func (c DaprTaskClient) BindLease(ctx context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	if req == nil {
		return nil, errors.New("nib server: BindLease request is nil")
	}
	var resp task.BindLeaseResp
	if err := c.invoke(ctx, req.TaskID, "BindLease", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// RecordPendingClaim implements TaskClient.
func (c DaprTaskClient) RecordPendingClaim(ctx context.Context, req *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
	if req == nil {
		return nil, errors.New("nib server: RecordPendingClaim request is nil")
	}
	var resp task.RecordPendingClaimResp
	if err := c.invoke(ctx, req.TaskID, "RecordPendingClaim", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ClearPendingClaim implements TaskClient.
func (c DaprTaskClient) ClearPendingClaim(ctx context.Context, req *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
	if req == nil {
		return nil, errors.New("nib server: ClearPendingClaim request is nil")
	}
	var resp task.ClearPendingClaimResp
	if err := c.invoke(ctx, req.TaskID, "ClearPendingClaim", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// WorkerDead implements TaskClient.
func (c DaprTaskClient) WorkerDead(ctx context.Context, taskID string, req *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
	if strings.TrimSpace(taskID) == "" || req == nil {
		return nil, errors.New("nib server: WorkerDead task_id and request are required")
	}
	var resp task.WorkerDeadResp
	if err := c.invoke(ctx, taskID, "WorkerDead", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DependenciesSatisfied implements TaskDepsClient.
func (c DaprTaskClient) DependenciesSatisfied(
	ctx context.Context, req *task.DependenciesSatisfiedReq,
) (*task.DependenciesSatisfiedResp, error) {
	if req == nil {
		return nil, errors.New("nib server: DependenciesSatisfied request is nil")
	}
	var resp task.DependenciesSatisfiedResp
	if err := c.invoke(ctx, req.TaskID, "DependenciesSatisfied", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DependencyFailed implements TaskDepsClient.
func (c DaprTaskClient) DependencyFailed(
	ctx context.Context, req *task.DependencyFailedReq,
) (*task.DependencyFailedResp, error) {
	if req == nil {
		return nil, errors.New("nib server: DependencyFailed request is nil")
	}
	var resp task.DependencyFailedResp
	if err := c.invoke(ctx, req.TaskID, "DependencyFailed", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

var _ TaskClient = DaprTaskClient{}
var _ TaskDepsClient = DaprTaskClient{}

// DaprDepGateClient adapts a Dapr client to the namespace-scoped
// DependencyGateActor boundary.
type DaprDepGateClient struct {
	ClientProvider DaprClientProvider
}

func (c DaprDepGateClient) invoke(ctx context.Context, namespace, method string, req, resp any) error {
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		return fmt.Errorf("nib server: namespace is required for DependencyGateActor/%s", method)
	}
	return invokeActorJSON(ctx, c.ClientProvider, depgate.ActorType, namespace, method, req, resp)
}

// RegisterBatch implements DepGateClient.
func (c DaprDepGateClient) RegisterBatch(
	ctx context.Context, req *depgate.RegisterBatchReq,
) (*depgate.RegisterBatchResp, error) {
	if req == nil {
		return nil, errors.New("nib server: RegisterBatch request is nil")
	}
	var resp depgate.RegisterBatchResp
	if err := c.invoke(ctx, req.Namespace, "RegisterBatch", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// EvaluateUpstream implements DepGateClient.
func (c DaprDepGateClient) EvaluateUpstream(
	ctx context.Context, req *depgate.EvaluateUpstreamReq,
) (*depgate.EvaluateUpstreamResp, error) {
	if req == nil {
		return nil, errors.New("nib server: EvaluateUpstream request is nil")
	}
	var resp depgate.EvaluateUpstreamResp
	if err := c.invoke(ctx, req.Namespace, "EvaluateUpstream", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

var _ DepGateClient = DaprDepGateClient{}

// DaprRegistryClient adapts a Dapr client to the ProcessRegistryActor boundary.
type DaprRegistryClient struct {
	ClientProvider DaprClientProvider
}

func (c DaprRegistryClient) invoke(ctx context.Context, method string, req, resp any) error {
	return invokeActorJSON(ctx, c.ClientProvider, registry.ActorType, registry.GlobalActorID, method, req, resp)
}

// ClaimSlot implements RegistryClient.
func (c DaprRegistryClient) ClaimSlot(ctx context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	var resp registry.ClaimSlotResp
	if err := c.invoke(ctx, "ClaimSlot", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ReleaseSlot implements RegistryClient.
func (c DaprRegistryClient) ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	var resp registry.ReleaseSlotResp
	if err := c.invoke(ctx, "ReleaseSlot", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ReportSuspect implements RegistryClient.
func (c DaprRegistryClient) ReportSuspect(ctx context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	var resp registry.ReportSuspectResp
	if err := c.invoke(ctx, "ReportSuspect", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListProcesses implements RegistryClient.
func (c DaprRegistryClient) ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	var resp registry.ListProcessesResp
	if err := c.invoke(ctx, "ListProcesses", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// UpdateTaints implements RegistryClient.
func (c DaprRegistryClient) UpdateTaints(ctx context.Context, req *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
	var resp registry.UpdateTaintsResp
	if err := c.invoke(ctx, "UpdateTaints", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ArchiveShutdownWorker implements RegistryClient.
func (c DaprRegistryClient) ArchiveShutdownWorker(ctx context.Context, req *registry.ArchiveShutdownWorkerReq) (*registry.ArchiveShutdownWorkerResp, error) {
	var resp registry.ArchiveShutdownWorkerResp
	if err := c.invoke(ctx, "ArchiveShutdownWorker", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SetAutoResumeBlocked implements RegistryClient.
func (c DaprRegistryClient) SetAutoResumeBlocked(ctx context.Context, req *registry.SetAutoResumeBlockedReq) (*registry.SetAutoResumeBlockedResp, error) {
	var resp registry.SetAutoResumeBlockedResp
	if err := c.invoke(ctx, "SetAutoResumeBlocked", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetAutoResumeBlocked implements RegistryClient.
func (c DaprRegistryClient) GetAutoResumeBlocked(ctx context.Context, req *registry.GetAutoResumeBlockedReq) (*registry.GetAutoResumeBlockedResp, error) {
	var resp registry.GetAutoResumeBlockedResp
	if err := c.invoke(ctx, "GetAutoResumeBlocked", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

var _ RegistryClient = DaprRegistryClient{}
var _ ShutdownRegistryClient = DaprRegistryClient{}

// DaprWorkerInvoker delivers control-plane service invocations to workers.
type DaprWorkerInvoker struct {
	ClientProvider   DaprClientProvider
	HTTPPort         int
	HTTPPortProvider func() int
	APIToken         string
	APITokenProvider func() string
	HTTPClient       *http.Client
}

// defaultStreamingHTTPClient is shared by streaming worker invocations so a
// per-request http.Client never leaks its own Transport. Requests are bounded
// solely by the caller context.
var defaultStreamingHTTPClient = &http.Client{Timeout: 0}

const (
	maxWorkerInteractLineBytes = 4 << 20
	maxWorkerErrorBodyBytes    = 1 << 20
)

// WorkerHTTPStatusError carries a non-200 worker or Dapr HTTP response. Code is
// populated from either the worker {"code"} or Dapr {"errorCode"} envelope.
type WorkerHTTPStatusError struct {
	StatusCode int
	Code       string
	Message    string
}

// Error implements error.
func (e *WorkerHTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("worker http %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Message != "" {
		return fmt.Sprintf("worker http %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("worker http %d", e.StatusCode)
}

func (i DaprWorkerInvoker) invoke(ctx context.Context, appID, method string, req, resp any) error {
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return fmt.Errorf("nib server: app_id is required for worker %s", method)
	}
	client, err := resolveDaprClient(i.ClientProvider, "worker "+method)
	if err != nil {
		return err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("nib server: encode worker %s request: %w", method, err)
	}
	raw, err := client.InvokeMethodWithContent(ctx, appID, method, http.MethodPost, &daprclient.DataContent{
		Data:        body,
		ContentType: "application/json",
	})
	if err != nil {
		return fmt.Errorf("nib server: invoke worker %s %s: %w", appID, method, err)
	}
	if resp == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, resp); err != nil {
		return fmt.Errorf("nib server: decode worker %s %s response: %w", appID, method, err)
	}
	return nil
}

// StartTask implements WorkerInvoker.
func (i DaprWorkerInvoker) StartTask(ctx context.Context, appID string, req *worker.StartTaskReq) (*worker.StartTaskResp, error) {
	var resp worker.StartTaskResp
	if err := i.invoke(ctx, appID, "start_task", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PauseTask implements WorkerInvoker.
func (i DaprWorkerInvoker) PauseTask(ctx context.Context, appID string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	var resp worker.ControlTaskResp
	if err := i.invoke(ctx, appID, "pause_task", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AbortTask implements WorkerInvoker.
func (i DaprWorkerInvoker) AbortTask(ctx context.Context, appID string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	var resp worker.ControlTaskResp
	if err := i.invoke(ctx, appID, "abort_task", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// EnqueueDecision implements WorkerInvoker.
func (i DaprWorkerInvoker) EnqueueDecision(ctx context.Context, appID string, req *worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error) {
	var resp worker.EnqueueDecisionResp
	if err := i.invoke(ctx, appID, "enqueue_decision", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// InteractTask implements WorkerInteractInvoker over Dapr HTTP service
// invocation so long-lived interaction streams are not buffered by unary gRPC.
func (i DaprWorkerInvoker) InteractTask(
	ctx context.Context,
	appID string,
	req *worker.InteractTaskReq,
	onEvent func(executor.InteractEvent) error,
) (*worker.InteractTaskResp, error) {
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return nil, errors.New("nib server: app_id is required for worker interact_task")
	}
	if req == nil {
		return nil, errors.New("nib server: InteractTask request is nil")
	}
	port := i.resolveHTTPPort()
	if port <= 0 {
		return nil, errors.New("nib server: dapr http port is unavailable for worker interact_task")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("nib server: encode worker interact_task request: %w", err)
	}
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/v1.0/invoke/%s/method/interact_task", port, url.PathEscape(appID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body)) //nolint:gosec // G704: loopback Dapr sidecar with url.PathEscape'd appID
	if err != nil {
		return nil, fmt.Errorf("nib server: build worker interact_task request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if req.Stream {
		httpReq.Header.Set("Accept", "application/x-ndjson")
	}
	if token := i.resolveAPIToken(); token != "" {
		httpReq.Header.Set("dapr-api-token", token)
	}
	resp, err := i.streamingHTTPClient().Do(httpReq) //nolint:gosec // G704: request targets the local Dapr sidecar over loopback only
	if err != nil {
		return nil, fmt.Errorf("nib server: invoke worker interact_task %s: %w", appID, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeWorkerHTTPStatusError(resp)
	}
	if req.Stream {
		return decodeWorkerInteractNDJSON(resp.Body, onEvent)
	}
	var out worker.InteractTaskResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("nib server: decode worker interact_task response: %w", err)
	}
	return &out, nil
}

func (i DaprWorkerInvoker) resolveHTTPPort() int {
	if i.HTTPPortProvider != nil {
		if port := i.HTTPPortProvider(); port > 0 {
			return port
		}
	}
	if i.HTTPPort > 0 {
		return i.HTTPPort
	}
	raw := strings.TrimSpace(os.Getenv("DAPR_HTTP_PORT"))
	if raw == "" {
		return 0
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port <= 0 {
		return 0
	}
	return port
}

func (i DaprWorkerInvoker) resolveAPIToken() string {
	if i.APITokenProvider != nil {
		if token := strings.TrimSpace(i.APITokenProvider()); token != "" {
			return token
		}
	}
	return strings.TrimSpace(i.APIToken)
}

func (i DaprWorkerInvoker) streamingHTTPClient() *http.Client {
	if i.HTTPClient == nil {
		return defaultStreamingHTTPClient
	}
	clone := *i.HTTPClient
	clone.Timeout = 0
	return &clone
}

func decodeWorkerHTTPStatusError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxWorkerErrorBodyBytes))
	var envelope struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		ErrorCode string `json:"errorCode"`
	}
	_ = json.Unmarshal(raw, &envelope)
	message := strings.TrimSpace(envelope.Message)
	if message == "" {
		message = strings.TrimSpace(string(raw))
	}
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}
	return &WorkerHTTPStatusError{
		StatusCode: resp.StatusCode,
		Code:       firstNonEmpty(envelope.Code, envelope.ErrorCode),
		Message:    message,
	}
}

func decodeWorkerInteractNDJSON(body io.Reader, onEvent func(executor.InteractEvent) error) (*worker.InteractTaskResp, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), maxWorkerInteractLineBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var event executor.InteractEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return nil, fmt.Errorf("nib server: decode worker interact event: %w", err)
		}
		if onEvent != nil {
			if err := onEvent(event); err != nil {
				return nil, err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return &worker.InteractTaskResp{}, nil
}

var _ WorkerInvoker = DaprWorkerInvoker{}
var _ WorkerInteractInvoker = DaprWorkerInvoker{}

// DaprActorInvoker adapts Dapr actor invocation to the relay bridge.
type DaprActorInvoker struct {
	ClientProvider DaprClientProvider
}

// InvokeActor implements relay.ActorInvoker.
func (i *DaprActorInvoker) InvokeActor(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error) {
	client, err := resolveDaprClient(i.ClientProvider, actorType+"/"+method)
	if err != nil {
		return nil, err
	}
	raw, err := client.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Method:    method,
		Data:      payload,
	})
	if err != nil {
		return nil, fmt.Errorf("nib server: invoke actor %s/%s %s: %w", actorType, actorID, method, err)
	}
	if raw == nil {
		return nil, nil
	}
	return raw.Data, nil
}

var _ relay.ActorInvoker = (*DaprActorInvoker)(nil)

// DaprReminderScheduler registers durable reminders through Dapr.
type DaprReminderScheduler struct {
	ClientProvider DaprClientProvider
}

func (s *DaprReminderScheduler) register(
	ctx context.Context,
	actorType, actorID, reminderName string,
	dueTime, period time.Duration,
) error {
	client, err := resolveDaprClient(s.ClientProvider, "reminder "+reminderName)
	if err != nil {
		return err
	}
	return client.RegisterActorReminder(ctx, &daprclient.RegisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
		DueTime:   dueTime.String(),
		Period:    period.String(),
	})
}

// RegisterReminder implements actorrt.ReminderScheduler.
func (s *DaprReminderScheduler) RegisterReminder(
	ctx context.Context,
	actorType, actorID, reminderName string,
	dueTime, period time.Duration,
) error {
	return s.register(ctx, actorType, actorID, reminderName, dueTime, period)
}

// EnsureProbeReminder implements registry.ReminderScheduler.
func (s *DaprReminderScheduler) EnsureProbeReminder(
	ctx context.Context,
	actorType, actorID, reminderName string,
	dueTime, period time.Duration,
) error {
	return s.register(ctx, actorType, actorID, reminderName, dueTime, period)
}

// UnregisterReminder implements actorrt.ReminderScheduler.
func (s *DaprReminderScheduler) UnregisterReminder(ctx context.Context, actorType, actorID, reminderName string) error {
	client, err := resolveDaprClient(s.ClientProvider, "unregister reminder "+reminderName)
	if err != nil {
		return err
	}
	return client.UnregisterActorReminder(ctx, &daprclient.UnregisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
	})
}

var (
	_ actorrt.ReminderScheduler  = (*DaprReminderScheduler)(nil)
	_ registry.ReminderScheduler = (*DaprReminderScheduler)(nil)
)

// DaprEventPublisher publishes worker lifecycle and relay events through Dapr PubSub.
type DaprEventPublisher struct {
	ClientProvider DaprClientProvider
}

// PublishWorkerEvent implements registry.WorkerEventPublisher.
func (p *DaprEventPublisher) PublishWorkerEvent(
	ctx context.Context,
	pubSubName, topic string,
	event registry.WorkerLifecycleEvent,
) error {
	return p.PublishEvent(ctx, pubSubName, topic, event)
}

// PublishEvent implements relay.EventPublisher.
func (p *DaprEventPublisher) PublishEvent(
	ctx context.Context,
	pubsubName, topic string,
	data any,
	opts ...daprclient.PublishEventOption,
) error {
	client, err := resolveDaprClient(p.ClientProvider, "publish "+topic)
	if err != nil {
		return err
	}
	return client.PublishEvent(ctx, pubsubName, topic, data, opts...)
}

var (
	_ registry.WorkerEventPublisher = (*DaprEventPublisher)(nil)
	_ relay.EventPublisher          = (*DaprEventPublisher)(nil)
)
