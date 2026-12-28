package server_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	dapr "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/server"
)

const eventsRoute = "/api/v1/events"

// Probe 1: StopPublic interleaves with a live SSE stream and journal Append.
// Probe 2: Namespace isolation uses the same task ID in separate namespaces.
// Probe 3: JSON pages and the SSE store trace independently verify cursors.
// Probe 4: Failure injection on both sides of the first flush verifies error framing.
// Probe 5: All requests use the public router; SSE and WS cross loopback sockets.
func TestEventJournalHTTPAdversarial(t *testing.T) {
	t.Run("JSON pagination", testEventsJSONPagination)
	t.Run("JSON errors", testEventsJSONErrors)
	t.Run("namespace and cluster access", testEventsAccess)
	t.Run("Origin and follow negotiation", testEventsNegotiation)
	t.Run("Accept values negotiation", testEventsAcceptValues)
	t.Run("SSE first and later read errors", testEventsSSEErrors)
	t.Run("SSE resume and gap", testEventsSSEResume)
	t.Run("SSE read shutdown", testEventsReadShutdown)
	t.Run("SSE write shutdown", testEventsWriteShutdown)
	t.Run("SSE initial flush shutdown", testEventsInitialFlushShutdown)
	t.Run("public and final shutdown", testEventsShutdown)
	t.Run("concurrent Stop drains journal", testEventsConcurrentStop)
	t.Run("WebSocket wire compatibility", testEventsWebSocket)
}

func newEventsHTTPServer(t *testing.T, cfg server.Config) *server.Server {
	t.Helper()
	if cfg.SSEPollInterval == 0 {
		cfg.SSEPollInterval = time.Hour
	}
	if cfg.SSEKeepaliveInterval == 0 {
		cfg.SSEKeepaliveInterval = time.Hour
	}
	srv := newTestServer(t, cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, srv.Stop(ctx))
	})
	return srv
}

func testEventsMemory(t *testing.T) *server.MemoryEventJournalStore {
	t.Helper()
	store := server.NewMemoryEventJournalStore(server.EventJournalConfig{})
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func appendEventsFixture(t *testing.T, store server.EventJournalStore, events ...client.JournalEvent) {
	t.Helper()
	for i, ev := range events {
		got, inserted, err := store.Append(t.Context(), ev)
		require.NoError(t, err)
		require.True(t, inserted)
		require.Equal(t, uint64(i+1), got.Cursor)
	}
}

func eventsRecorder(t *testing.T, srv *server.Server, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, req)
	return rec
}

func requireEventsStatus(t *testing.T, status int, header http.Header, wantStatus int, mediaType string) {
	t.Helper()
	require.Equal(t, wantStatus, status)
	require.Equal(t, mediaType, strings.TrimSpace(strings.SplitN(header.Get("Content-Type"), ";", 2)[0]))
}

func requireEventsAPIError(t *testing.T, status int, header http.Header, body io.Reader, wantStatus int, code string) client.APIError {
	t.Helper()
	requireEventsStatus(t, status, header, wantStatus, "application/json")
	var got client.APIError
	require.NoError(t, json.NewDecoder(body).Decode(&got))
	require.Equal(t, code, got.Code)
	return got
}

func requireEventsPage(t *testing.T, rec *httptest.ResponseRecorder) client.EventPage {
	t.Helper()
	requireEventsStatus(t, rec.Code, rec.Header(), http.StatusOK, "application/json")
	return decodeResponse[client.EventPage](t, rec)
}

func testEventsJSONPagination(t *testing.T) {
	store := testEventsMemory(t)
	var events []client.JournalEvent
	for i := 1; i <= 4; i++ {
		events = append(events, client.JournalEvent{EventID: fmt.Sprintf("e%d", i), Type: "task.terminal", Namespace: "home"})
	}
	appendEventsFixture(t, store, events...)
	srv := newEventsHTTPServer(t, server.Config{EventJournal: store})
	first := eventsRecorder(t, srv, eventsRoute+"?after_cursor=2&limit=1", testAPIToken)
	page := requireEventsPage(t, first)
	require.Len(t, page.Events, 1)
	require.Equal(t, uint64(3), page.Events[0].Cursor)
	require.Equal(t, "e3", page.Events[0].EventID)
	require.Equal(t, uint64(3), page.NextCursor)
	second := eventsRecorder(t, srv, fmt.Sprintf("%s?after_cursor=%d&limit=1", eventsRoute, page.NextCursor), testAPIToken)
	page = requireEventsPage(t, second)
	require.Len(t, page.Events, 1)
	require.Equal(t, uint64(4), page.Events[0].Cursor)
	require.Equal(t, "e4", page.Events[0].EventID)
	require.Equal(t, uint64(4), page.NextCursor)
}

