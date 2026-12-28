package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	isoHome       = "tenant-a"
	isoOther      = "tenant-b"
	isoWorkerID   = "worker-291b"
	isoWorkerPath = "/api/v1/workers"
	isoTaskID     = "task-291b"
	isoEventsPath = "/api/v1/tasks/" + isoTaskID + "/events?generation=7"
	isoMarker     = "end-of-test-frames"
)

func TestSlice291bAdversarial(t *testing.T) {
	// Probe 1: taint mutation covers both methods; WebSocket covers multiple publishers and teardown.
	// Probe 2: events from different namespaces share one task and generation bucket.
	// Probe 3: registry and task spies count calls; load expectations come from seeded data.
	// Probe 4: requests and live subscribers vary role and namespace on one server.
	// Probe 5: HTTP JSON, real WebSocket frames, and worker dispatch exercise production seams.
	t.Run("taint mutation", test291bTaints)
	t.Run("workers without principal", test291bWorkersWithoutPrincipal)
	t.Run("worker detail projection", test291bWorkersProjection)
	t.Run("worker unowned drain projection", test291bUnownedDrainProjection)
	t.Run("worker projection with nil principal", test291bProjectionWithoutPrincipal)
	t.Run("websocket routing", test291bWSRouting)
	t.Run("task event access", test291bEventAccess)
	t.Run("exact owner namespace boundary", test291bExactOwnerBoundary)
	t.Run("task event filtering before tail", test291bEventTail)
	t.Run("task event buffer normalization", test291bBufferNamespace)
	t.Run("worker assignment event namespace", test291bAssignmentNamespace)
}

func principal291b(id string, role AuthRole, ns string) AuthPrincipal {
	return AuthPrincipal{ID: id, Token: "fixture-291b-" + id, Role: role, Namespaces: []string{ns}}
}

func server291b(t *testing.T, cfg Config) *Server {
	t.Helper()
	cfg.DevMode = true
	s, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(s.Hub().Close)
	return s
}

func request291b(t *testing.T, h http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	r := httptest.NewRequest(method, path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func decode291b[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &value), "response: %s", rec.Body)
	return value
}

func requireError291b(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, rec.Code, "response: %s", rec.Body)
	require.Equal(t, code, decode291b[client.APIError](t, rec).Code)
}

type registry291b struct {
	RegistryClient
	snapshot *registry.ListProcessesResp
	lists    int
	updates  []registry.UpdateTaintsReq
}

func (r *registry291b) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	r.lists++
	return r.snapshot, nil
}

func (r *registry291b) UpdateTaints(_ context.Context, req *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
	r.updates = append(r.updates, *req)
	return &registry.UpdateTaintsResp{ProcessID: req.ProcessID, Updated: true}, nil
}

func test291bTaints(t *testing.T) {
	principals := []AuthPrincipal{
		principal291b("cluster-admin", RoleAdmin, "*"),
		principal291b("cluster-controller", RoleController, "*"),
		principal291b("cluster-readonly", RoleReadOnly, "*"),
		principal291b("tenant-admin", RoleAdmin, isoHome),
		principal291b("tenant-controller", RoleController, isoHome),
		principal291b("tenant-readonly", RoleReadOnly, isoHome),
	}
	reg := &registry291b{}
	s := server291b(t, Config{Registry: reg, AuthPrincipals: principals})
	path := isoWorkerPath + "/" + isoWorkerID + "/taints"
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		for i, p := range principals {
			t.Run(method+"/"+p.ID, func(t *testing.T) {
				before := len(reg.updates)
				rec := request291b(t, s.PublicHandler(), method, path, p.Token, client.UpdateWorkerTaintsRequest{Taints: []string{"maintenance"}})
				if i == 0 {
					require.Equal(t, http.StatusOK, rec.Code, "response: %s", rec.Body)
					require.Len(t, reg.updates, before+1)
					require.Equal(t, isoWorkerID, reg.updates[before].ProcessID)
					return
				}
				requireError291b(t, rec, http.StatusForbidden, "FORBIDDEN_ROLE")
				require.Len(t, reg.updates, before, "denied request must not mutate the registry")
			})
		}
	}
}

func test291bWorkersWithoutPrincipal(t *testing.T) {
	reg := &registry291b{snapshot: snapshot291b()}
	s := server291b(t, Config{Registry: reg})
	rec := request291b(t, http.HandlerFunc(s.handleListWorkers), http.MethodGet, isoWorkerPath, "", nil)
	requireError291b(t, rec, http.StatusUnauthorized, "UNAUTHORIZED")
	require.Zero(t, reg.lists, "unauthenticated calls must not read the registry")
}

