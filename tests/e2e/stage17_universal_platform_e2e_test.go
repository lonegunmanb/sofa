package e2e

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	sandbox "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/executor/container"
	"github.com/stretchr/testify/require"
)

func stage17Digest(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }

func stage17Spec(ns, id, command string) model.TaskSpec {
	payload, err := json.Marshal(container.ContainerTaskPayload{Image: "fixture.invalid/stage17:v1", Command: []string{command}, Mode: "oneshot"})
	if err != nil {
		panic(err)
	}
	return model.TaskSpec{TaskID: stage17ID(ns, id), Generation: 1, Executor: container.ExecutorName, TaskKind: "oneshot", Payload: payload,
		Owner: model.OwnerRef{Namespace: ns, Kind: "workload", ID: id}, Resources: model.ResourceRequest{MilliCPU: 100},
	}
}

func stage17ID(ns, name string) string {
	return model.TaskID(model.OwnerRef{Namespace: ns, Kind: "workload", ID: name}, 1)
}

func (r *stage17Rig) submit(spec model.TaskSpec) {
	r.t.Helper()
	req := task.SubmitTaskReq{Spec: spec, IssuedAt: stage17Now(), SubmitDeadline: stage17Now().Add(time.Minute)}
	rec := r.request(spec.Owner.Namespace, http.MethodPost, "/api/v1/tasks", req, http.StatusOK)
	result := stage17Decode[task.SubmitTaskResp](r.t, rec)
	require.True(r.t, result.Accepted, result.Reason)
	require.Equal(r.t, spec.TaskID, result.TaskID)
}

func (r *stage17Rig) deny(principal, method, path string, body any, code string) {
	r.t.Helper()
	rec := r.request(principal, method, path, body, http.StatusForbidden)
	require.Equal(r.t, code, stage17Decode[client.APIError](r.t, rec).Code)
}

func TestStage17UniversalPlatformE2E_SofaAgentLifecycle(t *testing.T) {
	const ns = "sofa"
	spec := stage17Spec(ns, "agent", "unused")
	id := spec.TaskID
	spec.Executor, spec.TaskKind, spec.Payload = stage17Agent, "agent", json.RawMessage(`{}`)
	spec.Run = &model.RunRef{RunID: "agent-run", Service: ns}
	completeInteract := make(chan struct{})
	checkpoint := make(chan stage17SavedCheckpoint, 1)
	plugin := &stage17Plugin{completeInteract: completeInteract, execute: func(ctx context.Context, a executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		return stage17AgentExecute(ctx, a, rt, checkpoint)
	}}
	r := newStage17Rig(t, 1, &stage17Engine{}, stage17RigOptions{plugin: plugin})
	schema := plugin.ExecutorSchemas()[0]
	schema.DisplayName = "Controller Agent Session"
	saved := stage17Decode[executor.ExecutorSchema](t, r.request(ns, http.MethodPut, "/api/v1/schemas/sofa/agent.session", schema, http.StatusOK))
	require.Equal(t, schema.DisplayName, saved.DisplayName)
	require.Len(t, saved.TaskKinds, 1)
	require.Equal(t, executor.TaskCapabilities{Checkpoint: true, Pause: true, Decision: true, LiveQuery: true}, saved.TaskKinds[0].Capabilities)
	r.request(ns, http.MethodPost, "/api/v1/runs", client.UpsertRunRequest{RunID: spec.Run.RunID, Namespace: ns, Service: ns,
		PlannedNodes: []client.PlannedNode{{TaskID: id}, {TaskID: "planned-followup", DependsOn: []string{id}}},
	}, http.StatusOK)
	r.submit(spec)
	r.step()
	r.awaitStatus(ns, id, model.TaskStatusRunning)
	r.assertAgentInteract(id, completeInteract)
	path := "/api/v1/tasks/" + id
	r.request(ns, http.MethodPost, path+"/pause", task.PauseTaskReq{ControlVersion: 1}, http.StatusOK)
	paused := r.awaitStatus(ns, id, model.TaskStatusPaused)
	require.Equal(t, uint64(1), paused.CheckpointSeq)
	require.Equal(t, stage17Digest("checkpoint"), paused.CheckpointDigest)
	require.NotEmpty(t, paused.CheckpointBlobKey)
	checkpoint <- stage17SavedCheckpoint{key: paused.CheckpointBlobKey, store: r.store}
	r.request(ns, http.MethodPost, path+"/resume", task.ResumeTaskReq{ControlVersion: 2}, http.StatusOK)
	r.step()
	resumed := r.awaitTask(ns, id, func(v task.GetTaskResp) bool {
		return v.Status == model.TaskStatusWaitingHuman || v.Status.IsTerminal()
	})
	require.Equal(t, model.TaskStatusWaitingHuman, resumed.Status, "resume must restore the checkpoint: %+v", resumed.Terminal)
	const decision = "agent-approval"
	r.request(ns, http.MethodPost, "/api/v1/decisions", client.CreateDecisionRequest{ID: decision, TaskID: id, Prompt: "Approve verification?"}, http.StatusOK)
	answer := client.AnswerDecisionRequest{Answer: json.RawMessage(`{"approved":true}`)}
	r.request(ns, http.MethodPost, "/api/v1/decisions/"+decision+"/answer", answer, http.StatusOK)
	r.awaitStatus(ns, id, model.TaskStatusDecisionAnswered)
	r.request(ns, http.MethodPost, path+"/resume", task.ResumeTaskReq{ControlVersion: 3, DecisionID: decision}, http.StatusOK)
	r.step()
	done := r.awaitStatus(ns, id, model.TaskStatusSucceeded)
	r.assertAgentResult(spec, done)
	t.Run("TerminalRunIdentity", assertStage17TerminalRunIdentity)
}