var errEventsReadFixture = errors.New("fixture: journal read failed")

func testEventsJSONErrors(t *testing.T) {
	for _, tc := range []struct {
		query  string
		status int
		code   string
	}{
		{"limit=501", http.StatusBadRequest, "INVALID_INPUT"},
		{"limit=-1", http.StatusBadRequest, "INVALID_INPUT"},
		{"after_cursor=-1", http.StatusBadRequest, "INVALID_INPUT"},
		{"limit=1", http.StatusBadGateway, "EVENT_JOURNAL_ERROR"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			script := newEventsScript(t, eventsReadStep{err: errEventsReadFixture})
			srv := newEventsHTTPServer(t, server.Config{EventJournal: script})
			rec := eventsRecorder(t, srv, eventsRoute+"?"+tc.query, testAPIToken)
			requireEventsAPIError(t, rec.Code, rec.Header(), rec.Body, tc.status, tc.code)
			if tc.status == http.StatusBadGateway {
				require.Equal(t, eventsStoreCall{op: "list"}, nextEventsCall(t, script))
			} else {
				require.Empty(t, script.calls)
			}
		})
	}
}

func testEventsAccess(t *testing.T) {
	store := testEventsMemory(t)
	appendEventsFixture(t, store,
		client.JournalEvent{EventID: "home", Type: "task.terminal", Namespace: "home", TaskID: "shared"},
		client.JournalEvent{EventID: "other", Type: "task.terminal", Namespace: "other", TaskID: "shared"},
		client.JournalEvent{EventID: "admin-only", Type: "worker.task_started", Namespace: "home", AdminOnly: true},
		client.JournalEvent{EventID: "drained", Type: "worker.drained"},
		client.JournalEvent{EventID: "taints", Type: "worker.taints_cleared"},
		client.JournalEvent{EventID: "liveness", Type: "worker.liveness_changed"},
		client.JournalEvent{EventID: "unlisted", Type: "worker.unlisted"},
	)
	principals := []server.AuthPrincipal{
		{ID: "scoped-reader", Token: "fixture-scoped-reader", Role: server.RoleReadOnly, Namespaces: []string{"home"}},
		{ID: "scoped-admin", Token: "fixture-scoped-admin", Role: server.RoleAdmin, Namespaces: []string{"home"}},
		{ID: "wildcard-reader", Token: "fixture-wildcard-reader", Role: server.RoleReadOnly, Namespaces: []string{"*"}},
		{ID: "wildcard-admin", Token: "fixture-wildcard-admin", Role: server.RoleAdmin, Namespaces: []string{"*"}},
	}
	srv := newEventsHTTPServer(t, server.Config{EventJournal: store, AuthPrincipals: principals})
	scoped := []string{"home", "drained", "taints", "liveness"}
	visible := [][]string{scoped, scoped,
		{"home", "other", "drained", "taints", "liveness", "unlisted"},
		{"home", "other", "admin-only", "drained", "taints", "liveness", "unlisted"},
	}
	for i, p := range principals {
		t.Run(p.ID, func(t *testing.T) {
			rec := eventsRecorder(t, srv, eventsRoute, p.Token)
			page := requireEventsPage(t, rec)
			var ids []string
			for _, ev := range page.Events {
				ids = append(ids, ev.EventID)
			}
			require.Equal(t, visible[i], ids)
		})
	}
	t.Run("explicit out-of-scope namespace", func(t *testing.T) {
		rec := eventsRecorder(t, srv, eventsRoute+"?namespace=other", principals[0].Token)
		requireEventsAPIError(t, rec.Code, rec.Header(), rec.Body, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
	})
}

func eventsLoopback(t *testing.T, srv *server.Server) *httptest.Server {
	t.Helper()
	loop := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(loop.Close)
	return loop
}

func openEventsHTTP(t *testing.T, hc *http.Client, url, token string, headers map[string]string) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for key, val := range headers {
		req.Header.Set(key, val)
	}
	resp, err := hc.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { cancel(); _ = resp.Body.Close() })
	return resp
}