func snapshot291b() *registry.ListProcessesResp {
	return &registry.ListProcessesResp{
		Processes: []registry.ProcessRecord{{ProcessID: isoWorkerID, Status: registry.StatusHealthy,
			ActiveSlots: 3, MaxConcurrency: 8, TotalMilliCPU: 4000, AllocatableMilliCPU: 3500,
			TotalMemoryBytes: 4096, AllocatableMemoryBytes: 3072, AllowHostSandbox: true,
			Attributes: map[string]string{"zone": "test"}, Devices: []sched.NodeDeviceGroup{{Type: "gpu", Model: "test-card"}},
			SupportedExecutors: []string{"nib.test"}, Taints: []string{"maintenance"}}},
		Leases: []registry.SlotLease{
			{ProcessID: isoWorkerID, LeaseKey: "lease-a", OwnerNamespace: isoHome, MilliCPU: 100, MemoryBytes: 120},
			{ProcessID: isoWorkerID, LeaseKey: "lease-b", OwnerNamespace: isoOther, MilliCPU: 230, MemoryBytes: 300},
			{ProcessID: isoWorkerID, LeaseKey: "lease-unowned", MilliCPU: 70, MemoryBytes: 60},
		},
		PendingQueue: []registry.PendingClaim{
			{LeaseKey: "claim-a", OwnerNamespace: isoHome},
			{LeaseKey: "claim-b", OwnerNamespace: isoOther},
			{LeaseKey: "claim-unowned"},
		},
		ActiveDrain: &registry.DrainReservation{TargetProcessID: isoWorkerID, LeaseKey: "claim-b", RunID: "private-run", OwnerNamespace: isoOther},
	}
}

func requireLoad291b(t *testing.T, got client.WorkersResponse) client.WorkerView {
	t.Helper()
	require.Len(t, got.Workers, 1)
	w := got.Workers[0]
	require.Equal(t, isoWorkerID, w.ProcessID)
	require.Equal(t, int64(400), w.UsedMilliCPU)
	require.Equal(t, uint64(480), w.UsedMemoryBytes)
	require.Equal(t, 3, w.ActiveSlots)
	require.Equal(t, 3, got.PendingQueueDepth)
	require.Equal(t, 8, w.MaxConcurrency)
	require.Equal(t, int64(4000), w.TotalMilliCPU)
	require.Equal(t, int64(3500), w.AllocatableMilliCPU)
	require.Equal(t, uint64(4096), w.TotalMemoryBytes)
	require.Equal(t, uint64(3072), w.AllocatableMemoryBytes)
	require.Equal(t, map[string]string{"zone": "test"}, w.Attributes)
	require.Equal(t, []sched.NodeDeviceGroup{{Type: "gpu", Model: "test-card"}}, w.Devices)
	require.True(t, w.AllowHostSandbox)
	require.Equal(t, []string{"nib.test"}, w.SupportedExecutors)
	require.Equal(t, []string{"maintenance"}, w.Taints)
	return w
}

func test291bWorkersProjection(t *testing.T) {
	cases := []struct {
		principal        AuthPrincipal
		keys, namespaces []string
		drain            bool
	}{
		{principal291b("all-admin", RoleAdmin, "*"), []string{"a", "b", "unowned"}, []string{isoHome, isoOther, ""}, true},
		{principal291b("all-readonly", RoleReadOnly, "*"), []string{"a", "b", "unowned"}, []string{isoHome, isoOther, ""}, true},
		{principal291b("own-admin", RoleAdmin, isoHome), []string{"a"}, []string{isoHome}, false},
		{principal291b("drain-owner", RoleController, isoOther), []string{"b"}, []string{isoOther}, true},
		{principal291b("no-details", RoleReadOnly, "tenant-c"), []string{}, []string{}, false},
	}
	var principals []AuthPrincipal
	for _, tc := range cases {
		principals = append(principals, tc.principal)
	}
	snapshot := snapshot291b()
	s := server291b(t, Config{Registry: &registry291b{snapshot: snapshot}, AuthPrincipals: principals})
	for _, tc := range cases {
		t.Run(tc.principal.ID, func(t *testing.T) {
			rec := request291b(t, s.PublicHandler(), http.MethodGet, isoWorkerPath, tc.principal.Token, nil)
			require.Equal(t, http.StatusOK, rec.Code, "response: %s", rec.Body)
			got := decode291b[client.WorkersResponse](t, rec)
			w := requireLoad291b(t, got)
			require.NotNil(t, w.ActiveLeases, "empty leases must be [] on the wire")
			require.NotNil(t, got.PendingClaims, "empty claims must be [] on the wire")
			require.Len(t, w.ActiveLeases, len(tc.keys))
			require.Len(t, got.PendingClaims, len(tc.keys))
			for i, key := range tc.keys {
				require.Equal(t, "lease-"+key, w.ActiveLeases[i].LeaseKey)
				require.Equal(t, "claim-"+key, got.PendingClaims[i].LeaseKey)
				require.Equal(t, tc.namespaces[i], w.ActiveLeases[i].OwnerNamespace)
				require.Equal(t, tc.namespaces[i], got.PendingClaims[i].OwnerNamespace)
			}
			if tc.drain {
				require.NotNil(t, w.ReservedForDrain)
				require.NotNil(t, got.ActiveDrain)
				require.Equal(t, "claim-b", w.ReservedForDrain.LeaseKey)
				require.Equal(t, "claim-b", got.ActiveDrain.LeaseKey)
				require.Equal(t, isoOther, w.ReservedForDrain.OwnerNamespace)
				require.Equal(t, isoOther, got.ActiveDrain.OwnerNamespace)
			} else {
				require.Nil(t, w.ReservedForDrain)
				require.Nil(t, got.ActiveDrain)
				require.NotContains(t, rec.Body.String(), "private-run")
			}
		})
	}
}

