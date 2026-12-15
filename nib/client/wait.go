package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
)

const (
	// TopicTaskEvents is the WebSocket topic carrying task lifecycle events.
	TopicTaskEvents = "nib.task.events"

	defaultWaitReconnectDelay    = 100 * time.Millisecond
	defaultWaitMaxReconnectDelay = 2 * time.Second
)

// WaitTaskOptions configures server-confirmed task waiting.
type WaitTaskOptions struct {
	Generation        uint64
	ReconnectDelay    time.Duration
	MaxReconnectDelay time.Duration
}

func (o WaitTaskOptions) normalized() WaitTaskOptions {
	if o.ReconnectDelay <= 0 {
		o.ReconnectDelay = defaultWaitReconnectDelay
	}
	if o.MaxReconnectDelay <= 0 {
		o.MaxReconnectDelay = defaultWaitMaxReconnectDelay
	}
	if o.MaxReconnectDelay < o.ReconnectDelay {
		o.MaxReconnectDelay = o.ReconnectDelay
	}
	return o
}

// WaitTask blocks until the server confirms a TerminalReceipt for taskID. It
// subscribes to the event stream before each snapshot and re-subscribes before
// re-snapshotting after a disconnect, so a terminal commit can never be missed.
func (c *Client) WaitTask(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	return c.WaitTaskWithOptions(ctx, taskID, WaitTaskOptions{Generation: generation})
}

// WaitTaskWithOptions is WaitTask with explicit reconnect pacing.
func (c *Client) WaitTaskWithOptions(ctx context.Context, taskID string, opts WaitTaskOptions) (*task.GetTaskResp, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, errors.New("nib client: task id is required for wait")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opts = opts.normalized()
	delay := opts.ReconnectDelay
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, done, err := c.waitSubscription(ctx, taskID, opts)
		if err != nil {
			return nil, err
		}
		if done {
			return resp, nil
		}
		if err := waitForReconnect(ctx, delay); err != nil {
			return nil, err
		}
		delay = nextWaitDelay(delay, opts.MaxReconnectDelay)
	}
}

type waitSnapshotOutcome int

const (
	waitSnapshotTerminal waitSnapshotOutcome = iota
	waitSnapshotPending
	waitSnapshotRetry
)

func (c *Client) waitSubscription(ctx context.Context, taskID string, opts WaitTaskOptions) (*task.GetTaskResp, bool, error) {
	stream, err := c.WatchEvents(ctx, []string{TopicTaskEvents})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		return nil, false, nil
	}
	defer stream.CloseNow()

	resp, outcome, err := c.waitSnapshot(ctx, taskID, opts)
	if err != nil {
		return nil, false, err
	}
	if outcome == waitSnapshotTerminal {
		return resp, true, nil
	}
	if outcome == waitSnapshotRetry {
		return nil, false, nil
	}

	for {
		event, readErr := stream.Next(ctx)
		if readErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, false, ctxErr
			}
			return nil, false, nil
		}
		if !waitEventMatches(event, taskID, opts.Generation) {
			continue
		}
		resp, outcome, err = c.waitSnapshot(ctx, taskID, opts)
		if err != nil {
			return nil, false, err
		}
		if outcome == waitSnapshotTerminal {
			return resp, true, nil
		}
		if outcome == waitSnapshotRetry {
			return nil, false, nil
		}
	}
}

func (c *Client) waitSnapshot(
	ctx context.Context,
	taskID string,
	opts WaitTaskOptions,
) (*task.GetTaskResp, waitSnapshotOutcome, error) {
	resp, err := c.GetTask(ctx, taskID, opts.Generation)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, waitSnapshotRetry, ctxErr
		}
		if !waitSnapshotRetryable(err) {
			return nil, waitSnapshotRetry, err
		}
		return nil, waitSnapshotRetry, nil
	}
	if resp != nil && resp.Terminal != nil && (opts.Generation == 0 || resp.Generation == opts.Generation) {
		return resp, waitSnapshotTerminal, nil
	}
	return resp, waitSnapshotPending, nil
}

func waitSnapshotRetryable(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusNotFound ||
			apiErr.StatusCode == http.StatusTooManyRequests ||
			apiErr.StatusCode >= http.StatusInternalServerError
	}
	return true
}

func waitEventMatches(event WSEvent, taskID string, generation uint64) bool {
	if event.Topic != "" && event.Topic != TopicTaskEvents {
		return false
	}
	if len(event.Payload) == 0 {
		return event.Type == "task_terminal"
	}
	var payload struct {
		TaskID     string `json:"task_id"`
		Generation uint64 `json:"generation"`
	}
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return event.Type == "task_terminal"
	}
	if payload.TaskID != "" && payload.TaskID != taskID {
		return false
	}
	if payload.Generation != 0 && generation != 0 && payload.Generation != generation {
		return false
	}
	return true
}

func waitForReconnect(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func nextWaitDelay(current, maxDelay time.Duration) time.Duration {
	next := current * 2
	if next > maxDelay {
		return maxDelay
	}
	return next
}
