package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/client"
)

type eventHTTPParams struct {
	filter client.EventFilter
	allow  func(client.JournalEvent) bool
	follow bool
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	principal := principalFromContext(r.Context())
	if principal == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	params, ok := parseEventHTTPParams(w, r, q, principal)
	if !ok {
		return
	}
	if params.follow {
		s.handleEventSSE(w, r, params)
		return
	}
	s.handleEventJSON(w, r, params)
}

func parseEventHTTPParams(
	w http.ResponseWriter,
	r *http.Request,
	q url.Values,
	principal *AuthPrincipal,
) (eventHTTPParams, bool) {
	follow, ok := parseEventFollow(q, r)
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "invalid follow parameter")
		return eventHTTPParams{}, false
	}
	cursor, ok := parseEventAfterCursor(q, r, follow)
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "invalid after_cursor")
		return eventHTTPParams{}, false
	}
	limit, ok := parseEventLimit(q)
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "invalid limit")
		return eventHTTPParams{}, false
	}
	namespace := strings.TrimSpace(q.Get("namespace"))
	if namespace != "" && !principal.AllowsNamespace(namespace) {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN_NAMESPACE", "namespace is outside principal scope")
		return eventHTTPParams{}, false
	}
	filter := client.EventFilter{
		AfterCursor: cursor,
		Limit:       limit,
		Namespace:   namespace,
		Service:     strings.TrimSpace(q.Get("service")),
		OwnerKind:   strings.TrimSpace(q.Get("owner_kind")),
		OwnerID:     strings.TrimSpace(q.Get("owner_id")),
		RunID:       strings.TrimSpace(q.Get("run_id")),
		TaskID:      strings.TrimSpace(q.Get("task_id")),
		Types:       parseEventTypes(q.Get("types")),
	}
	return eventHTTPParams{filter: filter, allow: eventJournalAllow(principal), follow: follow}, true
}

func parseEventFollow(q url.Values, r *http.Request) (bool, bool) {
	if values, ok := q["follow"]; ok && len(values) > 0 {
		if raw := strings.TrimSpace(values[len(values)-1]); raw != "" {
			follow, err := strconv.ParseBool(raw)
			return follow, err == nil
		}
	}
	for _, value := range r.Header.Values("Accept") {
		if strings.Contains(strings.ToLower(value), "text/event-stream") {
			return true, true
		}
	}
	return false, true
}

func parseEventAfterCursor(q url.Values, r *http.Request, follow bool) (uint64, bool) {
	if raw := strings.TrimSpace(q.Get("after_cursor")); raw != "" {
		cursor, err := strconv.ParseUint(raw, 10, 64)
		return cursor, err == nil
	}
	if !follow {
		return 0, true
	}
	raw := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if raw == "" {
		return 0, true
	}
	cursor, err := strconv.ParseUint(raw, 10, 64)
	return cursor, err == nil
}

func parseEventLimit(q url.Values) (int, bool) {
	raw := strings.TrimSpace(q.Get("limit"))
	if raw == "" {
		return 0, true
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 0 || limit > MaxEventPageLimit {
		return 0, false
	}
	return limit, true
}

func parseEventTypes(raw string) []string {
	var types []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			types = append(types, trimmed)
		}
	}
	return types
}

func eventJournalAllow(principal *AuthPrincipal) func(client.JournalEvent) bool {
	return func(ev client.JournalEvent) bool {
		if ev.AdminOnly {
			return principal.IsAdmin() && principal.IsWildcard()
		}
		if ev.Namespace != "" {
			return principal.AllowsNamespace(ev.Namespace)
		}
		if isClusterWorkerEvent(ev.Type) {
			return true
		}
		return principal.IsWildcard()
	}
}

func isClusterWorkerEvent(eventType string) bool {
	switch eventType {
	case "worker.drained", "worker.taints_cleared", "worker.liveness_changed":
		return true
	default:
		return false
	}
}

