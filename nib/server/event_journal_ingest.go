package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/dapr/go-sdk/service/common"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/model"
)

var errWorkerLifecycleKindRequired = errors.New("nib server: worker lifecycle event kind is required")

// TaskJournalNotifier returns the task event ingestion callback.
func (s *Server) TaskJournalNotifier() gentask.JournalNotifier {
	if s == nil || s.EventJournal() == nil {
		return nil
	}
	return func(ctx context.Context, ev tasktypes.PendingEvent) error {
		journal := s.EventJournal()
		if journal == nil {
			return nil
		}
		_, _, err := journal.Append(ctx, journalEventFromTaskPending(ev))
		return err
	}
}

// EmbeddedWorkerJournalRoute is the matching-rule callback route an embedding
// control plane registers to feed branded worker lifecycle events into the
// embedded Nib journal while preserving its own legacy fan-out.
const EmbeddedWorkerJournalRoute = "/pubsub/sofa-worker-events-journal"

// OpenEmbeddedEventJournal opens the durable file-backed journal for an
// embedded dev server with a persistent state directory. A blank state directory
// keeps the in-memory fallback used by ephemeral tests.
func OpenEmbeddedEventJournal(stateDir string, cfg EventJournalConfig) (EventJournalStore, error) {
	trimmed := strings.TrimSpace(stateDir)
	if trimmed == "" {
		return NewMemoryEventJournalStore(cfg), nil
	}
	return NewFileEventJournalStore(filepath.Join(trimmed, "nib-event-journal.jsonl"), cfg)
}

// WorkerLifecycleSubscription returns a composable topic handler that ingests
// branded worker lifecycle events into the journal. It uses an explicit match
// rule so it can coexist with an embedding server's existing default worker
// route without violating the Dapr SDK's single-default-route invariant.
func (s *Server) WorkerLifecycleSubscription(topic, route string) (*common.Subscription, common.TopicEventHandler) {
	topic = strings.TrimSpace(topic)
	if topic == "" {
		topic = s.workerEventsTopic()
	}
	route = strings.TrimSpace(route)
	if route == "" {
		route = EmbeddedWorkerJournalRoute
	}
	sub := &common.Subscription{
		PubsubName: daprhost.PubSubComponentName,
		Topic:      topic,
		Route:      route,
		Match:      "true",
	}
	handler := func(ctx context.Context, event *common.TopicEvent) (bool, error) {
		if event == nil {
			return false, nil
		}
		return s.handleWorkerLifecycleEvent(ctx, topic, event.RawData)
	}
	return sub, handler
}

func (s *Server) combineJournalNotifiers(
	prev gentask.JournalNotifier,
	next gentask.JournalNotifier,
) gentask.JournalNotifier {
	if prev == nil {
		return next
	}
	if next == nil {
		return prev
	}
	return func(ctx context.Context, ev tasktypes.PendingEvent) error {
		if err := prev(ctx, ev); err != nil {
			return err
		}
		return next(ctx, ev)
	}
}

type taskJournalPayload struct {
	TaskID     string         `json:"task_id"`
	Generation uint64         `json:"generation"`
	Owner      model.OwnerRef `json:"owner"`
	RunID      string         `json:"run_id"`
	Service    string         `json:"service"`
}

func journalEventFromTaskPending(ev tasktypes.PendingEvent) client.JournalEvent {
	var payload taskJournalPayload
	if len(ev.Payload) > 0 {
		_ = json.Unmarshal(ev.Payload, &payload)
	}
	owner := payload.Owner
	taskID := strings.TrimSpace(ev.TargetActorID)
	if taskID == "" {
		taskID = strings.TrimSpace(payload.TaskID)
	}
	runID := strings.TrimSpace(payload.RunID)
	if runID == "" {
		runID = owner.ID
	}
	return client.JournalEvent{
		EventID:    ev.EventID,
		Type:       ev.TargetMethod,
		Namespace:  owner.Namespace,
		Service:    strings.TrimSpace(payload.Service),
		OwnerKind:  owner.Kind,
		OwnerID:    owner.ID,
		RunID:      runID,
		TaskID:     taskID,
		Generation: payload.Generation,
		Timestamp:  ev.CreatedAt,
		Payload:    ev.Payload,
	}
}

func (s *Server) handleWorkerLifecycleEvent(ctx context.Context, topic string, rawData []byte) (bool, error) {
	if strings.TrimSpace(string(rawData)) == "" {
		return false, nil
	}
	var ev registry.WorkerLifecycleEvent
	if err := json.Unmarshal(rawData, &ev); err != nil {
		return false, err
	}
	kind := strings.TrimSpace(ev.Kind)
	if kind == "" {
		return false, errWorkerLifecycleKindRequired
	}
	eventID := strings.TrimSpace(ev.EventID)
	if eventID == "" {
		eventID = fmt.Sprintf("worker:%s:%s:%d", ev.ProcessID, kind, ev.Seq)
	}
	je := client.JournalEvent{
		EventID:   eventID,
		Type:      "worker." + kind,
		RunID:     strings.TrimSpace(ev.RunID),
		AdminOnly: !isClusterWorkerLifecycle(ev),
		Timestamp: ev.Timestamp,
		Payload:   append(json.RawMessage(nil), rawData...),
	}
	journal := s.EventJournal()
	if journal == nil {
		return true, errors.New("nib server: event journal is not configured")
	}
	if _, _, err := journal.Append(ctx, je); err != nil {
		return true, err
	}
	if s.hub == nil {
		return false, nil
	}
	return false, s.hub.HandleWorkerLifecycle(topic, rawData)
}