func stage17AgentExecute(ctx context.Context, a executor.AssignedTask, rt executor.Runtime, checkpoint <-chan stage17SavedCheckpoint) (executor.Outcome, error) {
	switch a.Attempt {
	case 1:
		if err := stage17EmitStage(ctx, rt, "plan"); err != nil {
			return executor.Outcome{}, err
		}
		select {
		case <-ctx.Done():
			return executor.Outcome{}, ctx.Err()
		case <-rt.PauseRequested():
		}
		_, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{Seq: 1, Data: []byte("checkpoint"), OutcomeDigest: stage17Digest("checkpoint")})
		return executor.Outcome{}, err
	case 2:
		select {
		case saved := <-checkpoint:
			if err := saved.restore(ctx, a); err != nil {
				return executor.Outcome{}, err
			}
		case <-ctx.Done():
			return executor.Outcome{}, ctx.Err()
		}
		if err := stage17EmitStage(ctx, rt, "work"); err != nil {
			return executor.Outcome{}, err
		}
		return executor.Outcome{Status: model.TaskStatusWaitingHuman}, nil
	case 3:
		if string(a.DecisionAnswer) != `{"approved":true}` {
			return executor.Outcome{}, fmt.Errorf("resume did not carry decision: %s", a.DecisionAnswer)
		}
		return stage17AgentFinish(ctx, rt)
	default:
		return executor.Outcome{}, fmt.Errorf("unexpected agent attempt %d", a.Attempt)
	}
}

type stage17SavedCheckpoint struct {
	key   string
	store *blob.LocalStore
}

func (c stage17SavedCheckpoint) restore(ctx context.Context, a executor.AssignedTask) error {
	const want = "checkpoint"
	digest := stage17Digest(want)
	if a.CheckpointBlobKey == "" || a.CheckpointBlobKey != c.key || a.CheckpointSeq != 1 || a.CheckpointDigest != digest {
		return fmt.Errorf("resume checkpoint = (%q, %d, %q), want (%q, 1, %q)", a.CheckpointBlobKey, a.CheckpointSeq, a.CheckpointDigest, c.key, digest)
	}
	// The executor's scoped artifact API does not expose checkpoint objects.
	body, meta, err := c.store.Get(ctx, a.CheckpointBlobKey, digest)
	if err != nil {
		return fmt.Errorf("open resumed checkpoint: %w", err)
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		return fmt.Errorf("read resumed checkpoint: %w", err)
	}
	if string(data) != want || meta.SHA256 != digest || stage17Digest(string(data)) != digest {
		return fmt.Errorf("resumed checkpoint body or digest differs from the saved state")
	}
	return nil
}

func stage17AgentFinish(ctx context.Context, rt executor.Runtime) (executor.Outcome, error) {
	// Stage snapshots are per attempt. The resumed plugin reports its restored timeline.
	for _, stage := range []string{"plan", "work", "verify"} {
		if err := stage17EmitStage(ctx, rt, stage); err != nil {
			return executor.Outcome{}, err
		}
	}
	digest := stage17Digest("verified result")
	meta, err := rt.Artifacts().Put(ctx, "ns/sofa/agent/result.txt", strings.NewReader("verified result"), digest)
	if err != nil {
		return executor.Outcome{}, err
	}
	return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: digest, ArtifactRefs: []model.ArtifactRef{{Name: "result.txt", BlobKey: meta.Key, Digest: meta.SHA256, SizeBytes: meta.SizeBytes}}}, nil
}

func stage17EmitStage(ctx context.Context, rt executor.Runtime, stage string) error {
	data, err := json.Marshal(client.TaskStageEvent{StageID: stage, Status: client.StageStatusSucceeded, FinishedAt: stage17Now()})
	if err != nil {
		return err
	}
	return rt.Events().Emit(ctx, executor.Event{Type: client.TaskEventStage, Payload: data, CreatedAt: stage17Now()})
}

