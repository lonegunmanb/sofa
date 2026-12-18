package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	// nibTaskEventsTopic mirrors nib/server.TopicTaskEvents for the control-plane
	// WebSocket bridge.
	nibTaskEventsTopic = "nib.task.events"

	nibEventReconnectInitial = 100 * time.Millisecond
	nibEventReconnectMax     = 5 * time.Second
)

// NibEventStream is the narrow event-stream surface consumed by the control-plane bridge.
type NibEventStream interface {
	Next(ctx context.Context) (nibclient.WSEvent, error)
	Close() error
}

// NibEventWatcher opens an authenticated nib event stream. Production
// *nibclient.Client values are adapted below; tests may inject this interface
// directly through an optional NibClient implementation.
type NibEventWatcher interface {
	WatchEvents(ctx context.Context, topics []string) (NibEventStream, error)
}

type nibConcreteEventWatcher interface {
	WatchEvents(ctx context.Context, topics []string) (*nibclient.EventStream, error)
}

type nibClientEventWatcher struct {
	client nibConcreteEventWatcher
}

func (w nibClientEventWatcher) WatchEvents(ctx context.Context, topics []string) (NibEventStream, error) {
	stream, err := w.client.WatchEvents(ctx, topics)
	if err != nil || stream == nil {
		return nil, err
	}
	return stream, nil
}

func nibEventWatcherFor(client NibClient) NibEventWatcher {
	if client == nil {
		return nil
	}
	if watcher, ok := client.(NibEventWatcher); ok {
		return watcher
	}
	if concrete, ok := client.(nibConcreteEventWatcher); ok {
		return nibClientEventWatcher{client: concrete}
	}
	return nil
}

func (s *Server) startNibEventBridgeLocked() {
	if s == nil || s.nibEventsCancel != nil {
		return
	}
	watcher := nibEventWatcherFor(s.nibProxy().client)
	if watcher == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.nibEventsCancel = cancel
	s.nibEventsDone = done
	go s.runNibEventBridge(ctx, watcher, done)
}

func (s *Server) stopNibEventBridge() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.nibEventsCancel
	done := s.nibEventsDone
	s.nibEventsCancel = nil
	s.nibEventsDone = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

func (s *Server) runNibEventBridge(ctx context.Context, watcher NibEventWatcher, done chan struct{}) {
	defer close(done)
	backoff := nibEventReconnectInitial
	for ctx.Err() == nil {
		stream, err := watcher.WatchEvents(ctx, []string{nibTaskEventsTopic})
		if err == nil && stream != nil {
			backoff = nibEventReconnectInitial
			s.consumeNibEventStream(ctx, stream)
			_ = stream.Close()
		}
		if !sleepNibEventReconnect(ctx, backoff) {
			return
		}
		if backoff < nibEventReconnectMax {
			backoff *= 2
			if backoff > nibEventReconnectMax {
				backoff = nibEventReconnectMax
			}
		}
	}
}

func (s *Server) consumeNibEventStream(ctx context.Context, stream NibEventStream) {
	for {
		event, err := stream.Next(ctx)
		if err != nil {
			return
		}
		if event.Topic != "" && event.Topic != nibTaskEventsTopic {
			continue
		}
		_ = s.HandleNibEvent(ctx, event)
	}
}

func sleepNibEventReconnect(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

type nibTaskLifecyclePayload struct {
	TaskID     string           `json:"task_id"`
	Generation uint64           `json:"generation"`
	Status     model.TaskStatus `json:"status"`
	RunID      string           `json:"run_id"`
	NodeAddr   string           `json:"node_addr"`
	Epoch      uint64           `json:"epoch"`
}

type nibTaskLogMeta struct {
	RunID     string    `json:"run_id"`
	NodeAddr  string    `json:"node_addr"`
	Epoch     uint64    `json:"epoch"`
	Kind      string    `json:"kind"`
	Timestamp time.Time `json:"timestamp"`
}

// HandleNibEvent projects one nib server task event into the control plane:
// lifecycle frames invalidate cached task/run projections and publish an
// immediate RUNNING node-status frame, while task-log frames are republished on
// the existing sofa-events WebSocket contract.
func (s *Server) HandleNibEvent(ctx context.Context, event nibclient.WSEvent) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if event.Topic != "" && event.Topic != nibTaskEventsTopic {
		return nil
	}
	if event.Type == "task_log" {
		return s.handleNibTaskLogEvent(ctx, event)
	}
	return s.handleNibTaskLifecycleEvent(event)
}

