package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	// DefaultHTTPTimeout bounds a routine API call when HTTPClient is nil.
	DefaultHTTPTimeout = 30 * time.Second
	// maxErrorBodyBytes caps how much of a non-2xx body is decoded.
	maxErrorBodyBytes = 1 << 20
)

// Client is the typed nib HTTP/WebSocket SDK. A zero-value Client uses
// DefaultHTTPTimeout and no authentication token.
type Client struct {
	BaseURL    string
	HTTPClient *http.Client
	Token      string
	// WorkerEventsTopics overrides the WebSocket worker lifecycle topics both
	// Watch methods subscribe to. Blank or empty falls back to TopicWorkerEvents.
	WorkerEventsTopics []string
}

// workerEventsTopics returns the trimmed, deduplicated worker lifecycle topics
// to subscribe to, defaulting to TopicWorkerEvents when nothing is configured.
func (c *Client) workerEventsTopics() []string {
	if c == nil {
		return []string{TopicWorkerEvents}
	}
	topics := make([]string, 0, len(c.WorkerEventsTopics))
	seen := make(map[string]struct{}, len(c.WorkerEventsTopics))
	for _, topic := range c.WorkerEventsTopics {
		trimmed := strings.TrimSpace(topic)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		topics = append(topics, trimmed)
	}
	if len(topics) == 0 {
		return []string{TopicWorkerEvents}
	}
	return topics
}

// New constructs a Client with a default HTTP timeout.
func New(baseURL, token string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Token: token}
}

func (c *Client) baseURL() string {
	if c == nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: DefaultHTTPTimeout}
}

// SubmitTask submits spec. Missing IssuedAt defaults to now and missing
// SubmitDeadline defaults to IssuedAt+MaxSubmitLifetime; a supplied deadline
// is never extended.
func (c *Client) SubmitTask(ctx context.Context, spec model.TaskSpec, opts SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	req := &task.SubmitTaskReq{Spec: spec, IssuedAt: opts.IssuedAt, SubmitDeadline: opts.SubmitDeadline}
	defaultSubmitWindow(req)
	var resp task.SubmitTaskResp
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/tasks", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func defaultSubmitWindow(req *task.SubmitTaskReq) {
	if req.IssuedAt.IsZero() {
		req.IssuedAt = time.Now().UTC()
	}
	if req.SubmitDeadline.IsZero() {
		req.SubmitDeadline = req.IssuedAt.Add(task.MaxSubmitLifetime)
	}
}

