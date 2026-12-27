package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const maxInteractRequestBodyBytes = 1 << 20

func (s *Server) handleInteractTask(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutateRole(w, r) {
		return
	}
	if !s.requireTaskClient(w) {
		return
	}
	taskID := strings.TrimSpace(chi.URLParam(r, "task_id"))
	var req client.InteractTaskRequest
	if !decodeInteractRequestBody(w, r, &req) {
		return
	}
	if taskID == "" || strings.TrimSpace(req.Method) == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "task_id and method are required")
		return
	}
	inv, ok := s.cfg.Workers.(WorkerInteractInvoker)
	if !ok {
		writeAPIError(w, http.StatusUnprocessableEntity, "UNSUPPORTED_CAPABILITY", "worker does not support interact_task")
		return
	}
	lookup, ok := s.lookupInteractTask(w, r, taskID, req.Generation)
	if !ok {
		return
	}
	wantsSSE := acceptsEventStream(r.Header)
	workerReq := &worker.InteractTaskReq{
		TaskID:        taskID,
		Generation:    lookup.Generation,
		Attempt:       lookup.Attempt,
		LeaseID:       lookup.LeaseID,
		ProcessID:     lookup.ProcessID,
		InteractionID: req.InteractionID,
		Channel:       req.Channel,
		Method:        req.Method,
		Payload:       req.Payload,
		Stream:        wantsSSE,
	}
	if wantsSSE {
		serveInteractSSE(w, r, inv, lookup.AppID, workerReq)
		return
	}
	serveInteractSync(w, r, inv, lookup.AppID, workerReq)
}

func acceptsEventStream(header http.Header) bool {
	for _, value := range header.Values("Accept") {
		if strings.Contains(strings.ToLower(value), "text/event-stream") {
			return true
		}
	}
	return false
}

func decodeInteractRequestBody(w http.ResponseWriter, r *http.Request, dst *client.InteractTaskRequest) bool {
	if r.Body == nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "request body is required")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxInteractRequestBodyBytes)
	trailing, err := decodeInteractJSONStream(r.Body, dst)
	if trailing {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "request body must be a single JSON object")
		return false
	}
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid JSON body")
		return false
	}
	return true
}

func decodeInteractJSONStream(body io.Reader, dst *client.InteractTaskRequest) (trailing bool, err error) {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return false, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return true, err
	}
	return false, nil
}

func (s *Server) lookupInteractTask(
	w http.ResponseWriter,
	r *http.Request,
	taskID string,
	requestedGeneration uint64,
) (*task.GetTaskResp, bool) {
	lookup, err := s.cfg.Tasks.GetTask(r.Context(), &task.GetTaskReq{TaskID: taskID})
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return nil, false
	}
	if lookup == nil || !lookup.Found {
		writeAPIError(w, http.StatusNotFound, "TASK_NOT_FOUND", "task not found")
		return nil, false
	}
	if !s.requireNamespace(w, r, lookup.Spec.Owner.Namespace) {
		return nil, false
	}
	if lookup.Status != model.TaskStatusRunning || lookup.AppID == "" || lookup.LeaseID == "" ||
		(requestedGeneration > 0 && lookup.Generation != requestedGeneration) {
		writeAPIError(w, http.StatusConflict, "TASK_NOT_RUNNING", "task is not running with the requested generation")
		return nil, false
	}
	return lookup, true
}

func serveInteractSync(
	w http.ResponseWriter,
	r *http.Request,
	inv WorkerInteractInvoker,
	appID string,
	req *worker.InteractTaskReq,
) {
	resp, err := inv.InteractTask(r.Context(), appID, req, nil)
	if err != nil {
		writeInteractError(w, err)
		return
	}
	out := client.InteractTaskResponse{}
	if resp != nil {
		out.InteractionID = resp.InteractionID
		out.Events = convertInteractEvents(resp.Events)
		if resp.Terminal != nil {
			terminal := convertInteractEvent(*resp.Terminal)
			out.Terminal = &terminal
		}
	}
	writeJSON(w, http.StatusOK, out)
}

type interactSSEWriter struct {
	w          http.ResponseWriter
	flusher    http.Flusher
	headerSent bool
}

func newInteractSSEWriter(w http.ResponseWriter) *interactSSEWriter {
	flusher, _ := w.(http.Flusher)
	return &interactSSEWriter{w: w, flusher: flusher}
}