func testEventsNegotiation(t *testing.T) {
	for _, tc := range []struct {
		query, code   string
		status        int
		foreignOrigin bool
	}{
		{"follow=true", "FORBIDDEN", http.StatusForbidden, true},
		{"follow=invalid", "INVALID_INPUT", http.StatusBadRequest, false},
		{"follow=false", "", http.StatusOK, false},
	} {
		t.Run(tc.query, func(t *testing.T) {
			store := newEventsScript(t, eventsReadStep{})
			srv := newEventsHTTPServer(t, server.Config{EventJournal: store, DevMode: true})
			loop := eventsLoopback(t, srv)
			origin := loop.URL
			if tc.foreignOrigin {
				origin = "https://untrusted.example"
			}
			resp := openEventsHTTP(t, loop.Client(), loop.URL+eventsRoute+"?"+tc.query, "",
				map[string]string{"Origin": origin, "Accept": "text/event-stream"})
			if tc.code != "" {
				apiErr := requireEventsAPIError(t, resp.StatusCode, resp.Header, resp.Body, tc.status, tc.code)
				if tc.foreignOrigin {
					require.Contains(t, strings.ToLower(apiErr.Message), "origin")
				}
				require.Empty(t, store.calls)
				return
			}
			requireEventsStatus(t, resp.StatusCode, resp.Header, tc.status, "application/json")
			var page client.EventPage
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&page))
			require.Empty(t, page.Events)
			require.Equal(t, eventsStoreCall{op: "list"}, nextEventsCall(t, store))
		})
	}
}

func testEventsAcceptValues(t *testing.T) {
	for _, tc := range []struct {
		name, query, mediaType string
	}{
		{name: "separate Accept fields default to SSE", mediaType: "text/event-stream"},
		{name: "follow false overrides separate SSE Accept", query: "?follow=false", mediaType: "application/json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newEventsScript(t, eventsReadStep{})
			srv := newEventsHTTPServer(t, server.Config{EventJournal: store, DevMode: true})
			loop := eventsLoopback(t, srv)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, loop.URL+eventsRoute+tc.query, nil)
			require.NoError(t, err)
			req.Header.Add("Accept", "application/json")
			req.Header.Add("Accept", "text/event-stream")
			resp, err := loop.Client().Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			requireEventsStatus(t, resp.StatusCode, resp.Header, http.StatusOK, tc.mediaType)
			if tc.mediaType != "text/event-stream" {
				var page client.EventPage
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&page))
				require.Empty(t, page.Events)
				require.Equal(t, eventsStoreCall{op: "list"}, nextEventsCall(t, store))
				return
			}
			requireEventsSubscribedRead(t, store, 0)
			require.NoError(t, resp.Body.Close())
			requireEventsUnsubscribed(t, store)
		})
	}
}

type eventsReadStep struct {
	page client.EventPage
	err  error
}

type eventsStoreCall struct {
	op    string
	after uint64
}

type eventsScript struct {
	*server.MemoryEventJournalStore
	calls        chan eventsStoreCall
	wake         chan struct{}
	unsubscribed chan struct{}
	reads        atomic.Int32
	steps        []eventsReadStep
}

func newEventsScript(t *testing.T, steps ...eventsReadStep) *eventsScript {
	return &eventsScript{MemoryEventJournalStore: testEventsMemory(t), calls: make(chan eventsStoreCall, 16),
		wake: make(chan struct{}, 1), unsubscribed: make(chan struct{}, 1), steps: steps}
}

func (s *eventsScript) record(call eventsStoreCall) {
	select {
	case s.calls <- call:
	default:
	}
}

func (s *eventsScript) Subscribe() (<-chan struct{}, func()) {
	s.record(eventsStoreCall{op: "subscribe"})
	return s.wake, func() {
		select {
		case s.unsubscribed <- struct{}{}:
		default:
		}
	}
}

