package client

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

const fixtureEventsPath = "/api/v1/events"

type eventClientRequest struct {
	method, path string
	query        url.Values
	header       http.Header
	hasDeadline  bool
}

func captureEventClientRequest(r *http.Request) eventClientRequest {
	_, hasDeadline := r.Context().Deadline()
	return eventClientRequest{r.Method, r.URL.Path, r.URL.Query(), r.Header.Clone(), hasDeadline}
}

func populatedEventFilter() EventFilter {
	return EventFilter{AfterCursor: 9, Limit: 1, Namespace: " home ", Service: " build ",
		OwnerKind: " project ", OwnerID: " p-1 ", RunID: " r-1 ", TaskID: " t-1 ",
		Types: []string{" task.ready ", "  ", " task.terminal "}}
}

func requireEventClientRequest(t *testing.T, got eventClientRequest, wantQuery url.Values) {
	t.Helper()
	require.Equal(t, http.MethodGet, got.method)
	require.Equal(t, fixtureEventsPath, got.path)
	require.Equal(t, wantQuery, got.query)
}

func requireEventClientError(t *testing.T, err error, code string) *APIError {
	t.Helper()
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, code, apiErr.Code)
	return apiErr
}

func TestListEventsWire(t *testing.T) {
	for _, tc := range []struct {
		name   string
		filter EventFilter
		query  url.Values
		status int
		body   string
	}{
		{"all filters", populatedEventFilter(), url.Values{
			"after_cursor": {"9"}, "limit": {"1"}, "namespace": {"home"}, "service": {"build"},
			"owner_kind": {"project"}, "owner_id": {"p-1"}, "run_id": {"r-1"}, "task_id": {"t-1"},
			"types": {"task.ready,task.terminal"},
		}, http.StatusOK, `{"events":[{"cursor":12,"event_id":"e12","type":"task.ready"}],"next_cursor":12,"earliest_cursor":12,"gap":true}`},
		{"negative limit", EventFilter{Limit: -1}, url.Values{"limit": {"-1"}}, http.StatusBadRequest, `{"code":"INVALID_INPUT","message":"invalid limit"}`},
		{"zero filter", EventFilter{}, url.Values{}, http.StatusOK, `{"events":[],"next_cursor":0,"earliest_cursor":0,"gap":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan eventClientRequest, 2)
			loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case requests <- captureEventClientRequest(r):
				default:
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer loop.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			got, err := New(loop.URL, "").ListEvents(ctx, tc.filter)
			require.Len(t, requests, 1)
			requireEventClientRequest(t, <-requests, tc.query)
			if tc.status == http.StatusBadRequest {
				apiErr := requireEventClientError(t, err, "INVALID_INPUT")
				require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, got)
			if tc.name == "zero filter" {
				require.Empty(t, got.Events)
				require.Zero(t, got.NextCursor)
				require.Zero(t, got.EarliestCursor)
				require.False(t, got.Gap)
				return
			}
			require.Equal(t, []JournalEvent{{Cursor: 12, EventID: "e12", Type: "task.ready"}}, got.Events)
			require.Equal(t, uint64(12), got.NextCursor)
			require.Equal(t, uint64(12), got.EarliestCursor)
			require.True(t, got.Gap)
		})
	}
}

type eventClientTransport func(*http.Request) (*http.Response, error)

func (f eventClientTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type eventClientBody struct {
	io.Reader
	closed bool
}

func (b *eventClientBody) Close() error { b.closed = true; return nil }

func streamEventsFixture(status int, wire string) (*Client, *eventClientBody, <-chan eventClientRequest) {
	body := &eventClientBody{Reader: strings.NewReader(wire)}
	requests := make(chan eventClientRequest, 2)
	c := New("http://events.example", "")
	media := "text/event-stream"
	if status != http.StatusOK {
		media = "application/json"
	}
	c.HTTPClient = &http.Client{Timeout: time.Minute, Transport: eventClientTransport(func(r *http.Request) (*http.Response, error) {
		select {
		case requests <- captureEventClientRequest(r):
		default:
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {media}}, Body: body}, nil
	})}
	return c, body, requests
}

func TestStreamEventsWireFramesAndTimeout(t *testing.T) {
	const wire = `: keepalive

id: 3
event: task.ready
data: {"event_id": "e3",
data:"cursor":3,"type":"task.ready"}

event: gap
data: {"earliest_cursor":4,"requested_after_cursor":2}

id: 4
event: task.terminal
data: {"cursor":4,"event_id":"e4","type":"task.terminal"}`
	c, body, requests := streamEventsFixture(http.StatusOK, wire)
	var callbacks []any
	err := c.StreamEvents(context.Background(), EventFilter{AfterCursor: 2, Namespace: " home ", Types: []string{" task.ready ", " task.terminal "}},
		func(ev JournalEvent) error { callbacks = append(callbacks, ev); return nil },
		func(gap EventGap) error { callbacks = append(callbacks, gap); return nil })
	require.NoError(t, err)
	require.Len(t, requests, 1)
	got := <-requests
	requireEventClientRequest(t, got, url.Values{"after_cursor": {"2"}, "namespace": {"home"},
		"types": {"task.ready,task.terminal"}, "follow": {"true"}})
	require.Equal(t, "text/event-stream", got.header.Get("Accept"))
	require.False(t, got.hasDeadline, "base HTTP client timeout must not become an SSE request deadline")
	require.Equal(t, time.Minute, c.HTTPClient.Timeout)
	require.Equal(t, []any{
		JournalEvent{Cursor: 3, EventID: "e3", Type: "task.ready"},
		EventGap{EarliestCursor: 4, RequestedAfterCursor: 2},
		JournalEvent{Cursor: 4, EventID: "e4", Type: "task.terminal"},
	}, callbacks)
	require.True(t, body.closed)
}

func TestStreamEventsWireErrors(t *testing.T) {
	for _, tc := range []struct {
		name, wire, code string
		status           int
	}{
		{"in-stream API error", `event: error
data: {"code":"EVENT_JOURNAL_ERROR","message":"read failed"}

`, "EVENT_JOURNAL_ERROR", http.StatusOK},
		{"pre-stream API error", `{"code":"EVENT_JOURNAL_ERROR","message":"initial read failed"}`, "EVENT_JOURNAL_ERROR", http.StatusBadGateway},
		{"malformed event", `event: task.ready
data: {"cursor":}

`, "", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, body, requests := streamEventsFixture(tc.status, tc.wire)
			callbacks := 0
			err := c.StreamEvents(t.Context(), EventFilter{},
				func(JournalEvent) error { callbacks++; return nil },
				func(EventGap) error { callbacks++; return nil })
			require.Len(t, requests, 1)
			require.Zero(t, callbacks)
			require.True(t, body.closed)
			if tc.code == "" {
				require.Error(t, err)
				return
			}
			apiErr := requireEventClientError(t, err, tc.code)
			if tc.status != http.StatusOK {
				require.Equal(t, tc.status, apiErr.StatusCode)
			}
		})
	}
}

func TestStreamEventsLeadingBOM(t *testing.T) {
	newServer := func(t *testing.T, wire string) *Client {
		t.Helper()
		loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, wire)
		}))
		t.Cleanup(loop.Close)
		return New(loop.URL, "")
	}
	t.Run("gap", func(t *testing.T) {
		const wire = "\uFEFFevent: gap\r\ndata: {\"earliest_cursor\":9,\"requested_after_cursor\":2}\r\n\r\n"
		var events int
		var gaps []EventGap
		err := newServer(t, wire).StreamEvents(t.Context(), EventFilter{},
			func(JournalEvent) error { events++; return nil },
			func(gap EventGap) error { gaps = append(gaps, gap); return nil })
		require.NoError(t, err)
		require.Zero(t, events)
		require.Equal(t, []EventGap{{EarliestCursor: 9, RequestedAfterCursor: 2}}, gaps)
	})
	t.Run("error", func(t *testing.T) {
		const wire = "\uFEFFevent: error\r\ndata: {\"code\":\"EVENT_JOURNAL_ERROR\",\"message\":\"read failed\"}\r\n\r\n"
		var events, gaps int
		err := newServer(t, wire).StreamEvents(t.Context(), EventFilter{},
			func(JournalEvent) error { events++; return nil },
			func(EventGap) error { gaps++; return nil })
		require.Zero(t, events)
		require.Zero(t, gaps)
		apiErr := requireEventClientError(t, err, "EVENT_JOURNAL_ERROR")
		require.Equal(t, "read failed", apiErr.Message)
	})
}

func TestStreamEventsWireCallbackStop(t *testing.T) {
	const wire = `event: task.ready
data: {"cursor":1,"event_id":"first","type":"task.ready"}

event: task.terminal
data: {"cursor":2,"event_id":"second","type":"task.terminal"}

`
	c, body, requests := streamEventsFixture(http.StatusOK, wire)
	stop := errors.New("fixture: stop streaming")
	var seen []string
	err := c.StreamEvents(t.Context(), EventFilter{}, func(ev JournalEvent) error {
		seen = append(seen, ev.EventID)
		return stop
	}, nil)
	require.Len(t, requests, 1)
	require.ErrorIs(t, err, stop)
	require.Equal(t, []string{"first"}, seen)
	require.True(t, body.closed)
}

func TestWatchEventsDualSubprotocolWire(t *testing.T) {
	const fixtureToken = "fixture-sdk-event-token"
	bearerOffer := "nib.bearer." + base64.RawURLEncoding.EncodeToString([]byte(fixtureToken))
	for _, protocol := range []string{"nib.v1", "sofa.v1"} {
		t.Run(protocol, func(t *testing.T) {
			requests := make(chan eventClientRequest, 1)
			loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case requests <- captureEventClientRequest(r):
				default:
				}
				conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{protocol}})
				if err != nil {
					return
				}
				defer func() { _ = conn.CloseNow() }()
				ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				defer cancel()
				// Keep the upgraded connection alive until client cleanup.
				_, _, _ = conn.Read(ctx)
			}))
			defer loop.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			stream, err := New(loop.URL, fixtureToken).WatchEvents(ctx, nil)
			if stream != nil {
				defer stream.CloseNow()
			}
			require.NoError(t, err)
			require.NotNil(t, stream)
			require.Len(t, requests, 1)
			got := <-requests
			require.Equal(t, http.MethodGet, got.method)
			require.Equal(t, "/api/v1/ws", got.path)
			require.Equal(t, "Bearer "+fixtureToken, got.header.Get("Authorization"))
			var offers []string
			for _, value := range got.header.Values("Sec-WebSocket-Protocol") {
				for _, offer := range strings.Split(value, ",") {
					offers = append(offers, strings.TrimSpace(offer))
				}
			}
			require.Equal(t, []string{"nib.v1", "sofa.v1", bearerOffer}, offers)
			require.Equal(t, protocol, stream.Subprotocol())
		})
	}
}