// GetTask reads one task snapshot. A missing task returns *APIError with 404.
func (c *Client) GetTask(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	path := "/api/v1/tasks/" + url.PathEscape(taskID)
	if generation != 0 {
		path += "?generation=" + strconv.FormatUint(generation, 10)
	}
	var resp task.GetTaskResp
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PauseTask requests a cooperative pause.
func (c *Client) PauseTask(ctx context.Context, req task.PauseTaskReq) (*task.PauseTaskResp, error) {
	var resp task.PauseTaskResp
	path := "/api/v1/tasks/" + url.PathEscape(req.TaskID) + "/pause"
	if err := c.doJSON(ctx, http.MethodPost, path, &req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ResumeTask resumes a paused or DECISION_ANSWERED task.
func (c *Client) ResumeTask(ctx context.Context, req task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	var resp task.ResumeTaskResp
	path := "/api/v1/tasks/" + url.PathEscape(req.TaskID) + "/resume"
	if err := c.doJSON(ctx, http.MethodPost, path, &req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CancelTask cancels a task or intercepts a pre-submit one.
func (c *Client) CancelTask(ctx context.Context, req task.CancelTaskReq) (*task.CancelTaskResp, error) {
	var resp task.CancelTaskResp
	path := "/api/v1/tasks/" + url.PathEscape(req.TaskID) + "/cancel"
	if err := c.doJSON(ctx, http.MethodPost, path, &req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AckTaskTerminal acknowledges an adopted terminal receipt.
func (c *Client) AckTaskTerminal(ctx context.Context, req task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	var resp task.AckTaskTerminalResp
	path := "/api/v1/tasks/" + url.PathEscape(req.TaskID) + "/ack"
	if err := c.doJSON(ctx, http.MethodPost, path, &req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListWorkers returns the registered worker fleet.
func (c *Client) ListWorkers(ctx context.Context, includeDead bool) (*WorkersResponse, error) {
	path := "/api/v1/workers"
	if includeDead {
		path += "?include_dead=true"
	}
	var resp WorkersResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// UpdateWorkerTaints replaces or patches a worker's taint set.
func (c *Client) UpdateWorkerTaints(ctx context.Context, processID string, req UpdateWorkerTaintsRequest) (*WorkerTaintsResponse, error) {
	var resp WorkerTaintsResponse
	path := "/api/v1/workers/" + url.PathEscape(processID) + "/taints"
	if err := c.doJSON(ctx, http.MethodPut, path, &req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CreateDecision creates one Decision Center record and parks a linked task in
// WAITING_HUMAN. It never resumes or dispatches a task.
func (c *Client) CreateDecision(ctx context.Context, req CreateDecisionRequest) (*Decision, error) {
	var resp Decision
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/decisions", &req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListDecisions returns the Decision Center records, optionally filtered.
func (c *Client) ListDecisions(ctx context.Context, filters ...DecisionFilter) (*ListDecisionsResponse, error) {
	path := "/api/v1/decisions"
	if len(filters) > 0 {
		if encoded := filters[0].values().Encode(); encoded != "" {
			path += "?" + encoded
		}
	}
	var resp ListDecisionsResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (f DecisionFilter) values() url.Values {
	q := url.Values{}
	setNonEmpty := func(key, value string) {
		if value = strings.TrimSpace(value); value != "" {
			q.Set(key, value)
		}
	}
	setNonEmpty("owner_namespace", f.OwnerNamespace)
	setNonEmpty("owner_kind", f.OwnerKind)
	setNonEmpty("owner_id", f.OwnerID)
	setNonEmpty("owner_sub_id", f.OwnerSubID)
	setNonEmpty("task_id", f.TaskID)
	setNonEmpty("status", f.Status)
	return q
}

// AnswerDecision persists one human answer.
func (c *Client) AnswerDecision(ctx context.Context, decisionID string, req AnswerDecisionRequest) (*AnswerDecisionResponse, error) {
	var resp AnswerDecisionResponse
	path := "/api/v1/decisions/" + url.PathEscape(decisionID) + "/answer"
	if err := c.doJSON(ctx, http.MethodPost, path, &req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PresignBlob requests a short-lived capability URL for a blob key.
func (c *Client) PresignBlob(ctx context.Context, req PresignBlobRequest) (*PresignBlobResponse, error) {
	var resp PresignBlobResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/blobs/presign", &req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CreateBlobGrant requests a read-only blob grant for a target namespace.
func (c *Client) CreateBlobGrant(ctx context.Context, req CreateBlobGrantRequest) (*CreateBlobGrantResponse, error) {
	var resp CreateBlobGrantResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/blobs/grant", &req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("nib client: encode request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL()+path, reader)
	if err != nil {
		return fmt.Errorf("nib client: build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c != nil && c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("nib client: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeAPIError(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("nib client: decode %s %s response: %w", method, path, err)
	}
	return nil
}

func decodeAPIError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	apiErr := &APIError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
	var envelope struct {
		Code          string   `json:"code"`
		Message       string   `json:"message"`
		Error         string   `json:"error"`
		Reason        string   `json:"reason"`
		CyclePath     []string `json:"cycle_path"`
		UnknownTaskID string   `json:"unknown_task_id"`
	}
	if json.Unmarshal(raw, &envelope) == nil {
		apiErr.Code = firstNonEmpty(envelope.Code, apiErr.Code)
		apiErr.Message = firstNonEmpty(envelope.Message, envelope.Error, envelope.Reason, apiErr.Message)
		apiErr.CyclePath = envelope.CyclePath
		apiErr.UnknownTaskID = envelope.UnknownTaskID
	}
	if apiErr.Message == "" {
		apiErr.Message = http.StatusText(resp.StatusCode)
	}
	return apiErr
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// SetAutoResumeBlockedResponse is returned by PUT /api/v1/system/auto-resume-blocked.
type SetAutoResumeBlockedResponse struct {
	Blocked bool `json:"blocked"`
}

// SetAutoResumeBlocked sets the persisted auto-resume-blocked flag.
func (c *Client) SetAutoResumeBlocked(ctx context.Context, blocked bool) (*SetAutoResumeBlockedResponse, error) {
	var resp SetAutoResumeBlockedResponse
	body := map[string]bool{"blocked": blocked}
	if err := c.doJSON(ctx, http.MethodPut, "/api/v1/system/auto-resume-blocked", body, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