func (s *eventsScript) ListAfter(_ context.Context, query server.EventJournalQuery) (client.EventPage, error) {
	i := int(s.reads.Add(1)) - 1
	s.record(eventsStoreCall{op: "list", after: query.Filter.AfterCursor})
	if i >= len(s.steps) {
		return client.EventPage{}, errors.New("fixture: unexpected journal read")
	}
	return s.steps[i].page, s.steps[i].err
}

func nextEventsCall(t *testing.T, s *eventsScript) eventsStoreCall {
	t.Helper()
	select {
	case call := <-s.calls:
		return call
	case <-time.After(2 * time.Second):
		t.Fatal("journal call did not arrive")
		return eventsStoreCall{}
	}
}

func requireEventsSubscribedRead(t *testing.T, s *eventsScript, after uint64) {
	t.Helper()
	require.Equal(t, eventsStoreCall{op: "subscribe"}, nextEventsCall(t, s))
	require.Equal(t, eventsStoreCall{op: "list", after: after}, nextEventsCall(t, s))
}

func requireEventsUnsubscribed(t *testing.T, s *eventsScript) {
	t.Helper()
	select {
	case <-s.unsubscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE did not unsubscribe")
	}
}

func requireEventsStream(t *testing.T, resp *http.Response) *bufio.Reader {
	t.Helper()
	requireEventsStatus(t, resp.StatusCode, resp.Header, http.StatusOK, "text/event-stream")
	require.Equal(t, "no-cache", resp.Header.Get("Cache-Control"))
	require.Equal(t, "no", resp.Header.Get("X-Accel-Buffering"))
	return bufio.NewReader(resp.Body)
}

func readEventsFrame(t *testing.T, r *bufio.Reader) (kind, id, data string) {
	t.Helper()
	for {
		line, err := r.ReadString('\n')
		require.NoError(t, err)
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			return kind, id, data
		}
		key, value, ok := strings.Cut(line, ":")
		require.True(t, ok, "invalid SSE line %q", line)
		value = strings.TrimPrefix(value, " ")
		switch key {
		case "event":
			kind = value
		case "id":
			id = value
		case "data":
			if data != "" {
				data += "\n"
			}
			data += value
		default:
			t.Fatalf("unexpected SSE field %q", key)
		}
	}
}

func testEventsSSEErrors(t *testing.T) {
	t.Run("initial failure is JSON", func(t *testing.T) {
		store := newEventsScript(t, eventsReadStep{err: errEventsReadFixture})
		srv := newEventsHTTPServer(t, server.Config{EventJournal: store})
		loop := eventsLoopback(t, srv)
		resp := openEventsHTTP(t, loop.Client(), loop.URL+eventsRoute+"?follow=true", testAPIToken, nil)
		requireEventsAPIError(t, resp.StatusCode, resp.Header, resp.Body, http.StatusBadGateway, "EVENT_JOURNAL_ERROR")
		requireEventsSubscribedRead(t, store, 0)
		requireEventsUnsubscribed(t, store)
	})
	t.Run("Accept alone flushes before later failure", func(t *testing.T) {
		store := newEventsScript(t, eventsReadStep{}, eventsReadStep{err: errEventsReadFixture})
		srv := newEventsHTTPServer(t, server.Config{EventJournal: store})
		loop := eventsLoopback(t, srv)
		resp := openEventsHTTP(t, loop.Client(), loop.URL+eventsRoute, testAPIToken, map[string]string{"Accept": "text/event-stream"})
		reader := requireEventsStream(t, resp)
		requireEventsSubscribedRead(t, store, 0)
		require.Empty(t, store.calls)
		store.wake <- struct{}{}
		require.Equal(t, eventsStoreCall{op: "list"}, nextEventsCall(t, store))
		kind, id, data := readEventsFrame(t, reader)
		require.Equal(t, "error", kind)
		require.Empty(t, id)
		var apiErr client.APIError
		require.NoError(t, json.Unmarshal([]byte(data), &apiErr))
		require.Equal(t, "EVENT_JOURNAL_ERROR", apiErr.Code)
		require.NotContains(t, data, "status_code")
		_, err := reader.ReadByte()
		require.ErrorIs(t, err, io.EOF)
		requireEventsUnsubscribed(t, store)
	})
}