func (r *stage17Rig) assertAgentInteract(id string, complete chan<- struct{}) {
	r.t.Helper()
	public := httptest.NewServer(r.srv.PublicHandler())
	defer public.Close()
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	body := strings.NewReader(`{"channel":"work","method":"ask","payload":{"question":"status?"}}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, public.URL+"/api/v1/tasks/"+id+"/interact", body)
	require.NoError(r.t, err)
	req.Header.Set("Authorization", "Bearer "+stage17Token("sofa"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := public.Client().Do(req)
	require.NoError(r.t, err, "Interact must flush SSE before plugin completion")
	defer func() { _ = resp.Body.Close() }()
	require.Equal(r.t, http.StatusOK, resp.StatusCode)
	require.Contains(r.t, resp.Header.Get("Content-Type"), "text/event-stream")
	scan := bufio.NewScanner(resp.Body)
	delta := r.readAgentInteractFrame(scan)
	require.Equal(r.t, "delta", delta.EventType)
	require.False(r.t, delta.Terminal)
	require.JSONEq(r.t, `{"text":"agent reply"}`, string(delta.PayloadJSON))
	require.NotEmpty(r.t, delta.InteractionID)
	// A buffering hop would block above: the plugin cannot complete until
	// the client has received and validated the delta on the public wire.
	close(complete)
	terminal := r.readAgentInteractFrame(scan)
	require.Equal(r.t, "completed", terminal.EventType)
	require.True(r.t, terminal.Terminal)
	require.Equal(r.t, delta.InteractionID, terminal.InteractionID)
	_, _, _, err = stage17SSE(scan)
	require.ErrorIs(r.t, err, io.EOF)
}

func (r *stage17Rig) readAgentInteractFrame(scan *bufio.Scanner) executor.InteractEvent {
	r.t.Helper()
	kind, _, data, err := stage17SSE(scan)
	require.NoError(r.t, err)
	require.Equal(r.t, "interact", kind)
	var frame executor.InteractEvent
	require.NoError(r.t, json.Unmarshal([]byte(data), &frame))
	return frame
}

func (r *stage17Rig) assertAgentResult(spec model.TaskSpec, done task.GetTaskResp) {
	r.t.Helper()
	require.NotNil(r.t, done.Terminal)
	require.Len(r.t, done.Terminal.ArtifactRefs, 1)
	output := done.Terminal.ArtifactRefs[0]
	require.True(r.t, strings.HasPrefix(output.BlobKey, "ns/sofa/"), output.BlobKey)
	stream, meta, err := r.store.Get(r.ctx, output.BlobKey, stage17Digest("verified result"))
	require.NoError(r.t, err)
	defer func() { _ = stream.Close() }()
	data, err := io.ReadAll(stream)
	require.NoError(r.t, err)
	require.Equal(r.t, "verified result", string(data))
	require.Equal(r.t, meta.SHA256, output.Digest)
	topo := stage17Decode[client.RunTopologyResponse](r.t, r.request("sofa", http.MethodGet, "/api/v1/runs/agent-run/topology", nil, http.StatusOK))
	require.Len(r.t, topo.Nodes, 2)
	nodes := make(map[string]client.TopologyNode)
	for _, node := range topo.Nodes {
		nodes[node.TaskID] = node
	}
	require.True(r.t, nodes["planned-followup"].Planned)
	live := nodes[done.Spec.TaskID]
	require.False(r.t, live.Planned)
	require.Equal(r.t, string(model.TaskStatusSucceeded), live.Status)
	require.Equal(r.t, "sofa/agent.session", live.SchemaRef)
	var snapshot client.TaskStageSnapshot
	require.NoError(r.t, json.Unmarshal(live.StageSnapshot, &snapshot))
	require.Equal(r.t, done.Attempt, snapshot.Attempt)
	var ids []string
	for _, stage := range snapshot.Stages {
		ids = append(ids, stage.StageID)
		require.Equal(r.t, client.StageStatusSucceeded, stage.Status)
	}
	require.Equal(r.t, []string{"plan", "work", "verify"}, ids)
	r.assertTerminalEvent(spec, model.TaskStatusSucceeded)
}

func (r *stage17Rig) assertTerminalEvent(spec model.TaskSpec, status model.TaskStatus) {
	r.t.Helper()
	ns, run, id := spec.Owner.Namespace, spec.Run.RunID, spec.TaskID
	path := "/api/v1/events?types=task.terminal&task_id=" + id
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		page := stage17Decode[client.EventPage](r.t, r.request(ns, http.MethodGet, path, nil, http.StatusOK))
		if len(page.Events) != 0 {
			require.Len(r.t, page.Events, 1)
			event := page.Events[0]
			require.Equal(r.t, ns, event.Namespace)
			require.Equal(r.t, id, event.TaskID)
			require.Equal(r.t, spec.Owner.ID, event.OwnerID)
			require.Equal(r.t, run, event.RunID)
			require.NotEqual(r.t, event.OwnerID, event.RunID, "terminal event must keep owner and run IDs distinct")
			pending, err := stage17TerminalRunPending(event, spec.Owner.ID, run)
			require.NoError(r.t, err)
			require.NotZero(r.t, event.Cursor)
			require.NotEmpty(r.t, event.EventID)
			var payload struct {
				Terminal task.TerminalReceipt `json:"terminal"`
			}
			require.NoError(r.t, json.Unmarshal(event.Payload, &payload))
			require.Equal(r.t, status, payload.Terminal.Status)
			r.t.Run("TerminalEventRunFilter", func(t *testing.T) {
				require.False(t, pending, "terminal event must carry the scenario run ID")
				scoped := stage17Decode[client.EventPage](t, r.requestFor(t, ns, http.MethodGet, path+"&run_id="+run, nil, http.StatusOK))
				require.Equal(t, []client.JournalEvent{event}, scoped.Events)
				ownerScoped := stage17Decode[client.EventPage](t, r.requestFor(t, ns, http.MethodGet, path+"&run_id="+spec.Owner.ID, nil, http.StatusOK))
				require.Empty(t, ownerScoped.Events, "owner ID must not alias the explicit run ID")
				unrelated := stage17Decode[client.EventPage](t, r.requestFor(t, ns, http.MethodGet, path+"&run_id=unrelated-run", nil, http.StatusOK))
				require.Empty(t, unrelated.Events)
			})
			return
		}
		select {
		case <-r.ctx.Done():
			r.t.Fatalf("missing task.terminal for %s", id)
		case <-ticker.C:
		}
	}
}

func stage17TerminalRunPending(event client.JournalEvent, owner, run string) (bool, error) {
	if owner == "" || event.OwnerID != owner {
		return false, fmt.Errorf("terminal owner = %q, want nonempty owner %q", event.OwnerID, owner)
	}
	switch event.RunID {
	case run:
		return false, nil
	case owner:
		return true, nil
	default:
		return false, fmt.Errorf("terminal run = %q, want %q", event.RunID, run)
	}
}

func assertStage17TerminalRunIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, owner, run string
		pending, invalid bool
	}{
		{"explicit RunRef", "agent", "agent-run", false, false},
		{"known fallback", "agent", "agent", true, false},
		{"blank owner and run", "", "", false, true},
		{"wrong owner with correct run", "other", "agent-run", false, true},
		{"wrong owner matching run", "other", "other", false, true},
		{"blank run", "agent", "", false, true},
		{"wrong run", "agent", "other", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending, err := stage17TerminalRunPending(client.JournalEvent{OwnerID: tc.owner, RunID: tc.run}, "agent", "agent-run")
			require.Equal(t, tc.pending, pending)
			if tc.invalid {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestStage17UniversalPlatformE2E_BatchJobAndCrossNSGrant(t *testing.T) {
	const input = "approved batch input"
	const key = "ns/sofa/export/input.txt"
	observed := make(chan string, 1)
	engine := &stage17Engine{exec: func(_ context.Context, command []string, spec sandbox.GenericContainerSpec) (int, error) {
		if command[0] != "batch-job" {
			return 1, fmt.Errorf("unexpected job command %v", command)
		}
		data, err := stage17ReadInput(spec, "input.txt")
		if err != nil {
			return 1, err
		}
		observed <- string(data)
		return 0, nil
	}}
	r := newStage17Rig(t, 1, engine, stage17RigOptions{plugin: &stage17Plugin{}})
	_, err := r.store.Put(r.ctx, key, strings.NewReader(input), stage17Digest(input))
	require.NoError(t, err)
	grantReq := client.CreateBlobGrantRequest{Key: key, TargetNamespace: "batch", SHA256: stage17Digest(input), TTL: time.Minute}
	grant := stage17Decode[client.CreateBlobGrantResponse](t, r.request("sofa", http.MethodPost, "/api/v1/blobs/grant", grantReq, http.StatusOK))
	require.Equal(t, "batch", grant.TargetNamespace)
	require.Equal(t, "ro", grant.Mode)
	require.NotEmpty(t, grant.GrantToken)
	read := client.PresignBlobRequest{Key: key, Method: http.MethodGet, SHA256: stage17Digest(input)}
	r.deny("batch", http.MethodPost, "/api/v1/blobs/presign", read, "FORBIDDEN_NAMESPACE")
	read.GrantToken = grant.GrantToken
	r.deny("nerv", http.MethodPost, "/api/v1/blobs/presign", read, "FORBIDDEN_BLOB_GRANT")
	read.Method = http.MethodPut
	r.deny("batch", http.MethodPost, "/api/v1/blobs/presign", read, "FORBIDDEN_BLOB_WRITE")
	spec := stage17Spec("batch", "granted-job", "batch-job")
	spec.Inputs = []model.ArtifactRef{{Name: "input.txt", BlobKey: key, Digest: stage17Digest(input), GrantToken: grant.GrantToken, SizeBytes: int64(len(input))}}
	r.submit(spec)
	r.step()
	result := r.awaitStatus("batch", spec.TaskID, model.TaskStatusSucceeded)
	require.NotNil(t, result.Terminal)
	require.Equal(t, stage17Digest(input), stage17Digest(stage17Receive(r, observed)))
	// The same grant must not authorize a worker pull with a different digest.
	spec.Owner.ID = "wrong-digest"
	spec.TaskID = stage17ID("batch", spec.Owner.ID)
	spec.Inputs[0].Digest = stage17Digest("different bytes")
	r.submit(spec)
	r.step()
	rejected := r.awaitStatus("batch", spec.TaskID, model.TaskStatusFailed)
	require.NotNil(t, rejected.Terminal)
	require.Contains(t, rejected.Terminal.ErrorMessage, "digest")
	require.Empty(t, observed, "bad input reached the workload")
	admin := stage17Decode[client.CatalogResponse](t, r.request("admin", http.MethodGet, "/api/v1/catalog", nil, http.StatusOK))
	require.Contains(t, stage17CatalogKeys(admin), "sofa/agent.session")
	batch := stage17Decode[client.CatalogResponse](t, r.request("batch", http.MethodGet, "/api/v1/catalog", nil, http.StatusOK))
	require.Contains(t, stage17CatalogKeys(batch), "nib/sandbox.container")
	require.NotContains(t, stage17CatalogKeys(batch), "sofa/agent.session")
}

func stage17CatalogKeys(c client.CatalogResponse) []string {
	keys := make([]string, 0, len(c.Schemas))
	for _, schema := range c.Schemas {
		keys = append(keys, schema.Service+"/"+schema.Executor)
	}
	return keys
}

func TestStage17UniversalPlatformE2E_ServiceReadinessAndHybridTopology(t *testing.T) {
	const ns = "batch"
	allowProbe, failProbe, finishMigration := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var probes atomic.Int32
	var reports atomic.Int32
	engine := &stage17Engine{exec: func(ctx context.Context, argv []string, _ sandbox.GenericContainerSpec) (int, error) {
		switch argv[0] {
		case "service":
			<-ctx.Done()
			return 0, ctx.Err()
		case "probe":
			if probes.Add(1) == 1 {
				return 0, stage17Wait(ctx, allowProbe)
			}
			return 1, stage17Wait(ctx, failProbe)
		case "migrate":
			return 2, stage17Wait(ctx, finishMigration)
		case "report":
			reports.Add(1)
			return 0, nil
		default:
			return 1, fmt.Errorf("unexpected command %v", argv)
		}
	}}
	service, migrate, report := stage17Spec(ns, "svc-db", "service"), stage17Spec(ns, "job-migrate", "migrate"), stage17Spec(ns, "job-report", "report")
	serviceID := service.TaskID
	notReadyEvaluated := make(chan struct{}, 1)
	var watchNotReady atomic.Bool
	r := newStage17Rig(t, 2, engine, stage17RigOptions{observeUpstream: func(req *depgate.EvaluateUpstreamReq) {
		for _, snap := range req.Snapshots {
			if req.Namespace == ns && snap.TaskID == serviceID && snap.Status == model.TaskStatusRunning && !snap.Ready && watchNotReady.Swap(false) {
				notReadyEvaluated <- struct{}{}
			}
		}
	}})
	service.TaskKind = "service"
	service.Payload = json.RawMessage(`{"image":"fixture.invalid/db:v1","command":["service"],"mode":"service","readiness_probe":{"command":["probe"],"interval_seconds":1,"failure_threshold":1}}`)
	migrate.DependsOn = []model.TaskDependency{{TaskID: service.TaskID, Condition: model.DepOnReady, OnUpstreamFail: model.UpstreamFailCancel}}
	report.DependsOn = []model.TaskDependency{{TaskID: migrate.TaskID, Condition: model.DepOnSucceeded, OnUpstreamFail: model.UpstreamFailFail}}
	report.ParentTaskIDs = []string{service.TaskID}
	run := client.UpsertRunRequest{RunID: "pipeline", Namespace: ns, Service: ns}
	batch := client.SubmitTasksRequest{Tasks: []model.TaskSpec{service, migrate, report}, Run: &run}
	result := stage17Decode[client.SubmitTasksResponse](t, r.request(ns, http.MethodPost, "/api/v1/tasks:batch", batch, http.StatusOK))
	require.Len(t, result.Tasks, 3)
	r.step()
	r.awaitStatus(ns, service.TaskID, model.TaskStatusRunning)
	for _, id := range []string{migrate.TaskID, report.TaskID} {
		down := r.getTask(ns, id)
		require.Equal(t, model.TaskStatusWaitingDeps, down.Status)
		require.Empty(t, down.LeaseID)
		require.Empty(t, down.PendingClaimKey)
	}
	require.False(t, r.getTask(ns, service.TaskID).Ready)
	close(allowProbe)
	r.awaitTask(ns, service.TaskID, func(v task.GetTaskResp) bool { return v.Ready })
	r.awaitStatus(ns, migrate.TaskID, model.TaskStatusQueued)
	r.step()
	started := r.awaitStatus(ns, migrate.TaskID, model.TaskStatusRunning)
	require.NotEmpty(t, started.LeaseID)
	upstream, marker := r.submitGateBarrier(ns)
	watchNotReady.Store(true)
	close(failProbe)
	stage17Receive(r, notReadyEvaluated)
	// The forwarder applies actions from NotReady before taking the barrier's
	// terminal notification. Its dependent proves that later turn ran.
	r.request(ns, http.MethodPost, "/api/v1/tasks/"+upstream+"/cancel", task.CancelTaskReq{ControlVersion: 1}, http.StatusOK)
	r.awaitStatus(ns, marker, model.TaskStatusQueued)
	r.awaitTask(ns, service.TaskID, func(v task.GetTaskResp) bool { return !v.Ready && v.Status == model.TaskStatusRunning })
	latched := r.getTask(ns, migrate.TaskID)
	require.Equal(t, model.TaskStatusRunning, latched.Status)
	require.Equal(t, started.LeaseID, latched.LeaseID)
	require.Equal(t, model.TaskStatusWaitingDeps, r.getTask(ns, report.TaskID).Status)
	close(finishMigration)
	r.awaitStatus(ns, migrate.TaskID, model.TaskStatusFailed)
	failed := r.awaitStatus(ns, report.TaskID, model.TaskStatusFailed)
	require.NotNil(t, failed.Terminal)
	require.Equal(t, model.TerminationReasonDependencyFailed, failed.Terminal.TerminationReason)
	require.Zero(t, reports.Load())
	r.assertPipelineEdges(run.RunID)
}

func (r *stage17Rig) submitGateBarrier(ns string) (string, string) {
	r.t.Helper()
	upstream := stage17Spec(ns, "gate-barrier-upstream", "unused")
	dependent := stage17Spec(ns, "gate-barrier-dependent", "unused")
	dependent.DependsOn = []model.TaskDependency{{TaskID: upstream.TaskID, Condition: model.DepOnCompleted}}
	batch := client.SubmitTasksRequest{Tasks: []model.TaskSpec{upstream, dependent}}
	r.request(ns, http.MethodPost, "/api/v1/tasks:batch", batch, http.StatusOK)
	require.Equal(r.t, model.TaskStatusWaitingDeps, r.getTask(ns, dependent.TaskID).Status)
	return upstream.TaskID, dependent.TaskID
}

func stage17Wait(ctx context.Context, ch <-chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ch:
		return nil
	}
}

func (r *stage17Rig) assertPipelineEdges(id string) {
	r.t.Helper()
	topo := stage17Decode[client.RunTopologyResponse](r.t, r.request("batch", http.MethodGet, "/api/v1/runs/"+id+"/topology", nil, http.StatusOK))
	require.Len(r.t, topo.Nodes, 3)
	require.ElementsMatch(r.t, []client.TopologyEdge{
		{From: stage17ID("batch", "svc-db"), To: stage17ID("batch", "job-migrate"), EdgeKind: client.TopologyEdgeScheduling, Condition: string(model.DepOnReady)},
		{From: stage17ID("batch", "job-migrate"), To: stage17ID("batch", "job-report"), EdgeKind: client.TopologyEdgeScheduling, Condition: string(model.DepOnSucceeded)},
		{From: stage17ID("batch", "svc-db"), To: stage17ID("batch", "job-report"), EdgeKind: client.TopologyEdgeLogical},
	}, topo.Edges)
}

func TestStage17UniversalPlatformE2E_NervNonReplayableIsolationAndWebUI(t *testing.T) {
	var starts atomic.Int32
	entered := make(chan struct{}, 1)
	engine := &stage17Engine{exec: func(ctx context.Context, argv []string, _ sandbox.GenericContainerSpec) (int, error) {
		if argv[0] == "irreversible" {
			starts.Add(1)
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		<-ctx.Done()
		return 0, ctx.Err()
	}}
	r := newStage17Rig(t, 1, engine, stage17RigOptions{})
	atomicAction := stage17Spec("nerv", "nerv-action", "irreversible")
	noReplay := false
	atomicAction.RequeueOnWorkerLoss = &noReplay
	atomicAction.Run = &model.RunRef{RunID: "nerv-run", Service: "nerv"}
	r.submit(atomicAction)
	r.step()
	stage17Receive(r, entered)
	running := r.awaitStatus("nerv", atomicAction.TaskID, model.TaskStatusRunning)
	old := stage17Decode[client.EventPage](t, r.request("nerv", http.MethodGet, "/api/v1/events", nil, http.StatusOK))
	require.NotEmpty(t, old.Events)
	oldCursor := old.Events[0].Cursor
	r.submit(stage17Spec("nerv", "nerv-pending", "hold"))
	r.assertWorkerProjection()
	r.request("nerv", http.MethodPost, "/api/v1/tasks/"+stage17ID("nerv", "nerv-pending")+"/cancel", task.CancelTaskReq{ControlVersion: 1}, http.StatusOK)
	r.assertStage17WorkerLoss(atomicAction.TaskID, running.Attempt)
	require.Equal(t, int32(1), starts.Load())
	r.assertTerminalEvent(atomicAction, model.TaskStatusFailed)
	r.assertTenantREST(atomicAction)
	httpServer := httptest.NewServer(r.srv.PublicHandler()) // local wire only, for WebSocket upgrade and SSE follow
	defer httpServer.Close()
	r.assertTenantWebSocket(httpServer.URL)
	r.assertJournalGap(httpServer, oldCursor)
	r.assertSPA()
}

func (r *stage17Rig) assertStage17WorkerLoss(actionID string, attempt uint64) {
	r.t.Helper()
	r.clock.Store(int64(2 * time.Minute))
	r.registry.ReminderCall(registry.DefaultReminderName, nil, "", "")
	final := r.getTask("nerv", actionID)
	require.Equal(r.t, model.TaskStatusFailed, final.Status)
	require.NotNil(r.t, final.Terminal)
	require.Equal(r.t, model.TerminationReasonWorkerLost, final.Terminal.TerminationReason)
	require.Empty(r.t, final.LeaseID)
	require.Equal(r.t, attempt, final.Attempt)
	workers, err := r.registry.ListProcesses(r.ctx, &registry.ListProcessesReq{})
	require.NoError(r.t, err)
	require.Len(r.t, workers.Processes, 1)
	require.Equal(r.t, stage17Process, workers.Processes[0].ProcessID)
	require.Equal(r.t, registry.StatusDead, workers.Processes[0].Status)

	const app, process = "stage17-replacement-worker", "stage17-replacement-process"
	var sentinelRuns, otherRuns atomic.Int32
	replacement := &stage17Engine{exec: func(_ context.Context, argv []string, _ sandbox.GenericContainerSpec) (int, error) {
		if argv[0] != "sentinel" {
			otherRuns.Add(1)
			return 1, fmt.Errorf("unexpected replacement command %v", argv)
		}
		sentinelRuns.Add(1)
		return 0, nil
	}}
	r.addWorker(app, process, 2, replacement, nil)
	sentinel := stage17Spec("nerv", "worker-recovery-sentinel", "sentinel")
	r.submit(sentinel)
	r.step()
	r.awaitStatus("nerv", sentinel.TaskID, model.TaskStatusSucceeded)
	// Step again after any retry is due. The replacement has a spare slot
	// even if the sentinel lease release is still in flight.
	r.clock.Add(int64(time.Second))
	r.step()
	require.Equal(r.t, []stage17Start{
		{taskID: actionID, app: stage17App, process: stage17Process},
		{taskID: sentinel.TaskID, app: app, process: process},
	}, r.invoker.startCalls())
	require.EqualValues(r.t, 1, sentinelRuns.Load())
	require.Zero(r.t, otherRuns.Load())
	after := r.getTask("nerv", actionID)
	require.Equal(r.t, final.Status, after.Status)
	require.Equal(r.t, final.Attempt, after.Attempt)
}

func (r *stage17Rig) assertWorkerProjection() {
	r.t.Helper()
	admin := stage17Decode[client.WorkersResponse](r.t, r.request("admin", http.MethodGet, "/api/v1/workers", nil, http.StatusOK))
	batch := stage17Decode[client.WorkersResponse](r.t, r.request("batch", http.MethodGet, "/api/v1/workers", nil, http.StatusOK))
	nerv := stage17Decode[client.WorkersResponse](r.t, r.request("nerv", http.MethodGet, "/api/v1/workers", nil, http.StatusOK))
	require.Len(r.t, admin.Workers, 1)
	require.Len(r.t, batch.Workers, 1)
	require.Len(r.t, nerv.Workers, 1)
	require.Len(r.t, admin.Workers[0].ActiveLeases, 1)
	require.Equal(r.t, "nerv", admin.Workers[0].ActiveLeases[0].OwnerNamespace)
	require.Equal(r.t, admin.Workers[0].ActiveLeases, nerv.Workers[0].ActiveLeases)
	require.Empty(r.t, batch.Workers[0].ActiveLeases)
	require.NotEmpty(r.t, admin.PendingClaims)
	require.Equal(r.t, admin.PendingClaims, nerv.PendingClaims)
	require.Empty(r.t, batch.PendingClaims)
	require.EqualValues(r.t, 100, admin.Workers[0].UsedMilliCPU)
	require.Equal(r.t, admin.Workers[0].UsedMilliCPU, batch.Workers[0].UsedMilliCPU)
	require.Positive(r.t, admin.PendingQueueDepth)
	require.Equal(r.t, admin.PendingQueueDepth, batch.PendingQueueDepth)
}

func (r *stage17Rig) assertTenantREST(action model.TaskSpec) {
	r.t.Helper()
	batch := stage17Spec("batch", "batch-visible", "hold")
	batch.Run = &model.RunRef{RunID: "batch-run", Service: "batch"}
	r.submit(batch)
	runs := stage17Decode[client.ListRunsResponse](r.t, r.request("batch", http.MethodGet, "/api/v1/runs", nil, http.StatusOK))
	require.Len(r.t, runs.Runs, 1)
	require.Equal(r.t, "batch-run", runs.Runs[0].RunID)
	require.True(r.t, r.getTask("batch", batch.TaskID).Found)
	for _, path := range []string{"/api/v1/runs/nerv-run", "/api/v1/runs/nerv-run/topology", "/api/v1/tasks/" + action.TaskID} {
		r.deny("batch", http.MethodGet, path, nil, "FORBIDDEN_NAMESPACE")
	}
	for _, spec := range []model.TaskSpec{action, batch} {
		req := client.CreateDecisionRequest{ID: "decision-" + spec.Owner.Namespace, OwnerRef: spec.Owner, Prompt: "Approve?"}
		r.request(spec.Owner.Namespace, http.MethodPost, "/api/v1/decisions", req, http.StatusOK)
	}
	items := stage17Decode[client.ListDecisionsResponse](r.t, r.request("batch", http.MethodGet, "/api/v1/decisions", nil, http.StatusOK))
	require.Len(r.t, items.Decisions, 1)
	require.Equal(r.t, "decision-batch", items.Decisions[0].ID)
	r.deny("batch", http.MethodPost, "/api/v1/decisions/decision-nerv/answer", client.AnswerDecisionRequest{Answer: json.RawMessage(`true`)}, "FORBIDDEN_NAMESPACE")
	r.deny("batch", http.MethodGet, "/api/v1/events?namespace=nerv", nil, "FORBIDDEN_NAMESPACE")
	for _, mutation := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/v1/tasks", task.SubmitTaskReq{Spec: batch}},
		{http.MethodPut, "/api/v1/workers/" + stage17Process + "/taints", client.UpdateWorkerTaintsRequest{Taints: []string{"fixture:test"}}},
		{http.MethodPut, "/api/v1/schemas/batch/job", map[string]string{"executor": "job"}},
		{http.MethodPost, "/api/v1/tasks/" + batch.TaskID + "/interact", map[string]string{"method": "ask"}},
	} {
		r.deny("reader", mutation.method, mutation.path, mutation.body, "FORBIDDEN_ROLE")
	}
}

func (r *stage17Rig) assertTenantWebSocket(base string) {
	r.t.Helper()
	open := func(ns string) *websocket.Conn {
		opts := &websocket.DialOptions{Subprotocols: []string{"nib.v1", "nib.bearer." + base64.RawURLEncoding.EncodeToString([]byte(stage17Token(ns)))}}
		conn, _, err := websocket.Dial(r.ctx, "ws"+strings.TrimPrefix(base, "http")+"/api/v1/ws", opts)
		require.NoError(r.t, err)
		require.Equal(r.t, "nib.v1", conn.Subprotocol())
		return conn
	}
	all, batch := open("admin"), open("batch")
	defer func() { _ = all.CloseNow() }()
	defer func() { _ = batch.CloseNow() }()
	r.submit(stage17Spec("nerv", "ws-hidden", "hold"))
	r.submit(stage17Spec("batch", "ws-visible", "hold"))
	readSubmission := func(conn *websocket.Conn) (string, string) {
		for {
			_, data, err := conn.Read(r.ctx)
			require.NoError(r.t, err)
			var event client.WSEvent
			require.NoError(r.t, json.Unmarshal(data, &event))
			if event.Type != "task_submitted" {
				continue
			}
			var payload struct {
				TaskID string `json:"task_id"`
			}
			require.NoError(r.t, json.Unmarshal(event.Payload, &payload))
			return event.Namespace, payload.TaskID
		}
	}
	ns, id := readSubmission(all)
	require.Equal(r.t, "nerv/"+stage17ID("nerv", "ws-hidden"), ns+"/"+id)
	ns, id = readSubmission(all)
	require.Equal(r.t, "batch/"+stage17ID("batch", "ws-visible"), ns+"/"+id)
	ns, id = readSubmission(batch)
	require.Equal(r.t, "batch/"+stage17ID("batch", "ws-visible"), ns+"/"+id)
}

func (r *stage17Rig) assertJournalGap(s *httptest.Server, old uint64) {
	r.t.Helper()
	for n := range 10 {
		ns := "nerv"
		if n%2 == 1 {
			ns = "batch"
		}
		r.submit(stage17Spec(ns, fmt.Sprintf("journal-%d", n), "hold"))
	}
	cursor := strconv.FormatUint(old, 10)
	page := stage17Decode[client.EventPage](r.t, r.request("batch", http.MethodGet, "/api/v1/events?after_cursor="+cursor, nil, http.StatusOK))
	require.True(r.t, page.Gap)
	require.Greater(r.t, page.EarliestCursor, old+1)
	require.NotEmpty(r.t, page.Events)
	req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, s.URL+"/api/v1/events?follow=true", nil)
	require.NoError(r.t, err)
	req.Header.Set("Authorization", "Bearer "+stage17Token("batch"))
	req.Header.Set("Last-Event-ID", cursor)
	res, err := s.Client().Do(req)
	require.NoError(r.t, err)
	defer func() { _ = res.Body.Close() }()
	require.Equal(r.t, http.StatusOK, res.StatusCode)
	require.Contains(r.t, res.Header.Get("Content-Type"), "text/event-stream")
	scan := bufio.NewScanner(res.Body)
	kind, _, raw, err := stage17SSE(scan)
	require.NoError(r.t, err)
	require.Equal(r.t, "gap", kind)
	var gap client.EventGap
	require.NoError(r.t, json.Unmarshal([]byte(raw), &gap))
	require.Equal(r.t, client.EventGap{EarliestCursor: page.EarliestCursor, RequestedAfterCursor: old}, gap)
	for _, want := range page.Events {
		require.Equal(r.t, "batch", want.Namespace)
		kind, id, raw, err := stage17SSE(scan)
		require.NoError(r.t, err)
		require.Equal(r.t, want.Type, kind)
		require.Equal(r.t, strconv.FormatUint(want.Cursor, 10), id)
		var event client.JournalEvent
		require.NoError(r.t, json.Unmarshal([]byte(raw), &event))
		require.Equal(r.t, want, event)
	}
	r.submit(stage17Spec("nerv", "journal-live-hidden", "hold"))
	visible := stage17Spec("batch", "journal-live-visible", "hold")
	r.submit(visible)
	kind, id, raw, err := stage17SSE(scan)
	require.NoError(r.t, err)
	require.Equal(r.t, "task.status_changed", kind)
	var live client.JournalEvent
	require.NoError(r.t, json.Unmarshal([]byte(raw), &live))
	require.Equal(r.t, "batch", live.Namespace)
	require.Equal(r.t, visible.TaskID, live.TaskID)
	require.Equal(r.t, strconv.FormatUint(live.Cursor, 10), id)
	stored := stage17Decode[client.EventPage](r.t, r.request("batch", http.MethodGet,
		"/api/v1/events?types=task.status_changed&task_id="+visible.TaskID, nil, http.StatusOK))
	require.Len(r.t, stored.Events, 1)
	require.Equal(r.t, stored.Events[0], live)
}

func (r *stage17Rig) assertSPA() {
	r.t.Helper()
	for _, path := range []string{"/", "/runs/r1"} {
		rec := r.request("", http.MethodGet, path, nil, http.StatusOK)
		require.Equal(r.t, stage17HTML, rec.Body.String())
		require.Contains(r.t, rec.Header().Get("Content-Type"), "text/html")
		require.Contains(r.t, rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'")
		require.Equal(r.t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	}
	rec := r.request("batch", http.MethodGet, "/api/v1/unknown", nil, http.StatusNotFound)
	require.Contains(r.t, rec.Header().Get("Content-Type"), "application/json")
	require.NotEmpty(r.t, stage17Decode[client.APIError](r.t, rec).Code)
	for _, path := range []string{"/actors/stage17", "/dapr/stage17"} {
		r.request("", http.MethodGet, path, nil, http.StatusNotFound)
	}
}
