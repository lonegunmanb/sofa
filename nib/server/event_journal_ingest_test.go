package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	actorconfig "github.com/dapr/go-sdk/actor/config"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	journalTenant293c      = "fixture-journal-tenant"
	journalScopedAdmin293c = "fixture-journal-scoped-admin"
	journalAdmin293c       = "fixture-journal-admin"
)

var journalTime293c = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

type journalReminder293c struct{}

func (journalReminder293c) RegisterReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}
func (journalReminder293c) UnregisterReminder(context.Context, string, string, string) error {
	return nil
}

func newIngestServer293c(t *testing.T, store EventJournalStore, topic string) *Server {
	t.Helper()
	srv, err := New(Config{
		DevMode: true, EventJournal: store, WorkerEventsTopic: topic,
		Clock: func() time.Time { return journalTime293c },
		AuthPrincipals: []AuthPrincipal{
			{ID: "tenant", Token: journalTenant293c, Role: RoleReadOnly, Namespaces: []string{"home"}},
			{ID: "scoped-admin", Token: journalScopedAdmin293c, Role: RoleAdmin, Namespaces: []string{"home"}},
			{ID: "admin", Token: journalAdmin293c, Role: RoleAdmin, Namespaces: []string{"*"}},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, srv.Stop(ctx))
	})
	return srv
}

func readIngestPage293c(t *testing.T, srv *Server, query, token string) client.EventPage {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/events"+query, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var page client.EventPage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	return page
}

type journalHostCapture293c struct {
	common.Service
	taskFactory actor.FactoryContext
}

func (c *journalHostCapture293c) RegisterActorImplFactoryContext(factory actor.FactoryContext, _ ...actorconfig.Option) {
	if factory().Type() == gentask.ActorType {
		c.taskFactory = factory
	}
}

type journalHostDapr293c struct {
	daprclient.Client
	mu    sync.Mutex
	state map[string][]byte
}

func (d *journalHostDapr293c) GetActorState(_ context.Context, req *daprclient.GetActorStateRequest) (*daprclient.GetActorStateResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return &daprclient.GetActorStateResponse{Data: append([]byte(nil), d.state[req.KeyName]...)}, nil
}

func (d *journalHostDapr293c) SaveStateTransactionally(_ context.Context, _, _ string, operations []*daprclient.ActorStateOperation) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state == nil {
		d.state = make(map[string][]byte)
	}
	for _, op := range operations {
		if op.OperationType == "delete" {
			delete(d.state, op.Key)
		} else {
			d.state[op.Key] = append([]byte(nil), op.Value...)
		}
	}
	return nil
}

func (*journalHostDapr293c) RegisterActorReminder(context.Context, *daprclient.RegisterActorReminderRequest) error {
	return nil
}
func (*journalHostDapr293c) UnregisterActorReminder(context.Context, *daprclient.UnregisterActorReminderRequest) error {
	return nil
}

func TestEventJournal293cProductionActorHostWiring(t *testing.T) {
	store := NewMemoryEventJournalStore(EventJournalConfig{Clock: func() time.Time { return journalTime293c }})
	var callerEvents []task.PendingEvent
	sidecar := &journalHostDapr293c{}
	srv, err := New(Config{
		DevMode: true, EventJournal: store, Clock: func() time.Time { return journalTime293c },
		AuthPrincipals: []AuthPrincipal{{ID: "tenant", Token: journalTenant293c, Role: RoleReadOnly, Namespaces: []string{"home"}}},
		ActorHost: &ActorHostConfig{ClientProvider: func() daprclient.Client { return sidecar }, JournalNotifier: func(_ context.Context, ev task.PendingEvent) error {
			callerEvents = append(callerEvents, ev)
			return nil
		}},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, srv.Stop(ctx))
	})
	capture := &journalHostCapture293c{}
	require.NoError(t, srv.registerActorHost(capture))
	require.NotNil(t, capture.taskFactory)
	impl := capture.taskFactory()
	actorImpl, ok := impl.(*gentask.TaskActor)
	require.True(t, ok)
	owner := model.OwnerRef{Namespace: "home", Kind: "workflow", ID: "host-run", SubID: "node-a"}
	taskID := model.TaskID(owner, 1)
	actorImpl.SetID(taskID)
	actorImpl.SetStateManager(nil)
	issuedAt := time.Now().UTC()
	resp, err := actorImpl.SubmitTask(t.Context(), &task.SubmitTaskReq{Spec: model.TaskSpec{TaskID: taskID, Owner: owner, Executor: "test.executor", Generation: 1, Payload: json.RawMessage(`{}`)}, IssuedAt: issuedAt, SubmitDeadline: issuedAt.Add(time.Minute)})
	require.NoError(t, err)
	require.True(t, resp.Accepted, "%+v", resp)

	require.Len(t, callerEvents, 1)
	page := readIngestPage293c(t, srv, "?run_id=host-run&types=task.status_changed", journalTenant293c)
	require.Len(t, page.Events, 1)
	require.Equal(t, callerEvents[0].EventID, page.Events[0].EventID)
	require.Equal(t, "task.status_changed", page.Events[0].Type)
	require.Equal(t, taskID, page.Events[0].TaskID)
}