func test291bUnownedDrainProjection(t *testing.T) {
	const leaseKey, runID = "claim-unowned", "legacy-drain-run-291b"
	snapshot := snapshot291b()
	// Keep the same queue depth and make the unowned claim the queue head.
	snapshot.PendingQueue[0], snapshot.PendingQueue[2] = snapshot.PendingQueue[2], snapshot.PendingQueue[0]
	claim := &snapshot.PendingQueue[0]
	require.Equal(t, leaseKey, claim.LeaseKey)
	require.Empty(t, claim.OwnerNamespace)
	claim.RunID = runID
	snapshot.ActiveDrain = &registry.DrainReservation{
		TargetProcessID: isoWorkerID, LeaseKey: claim.LeaseKey, RunID: claim.RunID, OwnerNamespace: claim.OwnerNamespace,
	}

	wildcard := principal291b("drain-wildcard", RoleReadOnly, "*")
	principals := []AuthPrincipal{
		principal291b("drain-tenant-a", RoleReadOnly, isoHome),
		principal291b("drain-tenant-b", RoleReadOnly, isoOther),
		wildcard,
	}
	s := server291b(t, Config{Registry: &registry291b{snapshot: snapshot}, AuthPrincipals: principals})
	for _, p := range principals {
		t.Run(p.ID, func(t *testing.T) {
			rec := request291b(t, s.PublicHandler(), http.MethodGet, isoWorkerPath, p.Token, nil)
			require.Equal(t, http.StatusOK, rec.Code, "response: %s", rec.Body)
			got := decode291b[client.WorkersResponse](t, rec)
			w := requireLoad291b(t, got)
			if p.ID != wildcard.ID {
				require.Nil(t, w.ReservedForDrain)
				require.Nil(t, got.ActiveDrain)
				require.NotContains(t, rec.Body.String(), runID)
				return
			}
			require.NotNil(t, w.ReservedForDrain)
			require.NotNil(t, got.ActiveDrain)
			require.Equal(t, leaseKey, w.ReservedForDrain.LeaseKey)
			require.Equal(t, leaseKey, got.ActiveDrain.LeaseKey)
			require.Equal(t, runID, w.ReservedForDrain.RunID)
			require.Equal(t, runID, got.ActiveDrain.RunID)
			require.Equal(t, isoWorkerID, got.ActiveDrain.TargetProcessID)
			require.Empty(t, w.ReservedForDrain.OwnerNamespace)
			require.Empty(t, got.ActiveDrain.OwnerNamespace)
		})
	}
}

func test291bProjectionWithoutPrincipal(t *testing.T) {
	snapshot := snapshot291b()
	full := buildWorkersResponse(snapshot, false)
	require.Len(t, requireLoad291b(t, full).ActiveLeases, 3)
	require.Len(t, full.PendingClaims, 3)
	require.NotNil(t, full.ActiveDrain)
	got := buildWorkersResponseForPrincipal(snapshot, false, nil)
	w := requireLoad291b(t, got)
	require.Equal(t, []client.WorkerLeaseView{}, w.ActiveLeases)
	require.Equal(t, []client.WorkerPendingClaimView{}, got.PendingClaims)
	require.Nil(t, w.ReservedForDrain)
	require.Nil(t, got.ActiveDrain)
}

type taskLookup291b struct {
	TaskClient
	namespace string
	gets      []task.GetTaskReq
}

func (s *taskLookup291b) GetTask(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	s.gets = append(s.gets, *req)
	return &task.GetTaskResp{Found: true, Generation: 7, Spec: model.TaskSpec{Owner: model.OwnerRef{Namespace: s.namespace}}}, nil
}

func event291b(eventID, ns string) task.TaskEvent {
	return task.TaskEvent{EventID: eventID, Namespace: ns, AuthNamespace: ns, TaskID: isoTaskID, Generation: 7,
		Attempt: 1, LeaseID: "shared-lease", Type: "runtime.event", Payload: json.RawMessage(`{}`)}
}

