package task

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// TopicTaskLogs is the Dapr PubSub and WebSocket topic carrying high-volume nib task events.
	TopicTaskLogs = "nib.task.logs"
	// TaskEventTaskStarted marks the first executor-facing event emitted after StartExecution succeeds.
	TaskEventTaskStarted = "task_started"
)

// TaskEvent is one fenced work-plane event emitted by a nib worker for a specific task assignment.
type TaskEvent struct {
	Namespace     string          `json:"namespace,omitempty"`
	AuthNamespace string          `json:"auth_namespace,omitempty"`
	EventID       string          `json:"event_id,omitempty"`
	TaskID        string          `json:"task_id"`
	Generation    uint64          `json:"generation"`
	Attempt       uint64          `json:"attempt,omitempty"`
	LeaseID       string          `json:"lease_id,omitempty"`
	ProcessID     string          `json:"process_id,omitempty"`
	AppID         string          `json:"app_id,omitempty"`
	RunID         string          `json:"run_id,omitempty"`
	NodeAddr      string          `json:"node_addr,omitempty"`
	Epoch         uint64          `json:"epoch,omitempty"`
	Type          string          `json:"type"`
	Payload       json.RawMessage `json:"payload,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`

	authProvenanceAmbiguous bool
}

// WithAmbiguousAuthorizationProvenance marks ev as lacking the exact stored
// owner namespace so scoped authorization fails closed while wire labels stay
// normalized.
func (e TaskEvent) WithAmbiguousAuthorizationProvenance() TaskEvent {
	e.authProvenanceAmbiguous = true
	return e
}

// ListTaskEventsResp is the REST projection of one task's retained event history.
type ListTaskEventsResp struct {
	TaskID     string      `json:"task_id"`
	Generation uint64      `json:"generation,omitempty"`
	Events     []TaskEvent `json:"events"`
	Truncated  bool        `json:"truncated,omitempty"`
}

type taskEventBucket struct {
	generation uint64
	attempt    uint64
	leaseID    string
	events     []TaskEvent
	seen       map[string]struct{}
}

// TaskEventBuffer is a bounded, deduplicating, generation/attempt-fenced in-memory event log.
// It is safe for concurrent use by worker ingestion, WebSocket fan-out and HTTP readers.
type TaskEventBuffer struct {
	mu               sync.Mutex
	maxTasks         int
	maxEventsPerTask int
	tasks            map[string]*taskEventBucket
	order            []string
}

// NewTaskEventBuffer constructs a bounded per-task event buffer. Non-positive limits select defaults.
func NewTaskEventBuffer(maxTasks, maxEventsPerTask int) *TaskEventBuffer {
	if maxTasks <= 0 {
		maxTasks = 512
	}
	if maxEventsPerTask <= 0 {
		maxEventsPerTask = 2048
	}
	return &TaskEventBuffer{
		maxTasks:         maxTasks,
		maxEventsPerTask: maxEventsPerTask,
		tasks:            make(map[string]*taskEventBucket, maxTasks),
	}
}

