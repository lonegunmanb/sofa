package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
)

// Stage 16 shims keep existing server_test fakes implementing the extended RegistryClient.
func (f *fakeRegistryClient) ArchiveShutdownWorker(_ context.Context, req *registry.ArchiveShutdownWorkerReq) (*registry.ArchiveShutdownWorkerResp, error) {
	return &registry.ArchiveShutdownWorkerResp{ProcessID: req.ProcessID, Archived: true}, nil
}

func (f *fakeRegistryClient) SetAutoResumeBlocked(_ context.Context, req *registry.SetAutoResumeBlockedReq) (*registry.SetAutoResumeBlockedResp, error) {
	return &registry.SetAutoResumeBlockedResp{Blocked: req.Blocked}, nil
}

func (f *fakeRegistryClient) GetAutoResumeBlocked(_ context.Context, _ *registry.GetAutoResumeBlockedReq) (*registry.GetAutoResumeBlockedResp, error) {
	return &registry.GetAutoResumeBlockedResp{}, nil
}

func (c *qc137RegistryClient) ArchiveShutdownWorker(_ context.Context, req *registry.ArchiveShutdownWorkerReq) (*registry.ArchiveShutdownWorkerResp, error) {
	return &registry.ArchiveShutdownWorkerResp{ProcessID: req.ProcessID, Archived: true}, nil
}

func (c *qc137RegistryClient) SetAutoResumeBlocked(_ context.Context, req *registry.SetAutoResumeBlockedReq) (*registry.SetAutoResumeBlockedResp, error) {
	return &registry.SetAutoResumeBlockedResp{Blocked: req.Blocked}, nil
}

func (c *qc137RegistryClient) GetAutoResumeBlocked(_ context.Context, _ *registry.GetAutoResumeBlockedReq) (*registry.GetAutoResumeBlockedResp, error) {
	return &registry.GetAutoResumeBlockedResp{}, nil
}

type stage16CallLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *stage16CallLog) append(call string) {
	l.mu.Lock()
	l.calls = append(l.calls, call)
	l.mu.Unlock()
}

func (l *stage16CallLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.calls))
	copy(out, l.calls)
	return out
}

type stage16DaprCall struct {
	kind      string
	actorType string
	actorID   string
	appID     string
	method    string
	verb      string
	body      []byte
}

// stage16RecordingDapr records every production adapter call while embedding
// the Dapr client interface so only the actor and service-invocation routes
// exercised by the Stage 16 adapters need implementations.
type stage16RecordingDapr struct {
	daprclient.Client
	log             *stage16CallLog
	mu              sync.Mutex
	calls           []stage16DaprCall
	actorResponses  map[string][]byte
	methodResponses map[string][]byte
}

func (r *stage16RecordingDapr) InvokeActor(_ context.Context, req *daprclient.InvokeActorRequest) (*daprclient.InvokeActorResponse, error) {
	r.mu.Lock()
	r.calls = append(r.calls, stage16DaprCall{
		kind: "actor", actorType: req.ActorType, actorID: req.ActorID, method: req.Method,
		body: append([]byte(nil), req.Data...),
	})
	resp := r.actorResponses[req.ActorType+"/"+req.ActorID+"/"+req.Method]
	r.mu.Unlock()
	if r.log != nil {
		r.log.append("actor:" + req.ActorType + "/" + req.ActorID + "/" + req.Method)
	}
	if resp == nil {
		return &daprclient.InvokeActorResponse{}, nil
	}
	return &daprclient.InvokeActorResponse{Data: append([]byte(nil), resp...)}, nil
}

func (r *stage16RecordingDapr) InvokeMethodWithContent(_ context.Context, appID, methodName, verb string, content *daprclient.DataContent) ([]byte, error) {
	var body []byte
	if content != nil {
		body = append([]byte(nil), content.Data...)
	}
	r.mu.Lock()
	r.calls = append(r.calls, stage16DaprCall{
		kind: "method", appID: appID, method: methodName, verb: verb, body: body,
	})
	resp := r.methodResponses[appID+"/"+methodName]
	r.mu.Unlock()
	if r.log != nil {
		r.log.append("method:" + appID + "/" + methodName)
	}
	if resp == nil {
		return nil, nil
	}
	return append([]byte(nil), resp...), nil
}

func (r *stage16RecordingDapr) recordedCalls() []stage16DaprCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]stage16DaprCall, len(r.calls))
	for i, c := range r.calls {
		out[i] = c
		out[i].body = append([]byte(nil), c.body...)
	}
	return out
}

type stage16ShutdownPublisherMock struct {
	mu     sync.Mutex
	log    *stage16CallLog
	events []registry.WorkerShutdownEvent
}