func seedEvents291b(t *testing.T, s *Server, namespaces ...string) []string {
	t.Helper()
	ids := make([]string, 0, len(namespaces))
	for i, ns := range namespaces {
		id := "line-" + string(rune('a'+i))
		require.NoError(t, s.EmitTaskEvent(t.Context(), event291b(id, ns)))
		ids = append(ids, id)
	}
	all, found := s.ListTaskEvents(isoTaskID, 7, 0)
	require.Equal(t, len(ids) != 0, found)
	require.Equal(t, ids, eventIDs291b(all.Events), "the entire fixture must survive buffering")
	return ids
}

func eventIDs291b(events []task.TaskEvent) []string {
	ids := make([]string, 0, len(events))
	for _, ev := range events {
		ids = append(ids, ev.EventID)
	}
	return ids
}

func test291bEventAccess(t *testing.T) {
	for _, tc := range []struct {
		name, owner, query string
		events             []string
		unauthenticated    bool
	}{
		{name: "foreign owner overrides apparently local events", owner: isoOther, events: []string{isoHome}},
		{name: "foreign event without task client", events: []string{isoOther}},
		{name: "noncanonical event only without task client", events: []string{" \t" + isoHome + " \n"}, query: "&tail_lines=1"},
		{name: "mixed namespaces before tail cutoff", events: []string{isoOther, isoHome}, query: "&tail_lines=1"},
		{name: "blank event namespace without task client", events: []string{" \t", isoHome}, query: "&tail_lines=1"},
		{name: "noncanonical persisted owner with canonical events", owner: " \t" + isoHome + " \n", events: []string{isoHome, isoHome}, query: "&tail_lines=1"},
		{name: "no ownership evidence"},
		{name: "nil principal", events: []string{isoHome}, unauthenticated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := principal291b("events", RoleReadOnly, isoHome)
			cfg := Config{AuthPrincipals: []AuthPrincipal{p}}
			lookup := &taskLookup291b{namespace: tc.owner}
			if tc.owner != "" {
				cfg.Tasks = lookup
			}
			s := server291b(t, cfg)
			seedEvents291b(t, s, tc.events...)
			var rec *httptest.ResponseRecorder
			if tc.unauthenticated {
				router := chi.NewRouter() // Exercise the handler without auth middleware.
				router.Get("/api/v1/tasks/{task_id}/events", s.handleListTaskEvents)
				rec = request291b(t, router, http.MethodGet, isoEventsPath+tc.query, "", nil)
			} else {
				rec = request291b(t, s.PublicHandler(), http.MethodGet, isoEventsPath+tc.query, p.Token, nil)
			}
			if tc.unauthenticated {
				requireError291b(t, rec, http.StatusUnauthorized, "UNAUTHORIZED")
			} else {
				requireError291b(t, rec, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
			}
			if tc.owner != "" {
				require.Equal(t, []task.GetTaskReq{{TaskID: isoTaskID, Generation: 7}}, lookup.gets)
			}
		})
	}
}

