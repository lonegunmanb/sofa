package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
)

// TopicTaskLogs is the WebSocket topic carrying high-volume nib task events.
const TopicTaskLogs = task.TopicTaskLogs

// TopicWorkerEvents is the WebSocket topic carrying worker lifecycle events.
const TopicWorkerEvents = registry.DefaultWorkerEventsTopic

// TaskEventStream is the narrow read surface over the nib task-event WebSocket topic.
type TaskEventStream interface {
	Next(ctx context.Context) (WSEvent, error)
	CloseNow()
}

// WatchTaskEvents subscribes to the high-volume nib task and worker event topics.
func (c *Client) WatchTaskEvents(ctx context.Context) (TaskEventStream, error) {
	return c.WatchEvents(ctx, append([]string{TopicTaskLogs}, c.workerEventsTopics()...))
}

// WatchWorkerEvents subscribes to the worker lifecycle event topic.
func (c *Client) WatchWorkerEvents(ctx context.Context) (TaskEventStream, error) {
	return c.WatchEvents(ctx, c.workerEventsTopics())
}

// ListTaskEvents returns the retained event history for one nib task.
func (c *Client) ListTaskEvents(
	ctx context.Context,
	taskID string,
	generation uint64,
	tailLines int,
) (*task.ListTaskEventsResp, error) {
	path := "/api/v1/tasks/" + url.PathEscape(strings.TrimSpace(taskID)) + "/events"
	query := url.Values{}
	if generation > 0 {
		query.Set("generation", strconv.FormatUint(generation, 10))
	}
	if tailLines > 0 {
		query.Set("tail_lines", strconv.Itoa(tailLines))
	}
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var resp task.ListTaskEventsResp
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