func testEventsSSEResume(t *testing.T) {
	for _, tc := range []struct {
		name, query, lastID string
		after               uint64
		invalid             bool
	}{
		{name: "omitted", lastID: "7", after: 7},
		{name: "blank", query: "&after_cursor=", lastID: "7", after: 7},
		{name: "explicit zero", query: "&after_cursor=0", lastID: "7"},
		{name: "malformed header", lastID: "invalid", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newEventsScript(t, eventsReadStep{})
			srv := newEventsHTTPServer(t, server.Config{EventJournal: store})
			loop := eventsLoopback(t, srv)
			resp := openEventsHTTP(t, loop.Client(), loop.URL+eventsRoute+"?follow=true"+tc.query, testAPIToken,
				map[string]string{"Last-Event-ID": tc.lastID})
			if tc.invalid {
				requireEventsAPIError(t, resp.StatusCode, resp.Header, resp.Body, http.StatusBadRequest, "INVALID_INPUT")
				require.Empty(t, store.calls)
				return
			}
			requireEventsStream(t, resp)
			requireEventsSubscribedRead(t, store, tc.after)
			require.NoError(t, resp.Body.Close())
			requireEventsUnsubscribed(t, store)
		})
	}
	t.Run("gap after advancement over filtered events", testEventsSSEGap)
}

func testEventsSSEGap(t *testing.T) {
	event := client.JournalEvent{Cursor: 11, EventID: "retained", Type: "task.terminal", Namespace: "home"}
	store := newEventsScript(t, eventsReadStep{page: client.EventPage{NextCursor: 8}}, eventsReadStep{page: client.EventPage{
		Gap: true, EarliestCursor: 11, NextCursor: 11, Events: []client.JournalEvent{event},
	}})
	srv := newEventsHTTPServer(t, server.Config{EventJournal: store})
	loop := eventsLoopback(t, srv)
	resp := openEventsHTTP(t, loop.Client(), loop.URL+eventsRoute+"?follow=true", testAPIToken, map[string]string{"Last-Event-ID": "7"})
	reader := requireEventsStream(t, resp)
	requireEventsSubscribedRead(t, store, 7)
	store.wake <- struct{}{}
	require.Equal(t, eventsStoreCall{op: "list", after: 8}, nextEventsCall(t, store))
	kind, id, data := readEventsFrame(t, reader)
	require.Equal(t, "gap", kind)
	require.Empty(t, id)
	var gap client.EventGap
	require.NoError(t, json.Unmarshal([]byte(data), &gap))
	require.Equal(t, client.EventGap{EarliestCursor: 11, RequestedAfterCursor: 8}, gap)
	kind, id, data = readEventsFrame(t, reader)
	require.Equal(t, event.Type, kind)
	require.Equal(t, "11", id)
	var got client.JournalEvent
	require.NoError(t, json.Unmarshal([]byte(data), &got))
	require.Equal(t, event, got)
	require.NoError(t, resp.Body.Close())
	requireEventsUnsubscribed(t, store)
}

type blockingEventJournalDapr struct {
	delayAfter int32
	calls      atomic.Int32
	entered    chan struct{}
	canceled   chan struct{}
	release    chan struct{}
	enterOnce  sync.Once
	cancelOnce sync.Once
}

func (s *blockingEventJournalDapr) GetState(ctx context.Context, _, _ string) (*dapr.StateItem, error) {
	if s.calls.Add(1) <= s.delayAfter {
		return &dapr.StateItem{}, nil
	}
	s.enterOnce.Do(func() { close(s.entered) })
	select {
	case <-s.release:
		return &dapr.StateItem{}, nil
	case <-ctx.Done():
		s.cancelOnce.Do(func() { close(s.canceled) })
		return nil, ctx.Err()
	}
}

func (s *blockingEventJournalDapr) SaveBulkState(context.Context, string, ...*dapr.SetStateItem) error {
	return errors.New("fixture: unexpected event journal save")
}