func test291bExactOwnerBoundary(t *testing.T) {
	const padded = " \t" + isoHome + " \n"
	scoped := principal291b("boundary-scoped", RoleReadOnly, isoHome)
	global := principal291b("boundary-wildcard", RoleReadOnly, "*")
	s := server291b(t, Config{AuthPrincipals: []AuthPrincipal{scoped, global}})

	require.NoError(t, s.EmitTaskEvent(t.Context(), event291b("canonical", isoHome)))
	require.NoError(t, s.EmitTaskEvent(t.Context(), event291b("noncanonical", padded)))

	// Buffer-only scoped reads must fail closed across the untruncated history,
	// even when tail_lines would select only the newest row.
	scopedRec := request291b(t, s.PublicHandler(), http.MethodGet, isoEventsPath+"&tail_lines=1", scoped.Token, nil)
	requireError291b(t, scopedRec, http.StatusForbidden, "FORBIDDEN_NAMESPACE")

	globalRec := request291b(t, s.PublicHandler(), http.MethodGet, isoEventsPath, global.Token, nil)
	require.Equal(t, http.StatusOK, globalRec.Code, "response: %s", globalRec.Body)
	globalResp := decode291b[task.ListTaskEventsResp](t, globalRec)
	require.Len(t, globalResp.Events, 2)
	require.Equal(t, []string{isoHome, isoHome},
		[]string{globalResp.Events[0].Namespace, globalResp.Events[1].Namespace})
	require.Equal(t, []string{isoHome, padded},
		[]string{globalResp.Events[0].AuthNamespace, globalResp.Events[1].AuthNamespace})

	// A canonical-only history remains readable by the canonical scoped principal.
	canonical := server291b(t, Config{AuthPrincipals: []AuthPrincipal{scoped, global}})
	require.NoError(t, canonical.EmitTaskEvent(t.Context(), event291b("canonical-only", isoHome)))
	canonicalRec := request291b(t, canonical.PublicHandler(), http.MethodGet, isoEventsPath+"&tail_lines=1", scoped.Token, nil)
	require.Equal(t, http.StatusOK, canonicalRec.Code, "response: %s", canonicalRec.Body)
	canonicalResp := decode291b[task.ListTaskEventsResp](t, canonicalRec)
	require.Equal(t, []string{"canonical-only"}, eventIDs291b(canonicalResp.Events))
	require.Equal(t, isoHome, canonicalResp.Events[0].Namespace)

	// Worker transport retains exact provenance while the wire label stays normalized.
	transport := server291b(t, Config{AuthPrincipals: []AuthPrincipal{scoped, global}})
	raw, err := json.Marshal(task.TaskEvent{
		EventID: "transport", TaskID: isoTaskID, Generation: 7, Attempt: 1, LeaseID: "shared-lease",
		Namespace: isoHome, AuthNamespace: padded, Type: "runtime.event", Payload: json.RawMessage(`{}`),
	})
	require.NoError(t, err)
	require.NoError(t, transport.handleTaskLogsPubSub(t.Context(), raw))
	transportScoped := request291b(t, transport.PublicHandler(), http.MethodGet, isoEventsPath+"&tail_lines=1", scoped.Token, nil)
	requireError291b(t, transportScoped, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
	transportGlobal := request291b(t, transport.PublicHandler(), http.MethodGet, isoEventsPath+"&tail_lines=1", global.Token, nil)
	require.Equal(t, http.StatusOK, transportGlobal.Code, "response: %s", transportGlobal.Body)
	transportResp := decode291b[task.ListTaskEventsResp](t, transportGlobal)
	require.Equal(t, []string{"transport"}, eventIDs291b(transportResp.Events))
	require.Equal(t, isoHome, transportResp.Events[0].Namespace)
	require.Equal(t, padded, transportResp.Events[0].AuthNamespace)

	// An over-the-wire event without separate provenance is ambiguous and must
	// fail closed for scoped readers, even though its wire label is canonical.
	legacy := server291b(t, Config{AuthPrincipals: []AuthPrincipal{scoped, global}})
	legacyRaw := []byte(`{"event_id":"legacy-transport","task_id":"task-291b","generation":7,"attempt":1,"lease_id":"shared-lease","namespace":"tenant-a","type":"runtime.event","payload":{}}`)
	require.NoError(t, legacy.handleTaskLogsPubSub(t.Context(), legacyRaw))
	legacyScoped := request291b(t, legacy.PublicHandler(), http.MethodGet, isoEventsPath+"&tail_lines=1", scoped.Token, nil)
	requireError291b(t, legacyScoped, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
	legacyGlobal := request291b(t, legacy.PublicHandler(), http.MethodGet, isoEventsPath+"&tail_lines=1", global.Token, nil)
	require.Equal(t, http.StatusOK, legacyGlobal.Code, "response: %s", legacyGlobal.Body)
	legacyResp := decode291b[task.ListTaskEventsResp](t, legacyGlobal)
	require.Equal(t, []string{"legacy-transport"}, eventIDs291b(legacyResp.Events))
	require.Equal(t, isoHome, legacyResp.Events[0].Namespace)
	require.Empty(t, legacyResp.Events[0].AuthNamespace)
}

func test291bEventTail(t *testing.T) {
	for _, tc := range []struct {
		name              string
		lookup, truncated bool
		events            []string
		wantIndex         int
	}{
		{"buffer proves ownership", false, true, []string{isoHome, isoHome}, 1},
		{"foreign newest row must not erase local tail", true, true, []string{isoHome, isoHome, isoOther}, 1},
		{"foreign rows do not count toward truncation", true, false, []string{isoHome, isoOther}, 0},
		{"noncanonical rows do not count toward truncation", true, false, []string{isoHome, " \t" + isoHome + " \n"}, 0},
		{"legacy unlabelled row with authoritative owner", true, false, []string{"", isoOther}, 0},
		{"all rows filtered yields a non-nil slice", true, false, []string{isoOther}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := principal291b("local-events", RoleController, isoHome)
			wildcard := principal291b("global-events", RoleReadOnly, "*")
			cfg := Config{AuthPrincipals: []AuthPrincipal{p, wildcard}}
			lookup := &taskLookup291b{namespace: isoHome}
			if tc.lookup {
				cfg.Tasks = lookup
			}
			s := server291b(t, cfg)
			ids := seedEvents291b(t, s, tc.events...)
			path := isoEventsPath + "&tail_lines=1"
			global := request291b(t, s.PublicHandler(), http.MethodGet, path, wildcard.Token, nil)
			require.Equal(t, http.StatusOK, global.Code)
			require.Equal(t, ids[len(ids)-1:], eventIDs291b(decode291b[task.ListTaskEventsResp](t, global).Events))
			require.Empty(t, lookup.gets, "wildcard read retains the buffer-only path")
			rec := request291b(t, s.PublicHandler(), http.MethodGet, path, p.Token, nil)
			require.Equal(t, http.StatusOK, rec.Code, "response: %s", rec.Body)
			got := decode291b[task.ListTaskEventsResp](t, rec)
			require.Equal(t, tc.truncated, got.Truncated)
			require.NotNil(t, got.Events)
			if tc.wantIndex < 0 {
				require.Empty(t, got.Events)
			} else {
				require.Equal(t, []string{ids[tc.wantIndex]}, eventIDs291b(got.Events))
			}
			if tc.lookup {
				require.Equal(t, []task.GetTaskReq{{TaskID: isoTaskID, Generation: 7}}, lookup.gets)
			}
		})
	}
}

const (
	isoWSHome = 1 << iota
	isoWSOther
	isoWSReadAll
	isoWSAdminAll
	isoWSCluster     = isoWSHome | isoWSOther | isoWSReadAll | isoWSAdminAll
	isoWSWildcard    = isoWSReadAll | isoWSAdminAll
	isoWSMarkerTopic = "nib.test.sync"
)

type wsFrame291b struct {
	topic, key, namespace string
	audience              int
}

func test291bWSRouting(t *testing.T) {
	peers := []struct {
		principal AuthPrincipal
		audience  int
		topic     string
	}{
		{principal291b("ws-home", RoleReadOnly, isoHome), isoWSHome, ""},
		{principal291b("ws-other", RoleAdmin, isoOther), isoWSOther, ""},
		{principal291b("ws-read-all", RoleReadOnly, "*"), isoWSReadAll, ""},
		{principal291b("ws-admin-all", RoleAdmin, "*"), isoWSAdminAll, ""},
		{principal291b("ws-topic-only", RoleAdmin, "*"), isoWSAdminAll, isoWSMarkerTopic},
		{principal291b("ws-home-task-events", RoleReadOnly, isoHome), isoWSHome, TopicTaskEvents},
		{principal291b("ws-home-task-logs", RoleReadOnly, isoHome), isoWSHome, TopicTaskLogs},
	}
	var principals []AuthPrincipal
	for _, p := range peers {
		principals = append(principals, p.principal)
	}
	s := server291b(t, Config{AuthPrincipals: principals})
	ts := httptest.NewServer(s.PublicHandler())
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type dialResult struct {
		conn *websocket.Conn
		err  error
	}
	connections := make(map[string]dialResult)
	for _, p := range peers {
		query := ""
		if p.topic != "" {
			query = "?topics=" + isoWSMarkerTopic
			if p.topic != isoWSMarkerTopic {
				query += "," + p.topic
			}
		}
		headers := http.Header{"Authorization": {"Bearer " + p.principal.Token}}
		conn, resp, err := websocket.Dial(ctx, ts.URL+"/api/v1/ws"+query, &websocket.DialOptions{HTTPHeader: headers})
		if resp != nil && resp.Body != nil {
			require.NoError(t, resp.Body.Close())
		}
		if conn != nil {
			t.Cleanup(func() { _ = conn.CloseNow() })
		}
		connections[p.principal.ID] = dialResult{conn, err}
	}
	require.NoError(t, connections["ws-admin-all"].err, "wildcard handshake baseline")
	emitted := publishFrames291b(t, s)
	// Per-connection FIFO: after this matching frame no earlier fixture frame can arrive.
	for _, ns := range []string{isoHome, isoOther} {
		s.Hub().Publish(WSEvent{Topic: isoWSMarkerTopic, Type: isoMarker, Namespace: ns, Payload: json.RawMessage(`{}`)})
	}
	for _, p := range peers {
		t.Run(p.principal.ID, func(t *testing.T) {
			result := connections[p.principal.ID]
			var got []wsFrame291b
			if result.conn != nil {
				got = readFrames291b(t, ctx, result.conn)
			}
			require.NoError(t, result.err)
			require.NotNil(t, result.conn)
			want := make([]wsFrame291b, 0)
			for _, frame := range emitted {
				if frame.audience&p.audience != 0 && (p.topic == "" || p.topic == frame.topic) {
					want = append(want, wsFrame291b{topic: frame.topic, key: frame.key, namespace: frame.namespace})
				}
			}
			require.Equal(t, want, got)
		})
	}
}

func publishFrames291b(t *testing.T, s *Server) []wsFrame291b {
	t.Helper()
	const homeAudience = isoWSHome | isoWSWildcard
	const canonicalTopic = "nib.test.canonical"
	const paddedTopic = "nib.test.namespace"
	padded := " \t" + isoHome + " \n"
	d := Dispatcher{Hub: s.Hub()}
	d.publishDispatched(trackedTask{taskID: isoTaskID, generation: 7},
		&task.GetTaskResp{Spec: model.TaskSpec{Owner: model.OwnerRef{Namespace: padded}}},
		&registry.ClaimSlotResp{ProcessID: isoWorkerID, LeaseID: "assigned-lease"}, "assigned-claim", 1)
	d.publishDispatched(trackedTask{taskID: isoTaskID + "-canonical", generation: 7},
		&task.GetTaskResp{Spec: model.TaskSpec{Owner: model.OwnerRef{Namespace: isoHome}}},
		&registry.ClaimSlotResp{ProcessID: isoWorkerID, LeaseID: "assigned-lease-canonical"}, "assigned-claim-canonical", 1)
	s.publishTaskEvent(padded, "padded-lifecycle", map[string]any{"owner": padded})
	s.publishTaskEvent(isoHome, "canonical-lifecycle", map[string]any{"owner": isoHome})
	s.Hub().Publish(WSEvent{Topic: paddedTopic, Type: "padded-namespace", Namespace: padded, Payload: json.RawMessage(`{}`)})
	s.Hub().Publish(WSEvent{Topic: canonicalTopic, Type: "canonical-namespace", Namespace: isoHome, Payload: json.RawMessage(`{}`)})
	require.NoError(t, s.EmitTaskEvent(t.Context(), event291b("from-worker", padded)))
	require.NoError(t, s.EmitTaskEvent(t.Context(), event291b("from-worker-canonical", isoHome)))
	legacyRaw := []byte(`{"event_id":"legacy-worker","task_id":"task-291b","generation":7,"attempt":1,"lease_id":"shared-lease","namespace":"tenant-a","type":"legacy.event","payload":{}}`)
	require.NoError(t, s.handleTaskLogsPubSub(t.Context(), legacyRaw))
	frames := []wsFrame291b{
		{TopicTaskEvents, "task_dispatched", isoHome, isoWSWildcard},
		{TopicTaskEvents, "task_dispatched", isoHome, homeAudience},
		{TopicTaskEvents, "padded-lifecycle", isoHome, isoWSWildcard},
		{TopicTaskEvents, "canonical-lifecycle", isoHome, homeAudience},
		{paddedTopic, "padded-namespace", isoHome, isoWSWildcard},
		{canonicalTopic, "canonical-namespace", isoHome, homeAudience},
		{TopicTaskLogs, "runtime.event", isoHome, isoWSWildcard},
		{TopicTaskLogs, "runtime.event", isoHome, homeAudience},
		{TopicTaskLogs, "legacy.event", isoHome, isoWSWildcard},
	}
	for _, topic := range []string{TopicTaskEvents, TopicTaskLogs, registry.DefaultWorkerEventsTopic, "nib.future.events"} {
		for _, tc := range []struct{ suffix, ns string }{{"missing", ""}, {"blank", " \t"}} {
			key := topic + "-" + tc.suffix
			s.Hub().Publish(WSEvent{Topic: topic, Type: key, Namespace: tc.ns, Payload: json.RawMessage(`{}`)})
			frames = append(frames, wsFrame291b{topic, key, "", isoWSWildcard})
		}
	}
	return append(frames, publishLifecycle291b(t, s.Hub())...)
}

func publishLifecycle291b(t *testing.T, hub *WSHub) []wsFrame291b {
	t.Helper()
	var frames []wsFrame291b
	publish := func(ev registry.WorkerLifecycleEvent, audience int) {
		ev.ProcessID = isoWorkerID
		payload, err := json.Marshal(ev)
		require.NoError(t, err)
		require.NoError(t, hub.HandleWorkerLifecycle(registry.DefaultWorkerEventsTopic, payload))
		frames = append(frames, wsFrame291b{registry.DefaultWorkerEventsTopic, ev.EventID, "", audience})
	}
	for _, kind := range []string{registry.WorkerEventDrained, registry.WorkerEventTaintsCleared, registry.WorkerEventLivenessChanged} {
		publish(registry.WorkerLifecycleEvent{Kind: kind, EventID: kind}, isoWSCluster)
		// Each field on its own invalidates a whitelisted event.
		for _, ev := range []registry.WorkerLifecycleEvent{
			{EventID: "lease-id", LeaseID: "lease-123"},
			{EventID: "lease-key", LeaseKey: "claim-123"},
			{EventID: "run-id", RunID: "run-123"},
			{EventID: "node-addr", NodeAddr: "node-123"},
		} {
			ev.Kind = kind
			ev.EventID = kind + "-" + ev.EventID
			publish(ev, isoWSAdminAll)
		}
	}
	for _, kind := range []string{registry.WorkerEventTaskStarted, "unknown_worker_event"} {
		publish(registry.WorkerLifecycleEvent{Kind: kind, EventID: kind}, isoWSAdminAll)
	}
	return frames
}

func readFrames291b(t *testing.T, ctx context.Context, conn *websocket.Conn) []wsFrame291b {
	t.Helper()
	got := make([]wsFrame291b, 0)
	for {
		_, raw, err := conn.Read(ctx)
		require.NoError(t, err, "end marker was not received")
		var ev WSEvent
		require.NoError(t, json.Unmarshal(raw, &ev))
		if ev.Topic == isoWSMarkerTopic && ev.Type == isoMarker {
			return got
		}
		key := ev.Type
		if ev.Topic == registry.DefaultWorkerEventsTopic {
			var lifecycle registry.WorkerLifecycleEvent
			require.NoError(t, json.Unmarshal(ev.Payload, &lifecycle))
			if lifecycle.EventID != "" {
				key = lifecycle.EventID
			}
		}
		got = append(got, wsFrame291b{topic: ev.Topic, key: key, namespace: ev.Namespace})
	}
}

func test291bBufferNamespace(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"padded", " \t" + isoHome + " \n", isoHome},
		{"whitespace only", " \t\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buffer := task.NewTaskEventBuffer(2, 2)
			got, accepted := buffer.Append(event291b("buffered", tc.input), time.Unix(1, 0))
			require.True(t, accepted)
			gen, listed, truncated := buffer.List(isoTaskID, 7, 0)
			require.Equal(t, uint64(7), gen)
			require.Len(t, listed, 1)
			require.False(t, truncated)
			require.Equal(t, tc.want, got.Namespace)
			require.Equal(t, tc.want, listed[0].Namespace)
			require.Equal(t, tc.input, got.AuthNamespace)
			require.Equal(t, tc.input, listed[0].AuthNamespace)
		})
	}
	t.Run("raw namespace fallback preserves exact identity", func(t *testing.T) {
		const padded = " \t" + isoHome + " \n"
		buffer := task.NewTaskEventBuffer(2, 2)
		got, accepted := buffer.Append(task.TaskEvent{
			EventID: "fallback", TaskID: isoTaskID, Generation: 7, Type: "runtime.event", Namespace: padded,
		}, time.Unix(1, 0))
		require.True(t, accepted)
		require.Equal(t, padded, got.AuthNamespace)
		require.Equal(t, isoHome, got.Namespace)
	})
}