func (p *stage16ShutdownPublisherMock) PublishShutdownEvent(_ context.Context, event registry.WorkerShutdownEvent) error {
	p.mu.Lock()
	p.events = append(p.events, event)
	p.mu.Unlock()
	if p.log != nil {
		p.log.append("publish:" + event.Kind)
	}
	return nil
}

type stage16TrackerMock struct {
	mu      sync.Mutex
	tracked []string
}

func (t *stage16TrackerMock) TrackTask(taskID string, _ uint64) {
	t.mu.Lock()
	t.tracked = append(t.tracked, taskID)
	t.mu.Unlock()
}

func stage16RoundTrip[T any](t *testing.T, in T) T {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal %T: %v", in, err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %T: %v", in, err)
	}
	return out
}

func TestStage16ContractSmoke_JSONWireRoundTrips(t *testing.T) {
	t.Parallel()
	if registry.TaintShuttingDown != "nib.system/shutting-down" || registry.TopicWorkerShutdown != "nib.worker.shutdown" {
		t.Fatalf("unexpected shutdown constants: taint=%q topic=%q", registry.TaintShuttingDown, registry.TopicWorkerShutdown)
	}
	if registry.WorkerEventShutdownRequested != "shutdown_requested" || registry.WorkerEventShutdownCompleted != "shutdown_completed" {
		t.Fatalf("unexpected shutdown event constants")
	}
	if task.PauseSourceManual != "manual" || task.PauseSourceEvacuation != "evacuation" || task.PauseSourceEstop != "estop" {
		t.Fatalf("unexpected pause source constants")
	}

	event := registry.WorkerShutdownEvent{
		EventID:   "evt-1",
		Kind:      registry.WorkerEventShutdownRequested,
		ProcessID: "proc-1",
		AppID:     "app-1",
		ActiveTasks: []registry.ShutdownTaskRef{{
			TaskID: "task-1", Generation: 2, Attempt: 1, LeaseID: "lease-1", LeaseKey: "key-1",
		}},
		Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	gotEvent := stage16RoundTrip(t, event)
	if gotEvent.EventID != event.EventID || gotEvent.Kind != event.Kind || len(gotEvent.ActiveTasks) != 1 || gotEvent.ActiveTasks[0].LeaseKey != "key-1" {
		t.Fatalf("WorkerShutdownEvent round-trip mismatch: %+v", gotEvent)
	}

	archiveReq := stage16RoundTrip(t, registry.ArchiveShutdownWorkerReq{ProcessID: "proc-1"})
	if archiveReq.ProcessID != "proc-1" {
		t.Fatalf("ArchiveShutdownWorkerReq round-trip mismatch: %+v", archiveReq)
	}
	archiveResp := stage16RoundTrip(t, registry.ArchiveShutdownWorkerResp{ProcessID: "proc-1", Archived: true})
	if !archiveResp.Archived || archiveResp.ProcessID != "proc-1" {
		t.Fatalf("ArchiveShutdownWorkerResp round-trip mismatch: %+v", archiveResp)
	}

	setReq := stage16RoundTrip(t, registry.SetAutoResumeBlockedReq{Blocked: true, Reason: "drain"})
	if !setReq.Blocked || setReq.Reason != "drain" {
		t.Fatalf("SetAutoResumeBlockedReq round-trip mismatch: %+v", setReq)
	}
	setResp := stage16RoundTrip(t, registry.SetAutoResumeBlockedResp{Blocked: true})
	if !setResp.Blocked {
		t.Fatalf("SetAutoResumeBlockedResp round-trip mismatch: %+v", setResp)
	}
	getResp := stage16RoundTrip(t, registry.GetAutoResumeBlockedResp{Blocked: true, EmergencyStop: true})
	if !getResp.Blocked || !getResp.EmergencyStop {
		t.Fatalf("GetAutoResumeBlockedResp round-trip mismatch: %+v", getResp)
	}

	taintReq := registry.UpdateTaintsReq{
		ProcessID: "proc-1", Mode: registry.TaintUpdateModeAdd,
		Add: []string{registry.TaintShuttingDown}, AllowSystemTaintMutation: true,
	}
	rawTaint, err := json.Marshal(taintReq)
	if err != nil {
		t.Fatalf("marshal UpdateTaintsReq: %v", err)
	}
	var taintWire map[string]any
	if err := json.Unmarshal(rawTaint, &taintWire); err != nil {
		t.Fatalf("unmarshal UpdateTaintsReq wire: %v", err)
	}
	if taintWire["allow_system_taint_mutation"] != true {
		t.Fatalf("UpdateTaintsReq missing allow_system_taint_mutation wire field: %s", rawTaint)
	}
	gotTaint := stage16RoundTrip(t, taintReq)
	if !gotTaint.AllowSystemTaintMutation || len(gotTaint.Add) != 1 || gotTaint.Add[0] != registry.TaintShuttingDown {
		t.Fatalf("UpdateTaintsReq round-trip mismatch: %+v", gotTaint)
	}

	pauseReq := stage16RoundTrip(t, task.PauseTaskReq{
		TaskID: "task-1", Generation: 2, ControlVersion: 7,
		Source: task.PauseSourceEvacuation, ExpectedProcessID: "proc-1",
	})
	if pauseReq.Source != task.PauseSourceEvacuation || pauseReq.ExpectedProcessID != "proc-1" {
		t.Fatalf("PauseTaskReq round-trip mismatch: %+v", pauseReq)
	}
	resumeReq := stage16RoundTrip(t, task.ResumeTaskReq{
		TaskID: "task-1", Generation: 2, ControlVersion: 8,
		Source: task.PauseSourceEvacuation, EvacuationProcessID: "proc-1",
	})
	if resumeReq.Source != task.PauseSourceEvacuation || resumeReq.EvacuationProcessID != "proc-1" {
		t.Fatalf("ResumeTaskReq round-trip mismatch: %+v", resumeReq)
	}
	getTaskResp := stage16RoundTrip(t, task.GetTaskResp{
		Found: true, PauseSource: task.PauseSourceEvacuation, EvacuationProcessID: "proc-1",
	})
	if getTaskResp.PauseSource != task.PauseSourceEvacuation || getTaskResp.EvacuationProcessID != "proc-1" {
		t.Fatalf("GetTaskResp round-trip mismatch: %+v", getTaskResp)
	}

	stub := registry.NewClientStub(nil)
	if _, err := stub.ArchiveShutdownWorker(context.Background(), &registry.ArchiveShutdownWorkerReq{}); !errors.Is(err, registry.ErrClientStubNotBound) {
		t.Fatalf("expected ErrClientStubNotBound from ArchiveShutdownWorker, got %v", err)
	}
	if _, err := stub.SetAutoResumeBlocked(context.Background(), &registry.SetAutoResumeBlockedReq{}); !errors.Is(err, registry.ErrClientStubNotBound) {
		t.Fatalf("expected ErrClientStubNotBound from SetAutoResumeBlocked, got %v", err)
	}
	if _, err := stub.GetAutoResumeBlocked(context.Background(), &registry.GetAutoResumeBlockedReq{}); !errors.Is(err, registry.ErrClientStubNotBound) {
		t.Fatalf("expected ErrClientStubNotBound from GetAutoResumeBlocked, got %v", err)
	}
}

func stage16WireMap(t *testing.T, in any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal %T: %v", in, err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal %T wire: %v", in, err)
	}
	return m
}