func testEventsReadShutdown(t *testing.T) {
	for _, tc := range []struct {
		name       string
		delayAfter int32
	}{
		{name: "initial snapshot", delayAfter: 0},
		{name: "later poll", delayAfter: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &blockingEventJournalDapr{
				delayAfter: tc.delayAfter,
				entered:    make(chan struct{}),
				canceled:   make(chan struct{}),
				release:    make(chan struct{}),
			}
			var releaseOnce sync.Once
			srv := newEventsHTTPServer(t, server.Config{
				DevMode:         true,
				EventJournal:    server.NewDaprEventJournalStore(state, server.EventJournalConfig{}),
				SSEPollInterval: 10 * time.Millisecond,
			})
			t.Cleanup(func() { releaseOnce.Do(func() { close(state.release) }) })
			require.NoError(t, srv.StartPublic(t.Context()))
			reqCtx, cancelReq := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancelReq()
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+srv.PublicAddr()+eventsRoute+"?follow=true", nil)
			require.NoError(t, err)
			type readResult struct {
				status    int
				mediaType string
				body      []byte
				err       error
			}
			results := make(chan readResult, 1)
			go func() {
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					results <- readResult{err: err}
					return
				}
				defer func() { _ = resp.Body.Close() }()
				body, err := io.ReadAll(resp.Body)
				results <- readResult{
					status:    resp.StatusCode,
					mediaType: resp.Header.Get("Content-Type"),
					body:      body,
					err:       err,
				}
			}()
			select {
			case <-state.entered:
			case <-reqCtx.Done():
				t.Fatal("SSE did not enter delayed journal read")
			}
			stopCtx, cancelStop := context.WithTimeout(t.Context(), 450*time.Millisecond)
			defer cancelStop()
			require.NoError(t, srv.StopPublic(stopCtx))
			select {
			case <-state.canceled:
			default:
				t.Fatal("SSE journal read was not canceled by StopPublic")
			}
			select {
			case result := <-results:
				require.NoError(t, result.err)
				if tc.delayAfter == 0 {
					require.Equal(t, http.StatusServiceUnavailable, result.status)
					require.Equal(t, "application/json", strings.TrimSpace(strings.SplitN(result.mediaType, ";", 2)[0]))
					var apiErr client.APIError
					require.NoError(t, json.Unmarshal(result.body, &apiErr))
					require.Equal(t, "SERVER_SHUTTING_DOWN", apiErr.Code)
				} else {
					require.Equal(t, http.StatusOK, result.status)
					require.Empty(t, string(result.body), "planned shutdown must not emit an SSE error frame")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("SSE response did not reach EOF")
			}
		})
	}
}

func testEventsWriteShutdown(t *testing.T) {
	payload := []byte(`{"data":"` + strings.Repeat("a", 1<<20) + `"}`)
	store := server.NewMemoryEventJournalStore(server.EventJournalConfig{})
	for i := range 12 {
		_, _, err := store.Append(t.Context(), client.JournalEvent{
			EventID: fmt.Sprint(i), Type: "task.terminal", Payload: payload,
		})
		require.NoError(t, err)
	}
	srv := newEventsHTTPServer(t, server.Config{DevMode: true, EventJournal: store})
	require.NoError(t, srv.StartPublic(t.Context()))
	reqCtx, cancelReq := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelReq()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+srv.PublicAddr()+eventsRoute+"?follow=true", nil)
	require.NoError(t, err)
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if err := conn.(*net.TCPConn).SetReadBuffer(16 << 10); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}}}
	defer hc.CloseIdleConnections()
	resp, err := hc.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	_, err = resp.Body.Read(make([]byte, 1))
	require.NoError(t, err)
	stopCtx, cancelStop := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer cancelStop()
	require.NoError(t, srv.StopPublic(stopCtx))
	_, _, err = store.Append(t.Context(), client.JournalEvent{EventID: "after-write-stop", Type: "task.terminal"})
	require.NoError(t, err)
}

type eventsPausedWriteConn struct {
	net.Conn
	writeOnce    sync.Once
	writeStarted chan struct{}
}

func (c *eventsPausedWriteConn) Write(p []byte) (int, error) {
	c.writeOnce.Do(func() { close(c.writeStarted) })
	return c.Conn.Write(p)
}