func (s *interactSSEWriter) ensureHeaders() {
	if s.headerSent {
		return
	}
	h := s.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	s.w.WriteHeader(http.StatusOK)
	s.headerSent = true
}

func (s *interactSSEWriter) flush() {
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

func (s *interactSSEWriter) writeEvent(event executor.InteractEvent) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	s.ensureHeaders()
	if _, err := fmt.Fprintf(s.w, "event: interact\ndata: %s\n\n", data); err != nil {
		return err
	}
	s.flush()
	return nil
}

func serveInteractSSE(
	w http.ResponseWriter,
	r *http.Request,
	inv WorkerInteractInvoker,
	appID string,
	req *worker.InteractTaskReq,
) {
	writer := newInteractSSEWriter(w)
	interactionID := req.InteractionID
	sawEvent := false
	sawTerminal := false
	writeFailed := false
	_, err := inv.InteractTask(r.Context(), appID, req, func(event executor.InteractEvent) error {
		if interactionID == "" && event.InteractionID != "" {
			interactionID = event.InteractionID
		}
		if sawTerminal {
			return nil
		}
		if writeErr := writer.writeEvent(event); writeErr != nil {
			writeFailed = true
			return writeErr
		}
		sawEvent = true
		if event.Terminal {
			sawTerminal = true
		}
		return nil
	})
	if err == nil {
		if !writer.headerSent {
			writer.ensureHeaders()
			writer.flush()
			return
		}
		if !sawEvent || sawTerminal {
			return
		}
		err = errors.New("nib server: worker interaction stream ended without a terminal event")
	}
	if !writer.headerSent {
		writeInteractError(w, err)
		return
	}
	if r.Context().Err() != nil || sawTerminal || writeFailed {
		return
	}
	terminal := executor.InteractEvent{
		InteractionID: interactionID,
		EventType:     "failed",
		Terminal:      true,
		ErrorCode:     "WORKER_UNAVAILABLE",
		ErrorMessage:  interactErrorMessage(err, "worker interaction failed"),
	}
	_ = writer.writeEvent(terminal)
}

func writeInteractError(w http.ResponseWriter, err error) {
	var statusErr *WorkerHTTPStatusError
	if !errors.As(err, &statusErr) || statusErr == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "WORKER_UNAVAILABLE",
			interactErrorMessage(err, "worker interaction unavailable"))
		return
	}
	if statusErr.Code == "ERR_DIRECT_INVOKE" ||
		statusErr.StatusCode == http.StatusBadGateway ||
		statusErr.StatusCode == http.StatusServiceUnavailable {
		code := "WORKER_UNAVAILABLE"
		if statusErr.Code == "WORKER_STOPPING" {
			code = "WORKER_STOPPING"
		}
		writeAPIError(w, http.StatusServiceUnavailable, code, interactErrorMessage(statusErr, "worker unavailable"))
		return
	}
	switch statusErr.StatusCode {
	case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusGatewayTimeout:
		writeAPIError(w, statusErr.StatusCode, statusErr.Code,
			interactErrorMessage(statusErr, http.StatusText(statusErr.StatusCode)))
	default:
		writeAPIError(w, http.StatusBadGateway, "BAD_GATEWAY",
			interactErrorMessage(statusErr, "worker returned an unexpected error"))
	}
}

func interactErrorMessage(err error, fallback string) string {
	if err != nil {
		if message := strings.TrimSpace(err.Error()); message != "" {
			return message
		}
	}
	return fallback
}

func convertInteractEvents(events []executor.InteractEvent) []client.InteractEvent {
	if len(events) == 0 {
		return nil
	}
	out := make([]client.InteractEvent, 0, len(events))
	for _, event := range events {
		out = append(out, convertInteractEvent(event))
	}
	return out
}

func convertInteractEvent(event executor.InteractEvent) client.InteractEvent {
	out := client.InteractEvent{
		InteractionID: event.InteractionID,
		EventType:     event.EventType,
		Terminal:      event.Terminal,
		ErrorCode:     event.ErrorCode,
		ErrorMessage:  event.ErrorMessage,
	}
	if len(event.PayloadJSON) > 0 {
		out.Payload = append(json.RawMessage(nil), event.PayloadJSON...)
	}
	return out
}