func stage16DecodeLiteral[T any](t *testing.T, fixture string) T {
	t.Helper()
	var out T
	if err := json.Unmarshal([]byte(fixture), &out); err != nil {
		t.Fatalf("decode literal %T fixture %s: %v", out, fixture, err)
	}
	return out
}

func TestStage16ContractSmoke_WireSchemaPinned(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	event := registry.WorkerShutdownEvent{
		EventID:   "evt-1",
		Kind:      registry.WorkerEventShutdownCompleted,
		ProcessID: "p",
		AppID:     "app-1",
		ActiveTasks: []registry.ShutdownTaskRef{{
			TaskID: "t", Generation: 2, Attempt: 1, LeaseID: "lease-1", LeaseKey: "key-1",
		}},
		Timestamp: fixed,
	}
	const eventFixture = `{"event_id":"evt-1","kind":"shutdown_completed","process_id":"p","app_id":"app-1","active_tasks":[{"task_id":"t","generation":2,"attempt":1,"lease_id":"lease-1","lease_key":"key-1"}],"timestamp":"2026-01-02T03:04:05Z"}`
	rawEvent, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal WorkerShutdownEvent: %v", err)
	}
	if string(rawEvent) != eventFixture {
		t.Fatalf("WorkerShutdownEvent wire = %s, want %s", rawEvent, eventFixture)
	}
	decodedEvent := stage16DecodeLiteral[registry.WorkerShutdownEvent](t, eventFixture)
	if decodedEvent.EventID != "evt-1" || decodedEvent.Kind != registry.WorkerEventShutdownCompleted ||
		decodedEvent.ProcessID != "p" || decodedEvent.AppID != "app-1" || !decodedEvent.Timestamp.Equal(fixed) ||
		len(decodedEvent.ActiveTasks) != 1 {
		t.Fatalf("WorkerShutdownEvent literal decode mismatch: %+v", decodedEvent)
	}
	ref := decodedEvent.ActiveTasks[0]
	if ref.TaskID != "t" || ref.Generation != 2 || ref.Attempt != 1 || ref.LeaseID != "lease-1" || ref.LeaseKey != "key-1" {
		t.Fatalf("ShutdownTaskRef literal decode mismatch: %+v", ref)
	}

	emptyEvent := registry.WorkerShutdownEvent{
		EventID: "evt-2", Kind: registry.WorkerEventShutdownRequested, ProcessID: "p", AppID: "app-1", Timestamp: fixed,
	}
	const emptyEventFixture = `{"event_id":"evt-2","kind":"shutdown_requested","process_id":"p","app_id":"app-1","timestamp":"2026-01-02T03:04:05Z"}`
	rawEmpty, err := json.Marshal(emptyEvent)
	if err != nil {
		t.Fatalf("marshal empty WorkerShutdownEvent: %v", err)
	}
	if string(rawEmpty) != emptyEventFixture {
		t.Fatalf("empty WorkerShutdownEvent wire = %s, want %s", rawEmpty, emptyEventFixture)
	}
	if _, present := stage16WireMap(t, emptyEvent)["active_tasks"]; present {
		t.Fatalf("empty WorkerShutdownEvent must omit active_tasks: %s", rawEmpty)
	}
	emptySliceEvent := emptyEvent
	emptySliceEvent.ActiveTasks = []registry.ShutdownTaskRef{}
	if _, present := stage16WireMap(t, emptySliceEvent)["active_tasks"]; present {
		t.Fatalf("empty-slice WorkerShutdownEvent must omit active_tasks")
	}

	archiveOK := stage16DecodeLiteral[registry.ArchiveShutdownWorkerResp](t, `{"process_id":"p","archived":true}`)
	if !archiveOK.Archived || archiveOK.ProcessID != "p" || archiveOK.AlreadyGone || archiveOK.Reason != "" {
		t.Fatalf("archive success fixture mismatch: %+v", archiveOK)
	}
	archiveGone := stage16DecodeLiteral[registry.ArchiveShutdownWorkerResp](t, `{"process_id":"p","archived":false,"already_gone":true,"reason":"already_gone"}`)
	if archiveGone.Archived || !archiveGone.AlreadyGone || archiveGone.Reason != registry.ArchiveAlreadyGone {
		t.Fatalf("archive already_gone fixture mismatch: %+v", archiveGone)
	}
	archiveRejected := stage16DecodeLiteral[registry.ArchiveShutdownWorkerResp](t, `{"archived":false,"reason":"rejected_active_slots"}`)
	if archiveRejected.Archived || archiveRejected.Reason != registry.ArchiveRejectedActiveSlots {
		t.Fatalf("archive rejected fixture mismatch: %+v", archiveRejected)
	}

	pause := task.PauseTaskReq{
		TaskID: "t", Generation: 2, ControlVersion: 7, Reason: "evacuate",
		Source: task.PauseSourceEvacuation, ExpectedProcessID: "p",
	}
	pauseWire := stage16WireMap(t, pause)
	if pauseWire["source"] != "evacuation" || pauseWire["expected_process_id"] != "p" {
		t.Fatalf("PauseTaskReq provenance keys missing: %v", pauseWire)
	}
	legacyPause := task.PauseTaskReq{TaskID: "t", Generation: 2, ControlVersion: 7, Reason: "evacuate"}
	legacyPauseWire := stage16WireMap(t, legacyPause)
	if _, present := legacyPauseWire["source"]; present {
		t.Fatalf("legacy PauseTaskReq must omit source: %v", legacyPauseWire)
	}
	if _, present := legacyPauseWire["expected_process_id"]; present {
		t.Fatalf("legacy PauseTaskReq must omit expected_process_id: %v", legacyPauseWire)
	}
	decodedPause := stage16DecodeLiteral[task.PauseTaskReq](t, `{"task_id":"t","generation":2,"control_version":7,"reason":"evacuate","source":"evacuation","expected_process_id":"p"}`)
	if decodedPause.Source != task.PauseSourceEvacuation || decodedPause.ExpectedProcessID != "p" {
		t.Fatalf("PauseTaskReq literal decode mismatch: %+v", decodedPause)
	}

	resume := task.ResumeTaskReq{
		TaskID: "t", Generation: 2, ControlVersion: 8,
		ResumedAt: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
		Source:    task.PauseSourceEvacuation, EvacuationProcessID: "p",
	}
	resumeWire := stage16WireMap(t, resume)
	if resumeWire["source"] != "evacuation" || resumeWire["evacuation_process_id"] != "p" {
		t.Fatalf("ResumeTaskReq provenance keys missing: %v", resumeWire)
	}
	legacyResume := task.ResumeTaskReq{
		TaskID: "t", Generation: 2, ControlVersion: 8,
		ResumedAt: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
	}
	legacyResumeWire := stage16WireMap(t, legacyResume)
	if _, present := legacyResumeWire["source"]; present {
		t.Fatalf("legacy ResumeTaskReq must omit source: %v", legacyResumeWire)
	}
	if _, present := legacyResumeWire["evacuation_process_id"]; present {
		t.Fatalf("legacy ResumeTaskReq must omit evacuation_process_id: %v", legacyResumeWire)
	}
	decodedResume := stage16DecodeLiteral[task.ResumeTaskReq](t, `{"task_id":"t","generation":2,"control_version":8,"resumed_at":"2026-01-02T03:04:06Z","source":"evacuation","evacuation_process_id":"p"}`)
	if decodedResume.Source != task.PauseSourceEvacuation || decodedResume.EvacuationProcessID != "p" {
		t.Fatalf("ResumeTaskReq literal decode mismatch: %+v", decodedResume)
	}

	getResp := task.GetTaskResp{
		Found: true, Status: model.TaskStatusPaused, Generation: 2, Attempt: 1, ProcessID: "p",
		PauseSource: task.PauseSourceEvacuation, EvacuationProcessID: "p",
	}
	getWire := stage16WireMap(t, getResp)
	if getWire["pause_source"] != "evacuation" || getWire["evacuation_process_id"] != "p" {
		t.Fatalf("GetTaskResp provenance keys missing: %v", getWire)
	}
	legacyGet := task.GetTaskResp{Found: true, Status: model.TaskStatusPaused, Generation: 2, Attempt: 1, ProcessID: "p"}
	legacyGetWire := stage16WireMap(t, legacyGet)
	if _, present := legacyGetWire["pause_source"]; present {
		t.Fatalf("legacy GetTaskResp must omit pause_source: %v", legacyGetWire)
	}
	if _, present := legacyGetWire["evacuation_process_id"]; present {
		t.Fatalf("legacy GetTaskResp must omit evacuation_process_id: %v", legacyGetWire)
	}
	decodedGet := stage16DecodeLiteral[task.GetTaskResp](t, `{"found":true,"status":"PAUSED","generation":2,"attempt":1,"process_id":"p","pause_source":"evacuation","evacuation_process_id":"p"}`)
	if !decodedGet.Found || decodedGet.Status != model.TaskStatusPaused || decodedGet.PauseSource != task.PauseSourceEvacuation || decodedGet.EvacuationProcessID != "p" {
		t.Fatalf("GetTaskResp literal decode mismatch: %+v", decodedGet)
	}

	const latchFixture = `{"blocked":false,"emergency_stop":true}`
	rawLatch, err := json.Marshal(registry.GetAutoResumeBlockedResp{Blocked: false, EmergencyStop: true})
	if err != nil {
		t.Fatalf("marshal GetAutoResumeBlockedResp: %v", err)
	}
	if string(rawLatch) != latchFixture {
		t.Fatalf("GetAutoResumeBlockedResp wire = %s, want %s", rawLatch, latchFixture)
	}
	decodedLatch := stage16DecodeLiteral[registry.GetAutoResumeBlockedResp](t, latchFixture)
	if decodedLatch.Blocked || !decodedLatch.EmergencyStop {
		t.Fatalf("GetAutoResumeBlockedResp literal decode mismatch: %+v", decodedLatch)
	}
	rawUnblocked, err := json.Marshal(registry.GetAutoResumeBlockedResp{})
	if err != nil {
		t.Fatalf("marshal unblocked GetAutoResumeBlockedResp: %v", err)
	}
	if string(rawUnblocked) != `{"blocked":false,"emergency_stop":false}` {
		t.Fatalf("GetAutoResumeBlockedResp must emit explicit blocked:false: %s", rawUnblocked)
	}
	legacyLatch := stage16DecodeLiteral[registry.GetAutoResumeBlockedResp](t, `{"blocked":true}`)
	if !legacyLatch.Blocked || legacyLatch.EmergencyStop {
		t.Fatalf("legacy GetAutoResumeBlockedResp decode mismatch: %+v", legacyLatch)
	}

	rawSetReq, err := json.Marshal(registry.SetAutoResumeBlockedReq{Blocked: false})
	if err != nil {
		t.Fatalf("marshal SetAutoResumeBlockedReq: %v", err)
	}
	if string(rawSetReq) != `{"blocked":false}` {
		t.Fatalf("SetAutoResumeBlockedReq wire = %s", rawSetReq)
	}
	rawSetResp, err := json.Marshal(registry.SetAutoResumeBlockedResp{Blocked: false})
	if err != nil {
		t.Fatalf("marshal SetAutoResumeBlockedResp: %v", err)
	}
	if string(rawSetResp) != `{"blocked":false}` {
		t.Fatalf("SetAutoResumeBlockedResp wire = %s", rawSetResp)
	}
}