type eventsPausedWriteListener struct {
	net.Listener
	first net.Conn
}

func (l *eventsPausedWriteListener) Accept() (net.Conn, error) {
	if l.first != nil {
		conn := l.first
		l.first = nil
		return conn, nil
	}
	return l.Listener.Accept()
}

func testEventsInitialFlushShutdown(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*server.Server, context.Context) error
	}{
		{name: "StopPublic", stop: (*server.Server).StopPublic},
		{name: "Stop", stop: (*server.Server).Stop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runEventsInitialFlushShutdown(t, tc.stop)
		})
	}
}

func runEventsInitialFlushShutdown(t *testing.T, stop func(*server.Server, context.Context) error) {
	srv := newEventsHTTPServer(t, server.Config{DevMode: true, EventJournal: testEventsMemory(t)})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	httpEnd, peer := net.Pipe()
	writeStarted := make(chan struct{})
	handlerDone := make(chan struct{})
	httpSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		srv.PublicHandler().ServeHTTP(w, r)
	})}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = httpSrv.Serve(&eventsPausedWriteListener{
			Listener: ln,
			first:    &eventsPausedWriteConn{Conn: httpEnd, writeStarted: writeStarted},
		})
	}()
	t.Cleanup(func() {
		_ = peer.Close()
		_ = httpSrv.Close()
		_ = ln.Close()
		<-serveDone
	})
	setupCtx, cancelSetup := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelSetup()
	require.NoError(t, peer.SetWriteDeadline(time.Now().Add(3*time.Second)))
	req, err := http.NewRequestWithContext(setupCtx, http.MethodGet, "http://localhost/api/v1/events?follow=true", nil)
	require.NoError(t, err)
	require.NoError(t, req.Write(peer))
	select {
	case <-writeStarted:
	case <-setupCtx.Done():
		t.Fatal("initial SSE response write did not start")
	}
	stopCtx, cancelStop := context.WithTimeout(t.Context(), time.Second)
	defer cancelStop()
	require.NoError(t, stop(srv, stopCtx))
	select {
	case <-handlerDone:
	case <-stopCtx.Done():
		t.Fatal("SSE handler did not exit during shutdown while the peer was paused")
	}
}