// Append stores ev when it is not a stale generation/attempt or duplicate event id.
func (b *TaskEventBuffer) Append(ev TaskEvent, now time.Time) (TaskEvent, bool) {
	if b == nil {
		return TaskEvent{}, false
	}
	if ev.authProvenanceAmbiguous {
		ev.AuthNamespace = ""
	} else if ev.AuthNamespace == "" {
		ev.AuthNamespace = ev.Namespace
	}
	ev.authProvenanceAmbiguous = false
	ev.TaskID = strings.TrimSpace(ev.TaskID)
	ev.Type = strings.TrimSpace(ev.Type)
	ev.Namespace = strings.TrimSpace(ev.Namespace)
	if ev.TaskID == "" || ev.Type == "" {
		return TaskEvent{}, false
	}
	ev.EventID = strings.TrimSpace(ev.EventID)
	if ev.EventID == "" {
		ev.EventID = uuid.NewString()
	}
	if ev.CreatedAt.IsZero() {
		if now.IsZero() {
			now = time.Now().UTC()
		}
		ev.CreatedAt = now.UTC()
	} else {
		ev.CreatedAt = ev.CreatedAt.UTC()
	}
	ev.Payload = append(json.RawMessage(nil), ev.Payload...)

	b.mu.Lock()
	defer b.mu.Unlock()
	bucket, ok := b.tasks[ev.TaskID]
	if !ok {
		bucket = &taskEventBucket{seen: make(map[string]struct{})}
		b.tasks[ev.TaskID] = bucket
		b.order = append(b.order, ev.TaskID)
		b.evictTasksLocked()
	}
	if !acceptTaskEventFence(bucket, ev) {
		return TaskEvent{}, false
	}
	if _, duplicate := bucket.seen[ev.EventID]; duplicate {
		return TaskEvent{}, false
	}
	bucket.events = append(bucket.events, ev)
	bucket.seen[ev.EventID] = struct{}{}
	for len(bucket.events) > b.maxEventsPerTask {
		evicted := bucket.events[0]
		bucket.events = bucket.events[1:]
		delete(bucket.seen, evicted.EventID)
	}
	b.touchTaskLocked(ev.TaskID)
	return ev, true
}

func acceptTaskEventFence(bucket *taskEventBucket, ev TaskEvent) bool {
	if ev.Generation < bucket.generation {
		return false
	}
	if ev.Generation > bucket.generation {
		bucket.generation = ev.Generation
		bucket.attempt = ev.Attempt
		bucket.leaseID = strings.TrimSpace(ev.LeaseID)
		bucket.events = nil
		bucket.seen = make(map[string]struct{})
		return true
	}
	if ev.Attempt < bucket.attempt {
		return false
	}
	if ev.Attempt > bucket.attempt {
		bucket.attempt = ev.Attempt
		bucket.leaseID = strings.TrimSpace(ev.LeaseID)
		bucket.events = nil
		bucket.seen = make(map[string]struct{})
	}
	return acceptTaskEventLease(bucket, ev.LeaseID)
}

func acceptTaskEventLease(bucket *taskEventBucket, rawLeaseID string) bool {
	leaseID := strings.TrimSpace(rawLeaseID)
	if bucket.leaseID == "" {
		bucket.leaseID = leaseID
		return true
	}
	return leaseID != "" && leaseID == bucket.leaseID
}

// List returns events for taskID. generation 0 selects the latest retained generation; tail <= 0
// returns every retained event, otherwise only the newest tail events are returned.
func (b *TaskEventBuffer) List(taskID string, generation uint64, tail int) (uint64, []TaskEvent, bool) {
	if b == nil {
		return 0, nil, false
	}
	taskID = strings.TrimSpace(taskID)
	b.mu.Lock()
	defer b.mu.Unlock()
	bucket, ok := b.tasks[taskID]
	if !ok {
		return 0, nil, false
	}
	if generation != 0 && generation != bucket.generation {
		return bucket.generation, nil, false
	}
	events := bucket.events
	truncated := false
	if tail > 0 && len(events) > tail {
		events = events[len(events)-tail:]
		truncated = true
	}
	out := make([]TaskEvent, len(events))
	for index, ev := range events {
		ev.Payload = append(json.RawMessage(nil), ev.Payload...)
		out[index] = ev
	}
	return bucket.generation, out, truncated
}

func (b *TaskEventBuffer) touchTaskLocked(taskID string) {
	if len(b.order) == 0 || b.order[len(b.order)-1] == taskID {
		return
	}
	for index, candidate := range b.order {
		if candidate == taskID {
			b.order = append(b.order[:index], b.order[index+1:]...)
			break
		}
	}
	b.order = append(b.order, taskID)
}

func (b *TaskEventBuffer) evictTasksLocked() {
	for len(b.tasks) > b.maxTasks && len(b.order) > 0 {
		oldest := b.order[0]
		b.order = b.order[1:]
		delete(b.tasks, oldest)
	}
}