func TestStage16ContractSmoke_GetAutoResumeBlockedPreservesEmergencyStop(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		wire        string
		wantBlocked bool
		wantEstop   bool
	}{
		{name: "estop_only", wire: `{"blocked":false,"emergency_stop":true}`, wantBlocked: false, wantEstop: true},
		{name: "system_pause_only", wire: `{"blocked":true,"emergency_stop":false}`, wantBlocked: true, wantEstop: false},
		{name: "both_latches", wire: `{"blocked":true,"emergency_stop":true}`, wantBlocked: true, wantEstop: true},
		{name: "neither_latch", wire: `{"blocked":false,"emergency_stop":false}`, wantBlocked: false, wantEstop: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := &stage16RecordingDapr{
				actorResponses: map[string][]byte{
					registry.ActorType + "/" + registry.GlobalActorID + "/GetAutoResumeBlocked": []byte(tc.wire),
				},
			}
			adapter := server.DaprRegistryClient{ClientProvider: func() daprclient.Client { return rec }}
			resp, err := adapter.GetAutoResumeBlocked(context.Background(), &registry.GetAutoResumeBlockedReq{})
			if err != nil {
				t.Fatalf("GetAutoResumeBlocked: %v", err)
			}
			if resp.Blocked != tc.wantBlocked || resp.EmergencyStop != tc.wantEstop {
				t.Fatalf("GetAutoResumeBlocked = %+v, want blocked=%v emergency_stop=%v", resp, tc.wantBlocked, tc.wantEstop)
			}
			calls := rec.recordedCalls()
			if len(calls) != 1 || calls[0].kind != "actor" || calls[0].actorType != registry.ActorType ||
				calls[0].actorID != registry.GlobalActorID || calls[0].method != "GetAutoResumeBlocked" {
				t.Fatalf("unexpected adapter route: %+v", calls)
			}
		})
	}
}