func testEventsFile(t *testing.T) *server.FileEventJournalStore {
	t.Helper()
	store, err := server.NewFileEventJournalStore(filepath.Join(t.TempDir(), "journal.jsonl"), server.EventJournalConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func testEventsShutdown(t *testing.T) {
	t.Run("started with idle stream", func(t *testing.T) {
		store := testEventsFile(t)
		srv := newEventsHTTPServer(t, server.Config{EventJournal: store})
		require.NoError(t, srv.StartPublic(t.Context()))
		resp := openEventsHTTP(t, http.DefaultClient, "http://"+srv.PublicAddr()+eventsRoute+"?follow=true", testAPIToken, nil)
		reader := requireEventsStream(t, resp)
		require.Same(t, store, srv.EventJournal())
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		require.NoError(t, srv.StopPublic(ctx))
		_, err := reader.ReadByte()
		require.ErrorIs(t, err, io.EOF)
		rec := eventsRecorder(t, srv, eventsRoute+"?follow=true", testAPIToken)
		requireEventsAPIError(t, rec.Code, rec.Header(), rec.Body, http.StatusServiceUnavailable, "SERVER_SHUTTING_DOWN")
		appendEventsFixture(t, store, client.JournalEvent{EventID: "after-public-stop", Type: "task.terminal"})
		require.NoError(t, srv.Stop(ctx))
		requireEventsClosed(t, store)
		require.NoError(t, srv.Stop(ctx))
		requireEventsClosed(t, store)
	})
	t.Run("never started", func(t *testing.T) {
		store := testEventsFile(t)
		srv := newEventsHTTPServer(t, server.Config{EventJournal: store})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		err := srv.Stop(ctx)
		require.NoError(t, err)
		requireEventsClosed(t, store)
		require.NoError(t, srv.Stop(ctx))
		requireEventsClosed(t, store)
	})
}

func testEventsConcurrentStop(t *testing.T) {
	t.Run("overlapping Stop waits for internal drain", func(t *testing.T) {
		store := testEventsFile(t)
		entered, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(release) })
		appendDone := make(chan error, 1)
		srv := newEventsHTTPServer(t, server.Config{
			DevMode:      true,
			EventJournal: store,
			RegisterInternal: func(svc common.Service) error {
				return svc.AddServiceInvocationHandler("append-fixture", func(ctx context.Context, _ *common.InvocationEvent) (*common.Content, error) {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					_, _, err := store.Append(ctx, client.JournalEvent{EventID: "callback", Type: "task.terminal"})
					appendDone <- err
					return nil, err
				})
			},
		})
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		require.NoError(t, srv.StartInternal(ctx))
		addr := srv.InternalAddr()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/append-fixture", nil)
		require.NoError(t, err)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("internal callback did not start")
		}
		first := make(chan error, 1)
		go func() { first <- srv.Stop(ctx) }()
		require.Eventually(t, func() bool {
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			if err != nil {
				return true
			}
			_ = conn.Close()
			return false
		}, time.Second, time.Millisecond, "internal listener did not begin draining")
		secondCtx, cancelSecond := context.WithTimeout(ctx, 180*time.Millisecond)
		defer cancelSecond()
		second := make(chan error, 1)
		go func() { second <- srv.Stop(secondCtx) }()
		var secondErr error
		secondDone := false
		select {
		case secondErr = <-second:
			secondDone = true
		case <-secondCtx.Done():
		}
		releaseOnce.Do(func() { close(release) })
		select {
		case err := <-appendDone:
			require.NoError(t, err, "accepted callback must be able to append during shutdown")
		case <-ctx.Done():
			t.Fatal("internal callback did not finish")
		}
		require.NoError(t, <-first)
		if !secondDone {
			select {
			case secondErr = <-second:
			case <-time.After(time.Second):
				t.Fatal("overlapping Stop did not return")
			}
		}
		if secondErr != nil && !errors.Is(secondErr, context.DeadlineExceeded) {
			t.Fatalf("overlapping Stop returned unexpected error: %v", secondErr)
		}
		requireEventsClosed(t, store)
	})
	t.Run("never started closes journal", func(t *testing.T) {
		store := testEventsFile(t)
		srv := newEventsHTTPServer(t, server.Config{EventJournal: store})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		require.NoError(t, srv.Stop(ctx))
		requireEventsClosed(t, store)
	})
}

func requireEventsClosed(t *testing.T, store server.EventJournalStore) {
	t.Helper()
	_, err := store.ListAfter(t.Context(), server.EventJournalQuery{})
	require.ErrorContains(t, err, "closed")
	_, _, err = store.Append(t.Context(), client.JournalEvent{EventID: "after-final-stop", Type: "task.terminal"})
	require.ErrorContains(t, err, "closed")
}

func testEventsWebSocket(t *testing.T) {
	srv := newEventsHTTPServer(t, server.Config{})
	loop := eventsLoopback(t, srv)
	encoded := base64.RawURLEncoding.EncodeToString([]byte(testAPIToken))
	for _, tc := range []struct {
		name          string
		offers        []string
		want          string
		authorization bool
	}{
		{"both with Authorization", []string{"sofa.v1", "nib.v1"}, "nib.v1", true},
		{"nib bearer only", []string{"nib.v1", "nib.bearer." + encoded}, "nib.v1", false},
		{"legacy bearer only", []string{"sofa.v1", "sofa.bearer." + encoded}, "sofa.v1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			headers := make(http.Header)
			if tc.authorization {
				headers.Set("Authorization", "Bearer "+testAPIToken)
			}
			conn, resp, err := websocket.Dial(ctx, loop.URL+"/api/v1/ws", &websocket.DialOptions{
				HTTPClient: loop.Client(), HTTPHeader: headers, Subprotocols: tc.offers,
			})
			if conn != nil {
				defer func() { _ = conn.CloseNow() }()
			}
			if resp != nil && resp.Body != nil {
				defer func() { _ = resp.Body.Close() }()
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
			require.Equal(t, tc.want, resp.Header.Get("Sec-WebSocket-Protocol"))
			require.Equal(t, tc.want, conn.Subprotocol())
		})
	}
}