func TestEventJournal293cTaskActorRetry(t *testing.T) {
	srv := newIngestServer293c(t, nil, "")
	appendTask := srv.TaskJournalNotifier()
	var deliveries []task.PendingEvent
	notify := func(ctx context.Context, ev task.PendingEvent) error {
		deliveries = append(deliveries, ev)
		if appendTask == nil {
			return errors.New("task journal notifier is not wired")
		}
		if err := appendTask(ctx, ev); err != nil {
			return err
		}
		if len(deliveries) == 1 {
			return errors.New("reply lost after journal append")
		}
		return nil
	}
	owner := model.OwnerRef{Namespace: "home", Kind: "workflow", ID: "run-293c", SubID: "node-a"}
	taskID := model.TaskID(owner, 1)
	newActor := func(sm *actorrt.MemStateManager) *gentask.TaskActor {
		a := gentask.NewTaskActor(gentask.Options{
			Clock: func() time.Time { return journalTime293c }, ReminderScheduler: journalReminder293c{}, JournalNotifier: notify,
		})
		a.SetID(taskID)
		a.SetStateManager(sm)
		return a
	}
	sm := actorrt.NewMemStateManager()
	ctx := t.Context()
	a := newActor(sm)
	resp, err := a.SubmitTask(ctx, &task.SubmitTaskReq{
		Spec:     model.TaskSpec{TaskID: taskID, Owner: owner, Executor: "test.executor", Generation: 1, Payload: json.RawMessage(`{}`)},
		IssuedAt: journalTime293c, SubmitDeadline: journalTime293c.Add(time.Minute),
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	require.NotNil(t, appendTask)
	require.Len(t, deliveries, 1)

	filter := "?run_id=" + owner.ID + "&types=task.status_changed"
	first := readIngestPage293c(t, srv, filter, journalTenant293c)
	require.Len(t, first.Events, 1)
	row := first.Events[0]
	require.NotEmpty(t, row.EventID)
	require.Equal(t, client.JournalEvent{
		Cursor: 1, EventID: deliveries[0].EventID, Type: "task.status_changed", Namespace: owner.Namespace,
		OwnerKind: owner.Kind, OwnerID: owner.ID, RunID: owner.ID, TaskID: taskID, Generation: 1,
		Timestamp: journalTime293c, Payload: deliveries[0].Payload,
	}, row)
	var status struct{ Status model.TaskStatus }
	require.NoError(t, json.Unmarshal(row.Payload, &status))
	require.Equal(t, model.TaskStatusQueued, status.Status)

	a = newActor(sm.SimulateDeactivate())
	_, err = a.RetryQueues(ctx, &task.RetryQueuesReq{})
	require.NoError(t, err)
	require.Equal(t, []task.PendingEvent{deliveries[0], deliveries[0]}, deliveries)
	require.Equal(t, first, readIngestPage293c(t, srv, filter, journalTenant293c))

	waiting, err := a.WaitHuman(ctx, &task.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "decision-293c"})
	require.NoError(t, err)
	require.True(t, waiting.Accepted)
	next := readIngestPage293c(t, srv, "?after_cursor=1", journalTenant293c)
	require.Len(t, next.Events, 2)
	require.Equal(t, "task.status_changed", next.Events[0].Type)
	require.Equal(t, "task.decision_requested", next.Events[1].Type)
	require.Equal(t, uint64(2), next.Events[0].Cursor, "retry must not allocate a cursor")
	require.Equal(t, uint64(3), next.Events[1].Cursor)
}

func ingestSubscription293c(t *testing.T, srv *Server, route, topic string) common.TopicEventHandler {
	t.Helper()
	for _, sub := range srv.pubSubSubscriptions() {
		if sub.route == route {
			require.Equal(t, topic, sub.topic)
			return sub.handle
		}
	}
	t.Fatalf("missing subscription for %s", route)
	return nil
}

func ingestJSON293c(t *testing.T, handler common.TopicEventHandler, ev any) (bool, error) {
	t.Helper()
	raw, err := json.Marshal(ev)
	require.NoError(t, err)
	return handler(t.Context(), &common.TopicEvent{RawData: raw})
}

func ingestFrame293c(t *testing.T, frames <-chan []byte, topic, kind string) WSEvent {
	t.Helper()
	select {
	case raw := <-frames:
		var frame WSEvent
		require.NoError(t, json.Unmarshal(raw, &frame))
		require.Equal(t, topic, frame.Topic)
		require.Equal(t, kind, frame.Type)
		return frame
	default:
		t.Fatalf("no %s frame on %s", kind, topic)
		return WSEvent{}
	}
}

func TestEventJournal293cWorkerVisibility(t *testing.T) {
	const topic = "custom.worker.events"
	srv := newIngestServer293c(t, nil, "  "+topic+"  ")
	require.Equal(t, topic, srv.workerEventsTopic())
	handle := ingestSubscription293c(t, srv, workerRoute281b, topic)
	sub, frames, ok := srv.hub.subscribe(parseWSTopics(topic), nil)
	require.True(t, ok)
	t.Cleanup(func() { srv.hub.unsubscribe(sub) })

	input := []registry.WorkerLifecycleEvent{
		{Kind: registry.WorkerEventDrained, EventID: "drain-293c"},
		{Kind: registry.WorkerEventTaintsCleared},
		{Kind: registry.WorkerEventLivenessChanged, EventID: "liveness-293c"},
		{Kind: registry.WorkerEventTaskStarted, EventID: "started-293c", LeaseKey: "lease-key", RunID: " run-293c "},
		{Kind: registry.WorkerEventDrained, EventID: "lease-drain-293c", LeaseID: "lease-id"},
		{Kind: registry.WorkerEventTaintsCleared, EventID: "key-taints-293c", LeaseKey: "lease-key"},
		{Kind: registry.WorkerEventLivenessChanged, EventID: "run-liveness-293c", RunID: "run-293c"},
		{Kind: registry.WorkerEventDrained, EventID: "node-drain-293c", NodeAddr: "node-a"},
	}
	for i := range input {
		ev := &input[i]
		ev.Seq, ev.ProcessID, ev.Timestamp = uint64(i+1), "worker-293c", journalTime293c
		retry, err := ingestJSON293c(t, handle, ev)
		require.NoError(t, err)
		require.False(t, retry)
		frame := ingestFrame293c(t, frames, topic, ev.Kind)
		var payload registry.WorkerLifecycleEvent
		require.NoError(t, json.Unmarshal(frame.Payload, &payload))
		require.Equal(t, ev.Seq, payload.Seq)
		if ev.EventID == "" {
			retry, err = ingestJSON293c(t, handle, ev)
			require.NoError(t, err)
			require.False(t, retry)
			// Redelivery may fan out again; only the journal promises deduplication.
			select {
			case <-frames:
			default:
			}
		}
	}
	assertWorkerJournal293c(t, srv, input)
}

func assertWorkerJournal293c(t *testing.T, srv *Server, input []registry.WorkerLifecycleEvent) {
	t.Helper()
	admin := readIngestPage293c(t, srv, "", journalAdmin293c)
	require.Len(t, admin.Events, len(input))
	for i, row := range admin.Events {
		ev := input[i]
		wantID := ev.EventID
		if wantID == "" {
			wantID = "worker:worker-293c:taints_cleared:2"
		}
		require.Equal(t, wantID, row.EventID)
		require.Equal(t, uint64(i+1), row.Cursor)
		require.Equal(t, "worker."+ev.Kind, row.Type)
		require.Equal(t, i >= 3, row.AdminOnly, row.EventID)
		require.True(t, journalTime293c.Equal(row.Timestamp))
		var payload registry.WorkerLifecycleEvent
		require.NoError(t, json.Unmarshal(row.Payload, &payload))
		require.Equal(t, ev, payload)
	}
	require.Equal(t, "run-293c", admin.Events[3].RunID)
	for _, token := range []string{journalTenant293c, journalScopedAdmin293c} {
		require.Equal(t, admin.Events[:3], readIngestPage293c(t, srv, "", token).Events)
	}
}

type failingJournal293c struct {
	EventJournalStore
	err      error
	attempts int
}

func (s *failingJournal293c) Append(ctx context.Context, ev client.JournalEvent) (client.JournalEvent, bool, error) {
	s.attempts++
	if s.err != nil {
		return client.JournalEvent{}, false, s.err
	}
	return s.EventJournalStore.Append(ctx, ev)
}

func TestEventJournal293cWorkerRetryAndPoison(t *testing.T) {
	cause := errors.New("journal append unavailable")
	store := &failingJournal293c{EventJournalStore: NewMemoryEventJournalStore(EventJournalConfig{
		Clock: func() time.Time { return journalTime293c },
	}), err: cause}
	topic := registry.DefaultWorkerEventsTopic
	srv := newIngestServer293c(t, store, "")
	handle := ingestSubscription293c(t, srv, workerRoute281b, topic)
	sub, frames, ok := srv.hub.subscribe(parseWSTopics(topic), nil)
	require.True(t, ok)
	t.Cleanup(func() { srv.hub.unsubscribe(sub) })

	cases := []struct {
		raw       string
		wantError bool
	}{
		{"  \n  ", false},
		{`{`, true},
		{`{"kind":"","event_id":"empty-worker-kind"}`, true},
		{`{"kind":" \t","event_id":"blank-worker-kind"}`, true},
	}
	type callbackResult struct {
		retry bool
		err   error
	}
	results := make([]callbackResult, len(cases))
	for i, tc := range cases {
		results[i].retry, results[i].err = handle(t.Context(), &common.TopicEvent{RawData: []byte(tc.raw)})
	}
	poisonAttempts, poisonFrames := store.attempts, len(frames)
	ev := registry.WorkerLifecycleEvent{EventID: "retry-293c", Kind: registry.WorkerEventDrained, ProcessID: "worker-293c", Timestamp: journalTime293c}
	retry, err := ingestJSON293c(t, handle, ev)

	for i, tc := range cases {
		got := results[i]
		require.False(t, got.retry, tc.raw)
		if tc.wantError {
			require.Error(t, got.err, tc.raw)
		} else {
			require.NoError(t, got.err, tc.raw)
		}
	}
	require.Zero(t, poisonAttempts, "poison input must not reach Append")
	require.Zero(t, poisonFrames, "poison input must not fan out")
	require.True(t, retry)
	require.ErrorIs(t, err, cause)
	require.Empty(t, frames, "the failed append must not fan out")
	require.Empty(t, readIngestPage293c(t, srv, "", journalAdmin293c).Events)

	store.err = nil
	retry, err = ingestJSON293c(t, handle, ev)
	require.NoError(t, err)
	require.False(t, retry)
	ingestFrame293c(t, frames, topic, ev.Kind)
	page := readIngestPage293c(t, srv, "", journalAdmin293c)
	require.Len(t, page.Events, 1)
	require.Equal(t, ev.EventID, page.Events[0].EventID)
	require.Equal(t, uint64(1), page.Events[0].Cursor)
	require.Equal(t, 2, store.attempts)
}

func TestEventJournal293cTaskLogsStayOutOfJournal(t *testing.T) {
	srv := newIngestServer293c(t, nil, "")
	_, inserted, err := srv.EventJournal().Append(t.Context(), client.JournalEvent{
		EventID: "lifecycle-293c", Type: "task.status_changed", Namespace: "home", TaskID: "task-293c", Timestamp: journalTime293c,
	})
	require.NoError(t, err)
	require.True(t, inserted)
	before := readIngestPage293c(t, srv, "", journalAdmin293c)
	require.Len(t, before.Events, 1)

	handle := ingestSubscription293c(t, srv, "/pubsub/nib-task-logs", TopicTaskLogs)
	sub, frames, ok := srv.hub.subscribe(parseWSTopics(TopicTaskLogs), nil)
	require.True(t, ok)
	t.Cleanup(func() { srv.hub.unsubscribe(sub) })
	direct := task.TaskEvent{
		Namespace: "home", AuthNamespace: "home", EventID: "direct-log", TaskID: "task-293c",
		Generation: 1, Attempt: 1, LeaseID: "lease-293c", Type: "runtime.log", Payload: json.RawMessage(`{"text":"output"}`),
		CreatedAt: journalTime293c,
	}
	require.NoError(t, srv.EmitTaskEvent(t.Context(), direct))
	pubsub := direct
	pubsub.EventID = "pubsub-log"
	retry, err := ingestJSON293c(t, handle, pubsub)
	require.NoError(t, err)
	require.False(t, retry)

	logs, found := srv.ListTaskEvents(direct.TaskID, 1, 0)
	require.True(t, found)
	require.Equal(t, []task.TaskEvent{direct, pubsub}, logs.Events)
	for _, ev := range []task.TaskEvent{direct, pubsub} {
		frame := ingestFrame293c(t, frames, TopicTaskLogs, ev.Type)
		var payload task.TaskEvent
		require.NoError(t, json.Unmarshal(frame.Payload, &payload))
		require.Equal(t, ev.EventID, payload.EventID)
	}
	require.Equal(t, before, readIngestPage293c(t, srv, "", journalAdmin293c))
}

func TestEventJournal293cEmbeddedDevJournalPersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	cfg := EventJournalConfig{Clock: func() time.Time { return journalTime293c }}
	first, err := OpenEmbeddedEventJournal(dir, cfg)
	require.NoError(t, err)
	ev := client.JournalEvent{
		EventID: "restart-journal-293c", Type: "task.status_changed", Namespace: "home",
		OwnerKind: "workflow", OwnerID: "run", RunID: "run", TaskID: "example-task",
		Timestamp: journalTime293c, Payload: json.RawMessage(`{"task_id":"example-task","owner":{"namespace":"home","kind":"workflow","id":"run"}}`),
	}
	saved, inserted, err := first.Append(t.Context(), ev)
	require.NoError(t, err)
	require.True(t, inserted)
	require.Equal(t, uint64(1), saved.Cursor)
	require.NoError(t, first.Close())

	reopened, err := OpenEmbeddedEventJournal(dir, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	page, err := reopened.ListAfter(t.Context(), EventJournalQuery{Filter: client.EventFilter{TaskID: ev.TaskID}})
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
	require.Equal(t, saved, page.Events[0], "reopening the dev state dir must preserve EventID and cursor")

	second := ev
	second.EventID = "restart-journal-293c-2"
	second.Payload = json.RawMessage(`{"task_id":"example-task","n":2}`)
	savedSecond, insertedSecond, err := reopened.Append(t.Context(), second)
	require.NoError(t, err)
	require.True(t, insertedSecond)
	require.Equal(t, uint64(2), savedSecond.Cursor, "a post-reopen append must advance the cursor")
}

func TestEventJournal293cComposableWorkerSubscriptionHTTP(t *testing.T) {
	cause := errors.New("journal append unavailable")
	store := &failingJournal293c{EventJournalStore: NewMemoryEventJournalStore(EventJournalConfig{
		Clock: func() time.Time { return journalTime293c },
	})}
	topic := brand.DefaultSofa().WorkerEventsTopic()
	srv := newIngestServer293c(t, store, topic)
	sub, ingest := srv.WorkerLifecycleSubscription(topic, EmbeddedWorkerJournalRoute)
	require.Equal(t, daprhost.PubSubComponentName, sub.PubsubName)
	require.Equal(t, topic, sub.Topic)
	require.Equal(t, EmbeddedWorkerJournalRoute, sub.Route)
	require.Equal(t, "true", sub.Match)
	require.NoError(t, srv.InternalService().AddTopicEventHandler(sub, ingest))
	require.NoError(t, srv.StartInternal(t.Context()))

	base := "http://" + srv.InternalAddr()
	code, body := journalCallbackHTTP293c(t, http.MethodGet, base+"/dapr/subscribe", nil)
	require.Equal(t, http.StatusOK, code, string(body))
	var subscriptions []struct {
		Topic  string `json:"topic"`
		Routes struct {
			Default string `json:"default"`
			Rules   []struct {
				Match string `json:"match"`
				Path  string `json:"path"`
			} `json:"rules"`
		} `json:"routes"`
	}
	require.NoError(t, json.Unmarshal(body, &subscriptions))
	route := ""
	for _, sub := range subscriptions {
		if sub.Topic != topic {
			continue
		}
		for _, rule := range sub.Routes.Rules {
			if rule.Match == "true" && rule.Path != "" {
				route = rule.Path
				break
			}
		}
	}
	require.Equal(t, EmbeddedWorkerJournalRoute, route, "discovery must advertise the composable matching callback route")

	ev := registry.WorkerLifecycleEvent{
		EventID: "embedded-drained-293c", Kind: registry.WorkerEventDrained, Seq: 1,
		ProcessID: "worker-1", Timestamp: journalTime293c,
	}
	first := journalWorkerCloudEvent293c(t, topic, ev)
	code, body = journalCallbackHTTP293c(t, http.MethodPost, base+route, first)
	require.Equal(t, http.StatusOK, code, string(body))
	require.Equal(t, common.SubscriptionResponseStatusSuccess, journalAckStatus293c(t, body))
	query := "?types=worker.drained"
	page := readIngestPage293c(t, srv, query, journalTenant293c)
	require.Len(t, page.Events, 1)
	require.Equal(t, ev.EventID, page.Events[0].EventID)
	require.Equal(t, uint64(1), page.Events[0].Cursor)

	code, body = journalCallbackHTTP293c(t, http.MethodPost, base+route, first)
	require.Equal(t, http.StatusOK, code, string(body))
	require.Equal(t, common.SubscriptionResponseStatusSuccess, journalAckStatus293c(t, body))
	page = readIngestPage293c(t, srv, query, journalTenant293c)
	require.Len(t, page.Events, 1, "redelivery must not allocate a second cursor")
	require.Equal(t, uint64(1), page.Events[0].Cursor)

	store.err = cause
	ev.EventID, ev.Seq = "embedded-drained-293c-2", 2
	second := journalWorkerCloudEvent293c(t, topic, ev)
	code, body = journalCallbackHTTP293c(t, http.MethodPost, base+route, second)
	require.Equal(t, http.StatusOK, code, string(body))
	require.Equal(t, common.SubscriptionResponseStatusRetry, journalAckStatus293c(t, body))
	require.Len(t, readIngestPage293c(t, srv, query, journalTenant293c).Events, 1)

	store.err = nil
	code, body = journalCallbackHTTP293c(t, http.MethodPost, base+route, second)
	require.Equal(t, http.StatusOK, code, string(body))
	require.Equal(t, common.SubscriptionResponseStatusSuccess, journalAckStatus293c(t, body))
	page = readIngestPage293c(t, srv, query, journalTenant293c)
	require.Len(t, page.Events, 2)
	require.Equal(t, ev.EventID, page.Events[1].EventID)
	require.Equal(t, uint64(2), page.Events[1].Cursor)
}

func journalCallbackHTTP293c(t *testing.T, method, url string, raw []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(string(raw)))
	require.NoError(t, err)
	if raw != nil {
		req.Header.Set("Content-Type", "application/cloudevents+json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}

func journalWorkerCloudEvent293c(t *testing.T, topic string, ev registry.WorkerLifecycleEvent) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"id": ev.EventID, "source": "/nib/registry", "specversion": "1.0",
		"type": "com.dapr.event.sent", "datacontenttype": "application/json",
		"pubsubname": daprhost.PubSubComponentName, "topic": topic, "data": ev,
	})
	require.NoError(t, err)
	return raw
}

func journalAckStatus293c(t *testing.T, body []byte) common.SubscriptionResponseStatus {
	t.Helper()
	var ack struct {
		Status common.SubscriptionResponseStatus `json:"status"`
	}
	require.NoError(t, json.Unmarshal(body, &ack))
	return ack.Status
}