func TestStage16ContractSmoke_CallChain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	log := &stage16CallLog{}
	rec := &stage16RecordingDapr{
		log: log,
		actorResponses: map[string][]byte{
			registry.ActorType + "/" + registry.GlobalActorID + "/UpdateTaints":          []byte(`{"process_id":"p","taints":["nib.system/shutting-down"],"tainted":true,"updated":true}`),
			registry.ActorType + "/" + registry.GlobalActorID + "/ArchiveShutdownWorker": []byte(`{"process_id":"p","archived":true}`),
			registry.ActorType + "/" + registry.GlobalActorID + "/GetAutoResumeBlocked":  []byte(`{"blocked":false,"emergency_stop":false}`),
			task.ActorType + "/t/PauseTask":                                              []byte(`{"accepted":true,"status":"PAUSED"}`),
			task.ActorType + "/t/GetTask":                                                []byte(`{"found":true,"status":"PAUSED","generation":2,"attempt":1,"process_id":"p","pause_source":"evacuation","evacuation_process_id":"p"}`),
			task.ActorType + "/t/ResumeTask":                                             []byte(`{"accepted":true,"status":"QUEUED"}`),
		},
		methodResponses: map[string][]byte{
			"app-1/pause_task": []byte(`{"accepted":true,"found":true,"process_id":"p"}`),
		},
	}
	provider := func() daprclient.Client { return rec }
	reg := server.DaprRegistryClient{ClientProvider: provider}
	tasks := server.DaprTaskClient{ClientProvider: provider}
	workers := server.DaprWorkerInvoker{ClientProvider: provider}
	publisher := &stage16ShutdownPublisherMock{log: log}
	tracker := &stage16TrackerMock{}
	opts := worker.Options{ShutdownPublisher: publisher}
	if opts.ShutdownPublisher == nil {
		t.Fatal("Options.ShutdownPublisher is nil")
	}

	// Slice 269 ordering: shutdown_requested -> taint -> worker /pause_task ->
	// actor PauseTask(expected_process_id=p) -> shutdown_completed -> archive ->
	// latch read -> GetTask(PAUSED/evacuation/p) -> ResumeTask.
	if err := opts.ShutdownPublisher.PublishShutdownEvent(ctx, registry.WorkerShutdownEvent{
		EventID: "evt-1", Kind: registry.WorkerEventShutdownRequested, ProcessID: "p", AppID: "app-1",
		ActiveTasks: []registry.ShutdownTaskRef{{TaskID: "t", Generation: 2, Attempt: 1, LeaseID: "lease-1", LeaseKey: "key-1"}},
		Timestamp:   time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}); err != nil {
		t.Fatalf("publish requested: %v", err)
	}
	if _, err := reg.UpdateTaints(ctx, &registry.UpdateTaintsReq{
		ProcessID: "p", Mode: registry.TaintUpdateModeAdd,
		Add: []string{registry.TaintShuttingDown}, AllowSystemTaintMutation: true,
	}); err != nil {
		t.Fatalf("UpdateTaints: %v", err)
	}
	if _, err := workers.PauseTask(ctx, "app-1", &worker.ControlTaskReq{
		TaskID: "t", Generation: 2, Attempt: 1, LeaseID: "lease-1", ProcessID: "p", Reason: "evacuate",
	}); err != nil {
		t.Fatalf("worker PauseTask: %v", err)
	}
	if _, err := tasks.PauseTask(ctx, &task.PauseTaskReq{
		TaskID: "t", Generation: 2, ControlVersion: 7, Reason: "evacuate",
		Source: task.PauseSourceEvacuation, ExpectedProcessID: "p",
	}); err != nil {
		t.Fatalf("task PauseTask: %v", err)
	}
	if err := publisher.PublishShutdownEvent(ctx, registry.WorkerShutdownEvent{
		EventID: "evt-2", Kind: registry.WorkerEventShutdownCompleted, ProcessID: "p", AppID: "app-1",
		Timestamp: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
	}); err != nil {
		t.Fatalf("publish completed: %v", err)
	}
	if _, err := reg.ArchiveShutdownWorker(ctx, &registry.ArchiveShutdownWorkerReq{ProcessID: "p"}); err != nil {
		t.Fatalf("ArchiveShutdownWorker: %v", err)
	}
	blocked, err := reg.GetAutoResumeBlocked(ctx, &registry.GetAutoResumeBlockedReq{})
	if err != nil {
		t.Fatalf("GetAutoResumeBlocked: %v", err)
	}
	if blocked.Blocked || blocked.EmergencyStop {
		t.Fatalf("auto-resume must be permitted before recovery: %+v", blocked)
	}
	gotTask, err := tasks.GetTask(ctx, &task.GetTaskReq{TaskID: "t", Generation: 2})
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if !gotTask.Found || gotTask.Status != model.TaskStatusPaused ||
		gotTask.PauseSource != task.PauseSourceEvacuation || gotTask.EvacuationProcessID != "p" {
		t.Fatalf("GetTask did not return PAUSED/evacuation/p: %+v", gotTask)
	}
	if _, err := tasks.ResumeTask(ctx, &task.ResumeTaskReq{
		TaskID: "t", Generation: 2, ControlVersion: 8,
		ResumedAt: time.Date(2026, 1, 2, 3, 4, 7, 0, time.UTC),
		Source:    task.PauseSourceEvacuation, EvacuationProcessID: "p",
	}); err != nil {
		t.Fatalf("ResumeTask: %v", err)
	}
	tracker.TrackTask("t", 2)

	wantOrder := []string{
		"publish:shutdown_requested",
		"actor:ProcessRegistryActor/global/UpdateTaints",
		"method:app-1/pause_task",
		"actor:TaskActor/t/PauseTask",
		"publish:shutdown_completed",
		"actor:ProcessRegistryActor/global/ArchiveShutdownWorker",
		"actor:ProcessRegistryActor/global/GetAutoResumeBlocked",
		"actor:TaskActor/t/GetTask",
		"actor:TaskActor/t/ResumeTask",
	}
	gotOrder := log.snapshot()
	if len(gotOrder) != len(wantOrder) {
		t.Fatalf("call chain = %v, want %v", gotOrder, wantOrder)
	}
	for i, want := range wantOrder {
		if gotOrder[i] != want {
			t.Fatalf("call[%d] = %q, want %q (full=%v)", i, gotOrder[i], want, gotOrder)
		}
	}

	calls := rec.recordedCalls()
	if len(calls) != 7 {
		t.Fatalf("recorded Dapr calls = %d, want 7: %+v", len(calls), calls)
	}
	if calls[0].kind != "actor" || calls[0].actorType != registry.ActorType || calls[0].actorID != registry.GlobalActorID || calls[0].method != "UpdateTaints" {
		t.Fatalf("call[0] route mismatch: %+v", calls[0])
	}
	var taintBody map[string]any
	if err := json.Unmarshal(calls[0].body, &taintBody); err != nil {
		t.Fatalf("decode UpdateTaints body: %v", err)
	}
	if taintBody["process_id"] != "p" || taintBody["mode"] != "add" || taintBody["allow_system_taint_mutation"] != true {
		t.Fatalf("UpdateTaints body mismatch: %v", taintBody)
	}
	if adds, ok := taintBody["add"].([]any); !ok || len(adds) != 1 || adds[0] != registry.TaintShuttingDown {
		t.Fatalf("UpdateTaints add mismatch: %v", taintBody["add"])
	}
	if calls[1].kind != "method" || calls[1].appID != "app-1" || calls[1].method != "pause_task" || calls[1].verb != http.MethodPost {
		t.Fatalf("call[1] worker route mismatch: %+v", calls[1])
	}
	var workerPauseBody map[string]any
	if err := json.Unmarshal(calls[1].body, &workerPauseBody); err != nil {
		t.Fatalf("decode worker pause body: %v", err)
	}
	if workerPauseBody["task_id"] != "t" || workerPauseBody["generation"] != float64(2) ||
		workerPauseBody["attempt"] != float64(1) || workerPauseBody["process_id"] != "p" {
		t.Fatalf("worker pause body mismatch: %v", workerPauseBody)
	}
	if calls[2].kind != "actor" || calls[2].actorType != task.ActorType || calls[2].actorID != "t" || calls[2].method != "PauseTask" {
		t.Fatalf("call[2] task route mismatch: %+v", calls[2])
	}
	var taskPauseBody map[string]any
	if err := json.Unmarshal(calls[2].body, &taskPauseBody); err != nil {
		t.Fatalf("decode task pause body: %v", err)
	}
	if taskPauseBody["task_id"] != "t" || taskPauseBody["source"] != "evacuation" || taskPauseBody["expected_process_id"] != "p" {
		t.Fatalf("task pause body mismatch: %v", taskPauseBody)
	}
	if calls[3].kind != "actor" || calls[3].actorType != registry.ActorType || calls[3].actorID != registry.GlobalActorID || calls[3].method != "ArchiveShutdownWorker" {
		t.Fatalf("call[3] archive route mismatch: %+v", calls[3])
	}
	if calls[4].kind != "actor" || calls[4].actorType != registry.ActorType || calls[4].actorID != registry.GlobalActorID || calls[4].method != "GetAutoResumeBlocked" {
		t.Fatalf("call[4] latch route mismatch: %+v", calls[4])
	}
	if calls[5].kind != "actor" || calls[5].actorType != task.ActorType || calls[5].actorID != "t" || calls[5].method != "GetTask" {
		t.Fatalf("call[5] GetTask route mismatch: %+v", calls[5])
	}
	if calls[6].kind != "actor" || calls[6].actorType != task.ActorType || calls[6].actorID != "t" || calls[6].method != "ResumeTask" {
		t.Fatalf("call[6] ResumeTask route mismatch: %+v", calls[6])
	}
	var resumeBody map[string]any
	if err := json.Unmarshal(calls[6].body, &resumeBody); err != nil {
		t.Fatalf("decode resume body: %v", err)
	}
	if resumeBody["task_id"] != "t" || resumeBody["source"] != "evacuation" || resumeBody["evacuation_process_id"] != "p" {
		t.Fatalf("resume body mismatch: %v", resumeBody)
	}
	if len(publisher.events) != 2 || publisher.events[0].Kind != registry.WorkerEventShutdownRequested || publisher.events[1].Kind != registry.WorkerEventShutdownCompleted {
		t.Fatalf("unexpected shutdown events: %+v", publisher.events)
	}
	if len(publisher.events[0].ActiveTasks) != 1 || publisher.events[0].ActiveTasks[0].TaskID != "t" {
		t.Fatalf("shutdown_requested snapshot missing active task: %+v", publisher.events[0])
	}
	if len(tracker.tracked) != 1 || tracker.tracked[0] != "t" {
		t.Fatalf("unexpected tracked tasks: %v", tracker.tracked)
	}
	var _ server.RegistryClient = reg
	var _ server.ShutdownRegistryClient = reg
	var _ server.TaskClient = tasks
	var _ server.WorkerInvoker = workers
	var _ server.TaskTracker = tracker
}

func TestStage16ContractSmoke_ClientHTTPRoundTrip(t *testing.T) {
	t.Parallel()
	var gotMethod, gotPath string
	var gotBody map[string]bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"blocked":true,"emergency_stop":false}`))
	}))
	t.Cleanup(ts.Close)

	c := client.New(ts.URL, "")
	resp, err := c.SetAutoResumeBlocked(context.Background(), true)
	if err != nil {
		t.Fatalf("SetAutoResumeBlocked: %v", err)
	}
	if !resp.Blocked {
		t.Fatalf("expected blocked response, got %+v", resp)
	}
	if gotMethod != http.MethodPut || gotPath != "/api/v1/system/auto-resume-blocked" {
		t.Fatalf("unexpected HTTP request: %s %s", gotMethod, gotPath)
	}
	if !gotBody["blocked"] {
		t.Fatalf("unexpected request body: %v", gotBody)
	}
}