type assignmentRegistry291b struct{ worker.RegistryClient }

type assignmentActor291b struct{ worker.TaskClient }

func (assignmentActor291b) StartExecution(context.Context, *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return &task.StartExecutionResp{Accepted: true}, nil
}

func (assignmentActor291b) CompleteTask(context.Context, *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	return &task.CompleteTaskResp{Accepted: true, Terminal: true}, nil
}

type assignmentSink291b chan task.TaskEvent

func (s assignmentSink291b) EmitTaskEvent(ctx context.Context, ev task.TaskEvent) error {
	select {
	case s <- ev:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type assignmentExecutor291b struct{}

func (assignmentExecutor291b) Execute(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	return executor.Outcome{Status: model.TaskStatusSucceeded}, rt.Events().Emit(ctx, executor.Event{
		Type: "harness.assistant_message", Payload: json.RawMessage(`{"text":"fixture"}`),
	})
}

func test291bAssignmentNamespace(t *testing.T) {
	const executorName = "test.assignment"
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register(executorName, assignmentExecutor291b{}))
	sink := make(assignmentSink291b, 8)
	w, err := worker.NewTaskWorker(worker.Options{ProcessID: isoWorkerID, AppID: "assignment-app",
		Registry: assignmentRegistry291b{}, Tasks: assignmentActor291b{}, TaskEventSink: sink,
		Executors: builtin, Capacity: worker.Capacity{MaxConcurrency: 1}})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	start := worker.StartTaskReq{TaskID: isoTaskID, ProcessID: isoWorkerID, Generation: 7, Attempt: 1,
		LeaseID: "assignment-lease", LeaseKey: "assignment-claim",
		Spec: model.TaskSpec{TaskID: isoTaskID, Generation: 7, Executor: executorName,
			Owner: model.OwnerRef{Namespace: " \t" + isoHome + " \n", ID: "owner-id"}}}
	rec := request291b(t, w.Handler(), http.MethodPost, "/start_task", "", start)
	require.Equal(t, http.StatusOK, rec.Code, "response: %s", rec.Body)
	require.True(t, decode291b[worker.StartTaskResp](t, rec).Accepted)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var got []task.TaskEvent
	for _, kind := range []string{task.TaskEventTaskStarted, "harness.assistant_message"} {
		select {
		case ev := <-sink:
			require.Equal(t, isoTaskID, ev.TaskID)
			require.Equal(t, start.LeaseID, ev.LeaseID)
			require.Equal(t, kind, ev.Type)
			got = append(got, ev)
		case <-ctx.Done():
			t.Fatalf("worker did not emit %s: %v", kind, ctx.Err())
		}
	}
	for _, ev := range got {
		require.Equal(t, isoHome, ev.Namespace, "event type %s", ev.Type)
		require.Equal(t, start.Spec.Owner.Namespace, ev.AuthNamespace, "event type %s", ev.Type)
	}
}