func (s *Server) handleNibTaskLifecycleEvent(event nibclient.WSEvent) error {
	var payload nibTaskLifecyclePayload
	if len(event.Payload) > 0 {
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return fmt.Errorf("server: decode nib task lifecycle event: %w", err)
		}
	}
	if payload.TaskID != "" {
		s.nibProxy().invalidateTask(payload.TaskID)
	}
	runID := firstNonEmptyServerString(payload.RunID, event.RunID)
	nodeAddr := firstNonEmptyServerString(payload.NodeAddr, event.NodeAddr)
	epoch := payload.Epoch
	if epoch == 0 {
		epoch = event.Epoch
	}
	if runID != "" {
		s.invalidateRunCache(runID)
	}
	if s.nibRunningStatusMatches(event.Type, payload.Status) {
		s.publishNibRunningStatus(event, runID, nodeAddr, epoch)
	}
	return nil
}

func (s *Server) nibRunningStatusMatches(eventType string, status model.TaskStatus) bool {
	if status == "" {
		return eventType == "task_running"
	}
	mapped, ok := nibTaskStatusToNodeStatus(status)
	return ok && mapped == node.StatusRunning
}

func (s *Server) publishNibRunningStatus(
	event nibclient.WSEvent,
	runID, nodeAddr string,
	epoch uint64,
) {
	if s.hub == nil || runID == "" || nodeAddr == "" {
		return
	}
	ts := event.Timestamp
	if ts.IsZero() {
		ts = s.nibEventNow()
	}
	raw, err := json.Marshal(map[string]any{
		"kind":         "node_status",
		"run_id":       runID,
		"node_addr":    nodeAddr,
		"status":       string(node.StatusRunning),
		"prior_status": string(node.StatusQueuedSlot),
		"epoch":        int(epoch),
		"ts":           ts.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return
	}
	s.hub.Publish(WSEvent{
		Topic:     run.DefaultRunEventsTopic,
		Type:      "node_status",
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		Timestamp: ts,
		Payload:   raw,
	})
}

func (s *Server) handleNibTaskLogEvent(ctx context.Context, event nibclient.WSEvent) error {
	raw, err := decodeNibTaskLogEvent(event)
	if err != nil || len(raw) == 0 {
		return err
	}
	return s.HandlePubSubEvent(ctx, daemon.EventsTopic, raw)
}

func decodeNibTaskLogEvent(event nibclient.WSEvent) (json.RawMessage, error) {
	if len(event.Payload) == 0 {
		return nil, nil
	}
	var frame struct {
		TaskID     string           `json:"task_id"`
		Generation uint64           `json:"generation"`
		Status     model.TaskStatus `json:"status"`
		Event      json.RawMessage  `json:"event"`
	}
	if err := json.Unmarshal(event.Payload, &frame); err != nil {
		return nil, fmt.Errorf("server: decode nib task log frame: %w", err)
	}
	raw := frame.Event
	if len(raw) == 0 {
		raw = event.Payload
	}
	var meta nibTaskLogMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("server: decode nib task log event: %w", err)
	}
	if strings.TrimSpace(meta.Kind) == "" {
		return nil, fmt.Errorf("server: nib task log event is missing kind")
	}
	if !needsNibEventMetadataPatch(meta, event) {
		return raw, nil
	}
	return patchNibTaskLogEvent(raw, meta, event), nil
}

func needsNibEventMetadataPatch(meta nibTaskLogMeta, event nibclient.WSEvent) bool {
	return (meta.RunID == "" && event.RunID != "") ||
		(meta.NodeAddr == "" && event.NodeAddr != "") ||
		(meta.Epoch == 0 && event.Epoch > 0) ||
		(meta.Timestamp.IsZero() && !event.Timestamp.IsZero())
}

func patchNibTaskLogEvent(raw json.RawMessage, meta nibTaskLogMeta, event nibclient.WSEvent) json.RawMessage {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw
	}
	if meta.RunID == "" && event.RunID != "" {
		obj["run_id"] = event.RunID
	}
	if meta.NodeAddr == "" && event.NodeAddr != "" {
		obj["node_addr"] = event.NodeAddr
	}
	if meta.Epoch == 0 && event.Epoch > 0 {
		obj["epoch"] = event.Epoch
	}
	if meta.Timestamp.IsZero() && !event.Timestamp.IsZero() {
		obj["timestamp"] = event.Timestamp.UTC()
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return encoded
}

func firstNonEmptyServerString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (s *Server) nibEventNow() time.Time {
	if s != nil && s.cfg.Clock != nil {
		return s.cfg.Clock().UTC()
	}
	return time.Now().UTC()
}