func (s *Server) handleEventJSON(w http.ResponseWriter, r *http.Request, params eventHTTPParams) {
	store := s.EventJournal()
	if store == nil {
		writeAPIError(w, http.StatusBadGateway, "EVENT_JOURNAL_ERROR", "event journal is not configured")
		return
	}
	page, err := store.ListAfter(r.Context(), EventJournalQuery{Filter: params.filter, Allow: params.allow})
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "EVENT_JOURNAL_ERROR", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleEventSSE(w http.ResponseWriter, r *http.Request, params eventHTTPParams) {
	if s.sseStopped() {
		writeAPIError(w, http.StatusServiceUnavailable, "SERVER_SHUTTING_DOWN", "server shutting down")
		return
	}
	store := s.EventJournal()
	if store == nil {
		writeAPIError(w, http.StatusBadGateway, "EVENT_JOURNAL_ERROR", "event journal is not configured")
		return
	}
	streamCtx, cancelStream := s.eventStreamContext(r.Context())
	defer cancelStream()
	wake, unsubscribe := store.Subscribe()
	defer unsubscribe()
	query := EventJournalQuery{Filter: params.filter, Allow: params.allow}
	page, err := store.ListAfter(streamCtx, query)
	if err != nil {
		s.writeEventSnapshotError(w, r, err)
		return
	}
	restoreWrites, ok := s.beginEventSSEStream(w)
	if !ok {
		return
	}
	defer restoreWrites()
	limit := params.filter.Limit
	if limit <= 0 {
		limit = DefaultEventPageLimit
	}
	stream := &eventSSEStream{w: w, store: store, query: query, limit: limit, cursor: params.filter.AfterCursor}
	if !stream.emitPage(page) {
		return
	}
	stream.run(streamCtx, s.sseDone, wake, s.cfg.SSEPollInterval, s.cfg.SSEKeepaliveInterval, len(page.Events) == limit)
}

func (s *Server) writeEventSnapshotError(w http.ResponseWriter, r *http.Request, err error) {
	s.sseMu.Lock()
	stopped := s.sseStopped()
	s.sseMu.Unlock()
	if stopped {
		writeAPIError(w, http.StatusServiceUnavailable, "SERVER_SHUTTING_DOWN", "server shutting down")
		return
	}
	if r.Context().Err() != nil {
		return
	}
	writeAPIError(w, http.StatusBadGateway, "EVENT_JOURNAL_ERROR", err.Error())
}

func (s *Server) beginEventSSEStream(w http.ResponseWriter) (func(), bool) {
	s.sseMu.Lock()
	if s.sseStopped() {
		s.sseMu.Unlock()
		writeAPIError(w, http.StatusServiceUnavailable, "SERVER_SHUTTING_DOWN", "server shutting down")
		return nil, false
	}
	restoreWrites := interruptSSEWrites(w, s.sseDone)
	s.sseMu.Unlock()
	if err := writeEventSSEHeaders(w); err != nil {
		restoreWrites()
		return nil, false
	}
	return restoreWrites, true
}

func (s *Server) eventStreamContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if s == nil || s.sseDone == nil {
		return ctx, cancel
	}
	go func() {
		select {
		case <-s.sseDone:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func interruptSSEWrites(w http.ResponseWriter, shutdown <-chan struct{}) func() {
	if shutdown == nil {
		return func() {}
	}
	rc := http.NewResponseController(w)
	stop := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		select {
		case <-shutdown:
			_ = rc.SetWriteDeadline(time.Now())
		case <-stop:
		}
	}()
	return func() {
		close(stop)
		<-finished
		_ = rc.SetWriteDeadline(time.Time{})
	}
}

func writeEventSSEHeaders(w http.ResponseWriter) error {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	return flushEventSSE(w)
}

func flushEventSSE(w http.ResponseWriter) error {
	if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

type eventSSEStream struct {
	w      http.ResponseWriter
	store  EventJournalStore
	query  EventJournalQuery
	limit  int
	cursor uint64
}

func (s *eventSSEStream) run(
	ctx context.Context,
	srvDone <-chan struct{},
	wake <-chan struct{},
	pollInterval time.Duration,
	keepaliveInterval time.Duration,
	full bool,
) {
	pollTicker := time.NewTicker(pollInterval)
	defer pollTicker.Stop()
	keepaliveTicker := time.NewTicker(keepaliveInterval)
	defer keepaliveTicker.Stop()
	for {
		if !full && !s.waitForNext(ctx, srvDone, wake, pollTicker.C, keepaliveTicker.C) {
			return
		}
		if eventStreamDone(ctx, srvDone) {
			return
		}
		s.query.Filter.AfterCursor = s.cursor
		page, err := s.store.ListAfter(ctx, s.query)
		if err != nil {
			s.handleStreamError(ctx, srvDone, err)
			return
		}
		if !s.emitPage(page) {
			return
		}
		full = len(page.Events) == s.limit
	}
}

func (s *eventSSEStream) waitForNext(
	ctx context.Context,
	srvDone <-chan struct{},
	wake <-chan struct{},
	pollC <-chan time.Time,
	keepaliveC <-chan time.Time,
) bool {
	for {
		select {
		case <-ctx.Done():
			return false
		case <-srvDone:
			return false
		case <-wake:
			return true
		case <-pollC:
			return true
		case <-keepaliveC:
			if !s.writeComment("keepalive") {
				return false
			}
		}
	}
}

func eventStreamDone(ctx context.Context, srvDone <-chan struct{}) bool {
	if ctx.Err() != nil {
		return true
	}
	select {
	case <-srvDone:
		return true
	default:
		return false
	}
}

func (s *eventSSEStream) emitPage(page client.EventPage) bool {
	if page.Gap {
		data, err := json.Marshal(client.EventGap{
			EarliestCursor:       page.EarliestCursor,
			RequestedAfterCursor: s.cursor,
		})
		if err != nil || s.writeFrame("gap", "", string(data)) != nil {
			return false
		}
	}
	for _, event := range page.Events {
		data, err := json.Marshal(event)
		if err != nil {
			return false
		}
		if err := s.writeFrame(event.Type, strconv.FormatUint(event.Cursor, 10), string(data)); err != nil {
			return false
		}
	}
	s.cursor = page.NextCursor
	return true
}

func (s *eventSSEStream) handleStreamError(ctx context.Context, srvDone <-chan struct{}, err error) {
	if eventStreamDone(ctx, srvDone) {
		return
	}
	payload := struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{Code: "EVENT_JOURNAL_ERROR", Message: err.Error()}
	data, marshalErr := json.Marshal(payload)
	if marshalErr != nil {
		return
	}
	_ = s.writeFrame("error", "", string(data))
}

func (s *eventSSEStream) writeFrame(event, id, data string) error {
	var b strings.Builder
	if id != "" {
		fmt.Fprintf(&b, "id: %s\n", id)
	}
	if event != "" {
		fmt.Fprintf(&b, "event: %s\n", event)
	}
	fmt.Fprintf(&b, "data: %s\n\n", data)
	if _, err := io.WriteString(s.w, b.String()); err != nil {
		return err
	}
	return flushEventSSE(s.w)
}

func (s *eventSSEStream) writeComment(text string) bool {
	if _, err := io.WriteString(s.w, ": "+text+"\n\n"); err != nil {
		return false
	}
	return flushEventSSE(s.w) == nil
}
