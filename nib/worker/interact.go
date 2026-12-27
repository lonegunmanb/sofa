package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

// DefaultInteractTurnTimeout bounds one real-time side-channel interaction.
const DefaultInteractTurnTimeout = 10 * time.Minute

type interactEntry struct {
	id        uint64
	channel   string
	exclusive bool
	cancel    context.CancelFunc
}

type interactAdmission struct {
	act           *activeTask
	exec          executor.InteractiveExecutor
	secrets       *secrets.ResolvedSecrets
	interactionID string
	ctx           context.Context
	cancel        context.CancelFunc
	entryID       uint64
}

type interactScrubberKey struct {
	eventType string
	path      string
}

type interactPathSegment struct {
	key   string
	index int
	array bool
}

type interactScrubberEntry struct {
	stream   *secrets.StreamScrubber
	segments []interactPathSegment
}

type interactStreamState struct {
	mu            sync.Mutex
	wr            http.ResponseWriter
	flusher       http.Flusher
	ctx           context.Context
	interactionID string
	sec           *secrets.ResolvedSecrets
	stream        bool
	headerSent    bool
	terminalSeen  bool
	scrubbers     map[interactScrubberKey]*interactScrubberEntry
	events        []executor.InteractEvent
	terminal      *executor.InteractEvent
}

func (w *TaskWorker) handleInteractTask(wr http.ResponseWriter, r *http.Request) {
	var req InteractTaskReq
	if !decodeJSON(wr, r, &req) {
		return
	}
	req.TaskID = strings.TrimSpace(req.TaskID)
	req.Method = strings.TrimSpace(req.Method)
	req.InteractionID = strings.TrimSpace(req.InteractionID)
	if req.InteractionID == "" {
		req.InteractionID = uuid.NewString()
	}
	adm, status, code, message := w.admitInteract(&req)
	if adm == nil {
		writeError(wr, status, code, message)
		return
	}
	defer adm.act.interactWG.Done()
	defer adm.act.finishInteract(adm.entryID)
	defer adm.cancel()
	state := newInteractStreamState(wr, req, adm)
	defer state.clearScrubbers()
	err := adm.exec.Interact(adm.ctx, executor.InteractRequest{
		TaskID:        req.TaskID,
		LeaseID:       req.LeaseID,
		InteractionID: adm.interactionID,
		Channel:       req.Channel,
		Method:        req.Method,
		PayloadJSON:   append([]byte(nil), req.Payload...),
	}, state.emit)
	finishInteractResponse(wr, state, err)
}

func (w *TaskWorker) admitInteract(req *InteractTaskReq) (*interactAdmission, int, string, string) {
	w.mu.Lock()
	if w.stopping || w.stateMachine == nil {
		w.mu.Unlock()
		return nil, http.StatusServiceUnavailable, "WORKER_STOPPING", "worker is stopping"
	}
	if req.ProcessID != "" && req.ProcessID != w.processID {
		w.mu.Unlock()
		return nil, http.StatusConflict, "STALE_PROCESS", "process_id does not match"
	}
	if req.TaskID == "" || req.Method == "" {
		w.mu.Unlock()
		return nil, http.StatusBadRequest, "INVALID_INPUT", "task_id and method are required"
	}
	act := w.findActiveTaskLocked(req.TaskID)
	if act == nil || act.phase != domain.PhaseRunning || act.fenced || !interactLeaseMatches(act, req) {
		w.mu.Unlock()
		return nil, http.StatusConflict, "TASK_NOT_RUNNING", "task is not running with the requested lease"
	}
	exec, ok := act.exec.(executor.InteractiveExecutor)
	if !ok {
		w.mu.Unlock()
		return nil, http.StatusUnprocessableEntity, "UNSUPPORTED_CAPABILITY", executor.ErrUnsupportedCapability.Error()
	}
	act.interactWG.Add(1)
	adm, status, code, message := w.registerInteractLocked(act, exec, req)
	w.mu.Unlock()
	if adm == nil {
		act.interactWG.Done()
	}
	return adm, status, code, message
}

func (w *TaskWorker) findActiveTaskLocked(taskID string) *activeTask {
	keys := make([]string, 0, len(w.active))
	for key := range w.active {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		act := w.active[key]
		if act != nil && act.assign.TaskID == taskID {
			return act
		}
	}
	return nil
}

func interactLeaseMatches(act *activeTask, req *InteractTaskReq) bool {
	return act.assign.Generation == req.Generation &&
		act.assign.Attempt == req.Attempt &&
		act.assign.LeaseID == req.LeaseID
}

func normalizeInteractChannel(channel string) string {
	normalized := strings.ToLower(strings.TrimSpace(channel))
	if normalized == "" {
		return "_default"
	}
	return normalized
}

func (w *TaskWorker) registerInteractLocked(
	act *activeTask,
	exec executor.InteractiveExecutor,
	req *InteractTaskReq,
) (*interactAdmission, int, string, string) {
	channel := normalizeInteractChannel(req.Channel)
	exclusive := req.Method != "get" && req.Method != "reset"
	act.interactMu.Lock()
	if req.Method == "reset" {
		act.cancelInteractsLocked(channel, strings.TrimSpace(req.Channel) == "")
	}
	if exclusive && act.channelBusyLocked(channel) {
		act.interactMu.Unlock()
		return nil, http.StatusConflict, "INTERACT_BUSY", "interaction channel is busy"
	}
	ctx, cancel := context.WithTimeout(act.ctx, DefaultInteractTurnTimeout)
	act.interactSeq++
	entry := &interactEntry{
		id:        act.interactSeq,
		channel:   channel,
		exclusive: exclusive,
		cancel:    cancel,
	}
	if act.interacts == nil {
		act.interacts = make(map[uint64]*interactEntry)
	}
	act.interacts[entry.id] = entry
	act.interactMu.Unlock()
	return &interactAdmission{
		act:           act,
		exec:          exec,
		secrets:       act.secrets,
		interactionID: req.InteractionID,
		ctx:           ctx,
		cancel:        cancel,
		entryID:       entry.id,
	}, 0, "", ""
}

func (a *activeTask) cancelInteractsLocked(channel string, all bool) {
	for _, entry := range a.interacts {
		if entry == nil || entry.cancel == nil {
			continue
		}
		if all || entry.channel == channel {
			entry.cancel()
		}
	}
}

func (a *activeTask) channelBusyLocked(channel string) bool {
	for _, entry := range a.interacts {
		if entry != nil && entry.exclusive && entry.channel == channel {
			return true
		}
	}
	return false
}

func (a *activeTask) cancelInteracts() {
	if a == nil {
		return
	}
	a.interactMu.Lock()
	a.cancelInteractsLocked("", true)
	a.interactMu.Unlock()
}

func (a *activeTask) cancelAndWaitInteracts() {
	if a == nil {
		return
	}
	a.cancelInteracts()
	a.interactWG.Wait()
}

func (a *activeTask) finishInteract(id uint64) {
	if a == nil {
		return
	}
	a.interactMu.Lock()
	delete(a.interacts, id)
	a.interactMu.Unlock()
}

func newInteractStreamState(wr http.ResponseWriter, req InteractTaskReq, adm *interactAdmission) *interactStreamState {
	flusher, _ := wr.(http.Flusher)
	return &interactStreamState{
		wr:            wr,
		flusher:       flusher,
		ctx:           adm.ctx,
		interactionID: adm.interactionID,
		sec:           adm.secrets,
		stream:        req.Stream,
		scrubbers:     make(map[interactScrubberKey]*interactScrubberEntry),
		events:        make([]executor.InteractEvent, 0),
	}
}

func finishInteractResponse(wr http.ResponseWriter, state *interactStreamState, err error) {
	if state.terminalSeen {
		if !state.stream && state.terminal != nil {
			writeJSON(wr, http.StatusOK, InteractTaskResp{
				InteractionID: state.interactionID,
				Events:        state.events,
				Terminal:      state.terminal,
			})
		}
		return
	}
	if err != nil {
		state.handleInteractError(wr, err)
		return
	}
	state.finishWithoutError(wr)
}

func (s *interactStreamState) emit(event executor.InteractEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminalSeen {
		return nil
	}
	if event.InteractionID == "" {
		event.InteractionID = s.interactionID
	}
	event.ErrorMessage = s.scrubStringLocked(event.ErrorMessage)
	if event.Terminal {
		for _, tail := range s.flushScrubbersLocked() {
			if err := s.emitNonTerminalLocked(tail); err != nil {
				return err
			}
		}
		event.PayloadJSON = s.scrubDiscretePayloadLocked(event.PayloadJSON)
		if s.stream {
			if err := s.writeEventLocked(event); err != nil {
				return err
			}
		} else {
			copied := cloneInteractEvent(event)
			s.terminal = &copied
		}
		s.terminalSeen = true
		return nil
	}
	event.PayloadJSON = s.scrubEventPayloadLocked(event.EventType, event.PayloadJSON)
	return s.emitNonTerminalLocked(event)
}

func (s *interactStreamState) emitNonTerminalLocked(event executor.InteractEvent) error {
	if s.stream {
		return s.writeEventLocked(event)
	}
	s.events = append(s.events, cloneInteractEvent(event))
	return nil
}

func cloneInteractEvent(event executor.InteractEvent) executor.InteractEvent {
	event.PayloadJSON = append([]byte(nil), event.PayloadJSON...)
	return event
}

func (s *interactStreamState) scrubEventPayloadLocked(eventType string, raw []byte) []byte {
	if eventType == "delta" || eventType == "reasoning_delta" {
		return s.scrubDeltaPayloadLocked(eventType, raw)
	}
	return s.scrubDiscretePayloadLocked(raw)
}

func (s *interactStreamState) scrubDeltaPayloadLocked(eventType string, raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	if !json.Valid(raw) {
		return s.scrubDiscretePayloadLocked(raw)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return s.scrubDiscretePayloadLocked(raw)
	}
	walked := s.scrubDeltaValueLocked(eventType, nil, value, false)
	encoded, err := json.Marshal(walked)
	if err != nil {
		return s.scrubDiscretePayloadLocked(raw)
	}
	return encoded
}

func (s *interactStreamState) scrubDeltaValueLocked(
	eventType string,
	path []interactPathSegment,
	value any,
	allowStream bool,
) any {
	switch typed := value.(type) {
	case string:
		if allowStream {
			return s.scrubberLocked(eventType, path).Write([]byte(typed))
		}
		return s.scrubStringLocked(typed)
	case []any:
		for index := range typed {
			childPath := extendInteractPath(path, interactPathSegment{index: index, array: true})
			typed[index] = s.scrubDeltaValueLocked(eventType, childPath, typed[index], allowStream)
		}
		return typed
	case map[string]any:
		return s.scrubDeltaObjectLocked(eventType, path, typed)
	default:
		return value
	}
}

func (s *interactStreamState) scrubDeltaObjectLocked(
	eventType string,
	path []interactPathSegment,
	object map[string]any,
) map[string]any {
	out := make(map[string]any, len(object))
	for key, item := range object {
		childPath := extendInteractPath(path, interactPathSegment{key: key})
		out[s.scrubStringLocked(key)] = s.scrubDeltaValueLocked(
			eventType,
			childPath,
			item,
			isInteractStreamLeaf(key),
		)
	}
	return out
}

func extendInteractPath(path []interactPathSegment, segment interactPathSegment) []interactPathSegment {
	extended := make([]interactPathSegment, len(path)+1)
	copy(extended, path)
	extended[len(path)] = segment
	return extended
}

func isInteractStreamLeaf(field string) bool {
	switch field {
	case "text", "delta", "content", "message":
		return true
	default:
		return false
	}
}

func interactPathKey(path []interactPathSegment) string {
	var builder strings.Builder
	for index, segment := range path {
		if segment.array {
			builder.WriteByte('[')
			builder.WriteString(strconv.Itoa(segment.index))
			builder.WriteByte(']')
			continue
		}
		if index > 0 {
			builder.WriteByte('.')
		}
		builder.WriteString(strconv.Quote(segment.key))
	}
	return builder.String()
}

func (s *interactStreamState) scrubberLocked(
	eventType string,
	path []interactPathSegment,
) *secrets.StreamScrubber {
	key := interactScrubberKey{eventType: eventType, path: interactPathKey(path)}
	if entry, ok := s.scrubbers[key]; ok {
		return entry.stream
	}
	entry := &interactScrubberEntry{
		stream:   s.sec.StrictStream(),
		segments: append([]interactPathSegment(nil), path...),
	}
	s.scrubbers[key] = entry
	return entry.stream
}

func (s *interactStreamState) flushScrubbersLocked() []executor.InteractEvent {
	if len(s.scrubbers) == 0 {
		return nil
	}
	keys := make([]interactScrubberKey, 0, len(s.scrubbers))
	for key := range s.scrubbers {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].eventType != keys[j].eventType {
			return keys[i].eventType < keys[j].eventType
		}
		return keys[i].path < keys[j].path
	})
	var tails []executor.InteractEvent
	for _, key := range keys {
		entry := s.scrubbers[key]
		if entry == nil || entry.stream == nil {
			continue
		}
		tail := entry.stream.Flush()
		if tail == "" {
			continue
		}
		tails = append(tails, executor.InteractEvent{
			InteractionID: s.interactionID,
			EventType:     key.eventType,
			PayloadJSON:   s.buildFlushPayloadLocked(entry.segments, tail),
		})
	}
	return tails
}

func (s *interactStreamState) buildFlushPayloadLocked(
	segments []interactPathSegment,
	tail string,
) json.RawMessage {
	var value any = tail
	for index := len(segments) - 1; index >= 0; index-- {
		segment := segments[index]
		if segment.array {
			itemIndex := min(max(segment.index, 0), maxTailSliceIndex)
			items := make([]any, itemIndex+1)
			items[itemIndex] = value
			value = items
			continue
		}
		value = map[string]any{s.scrubStringLocked(segment.key): value}
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`null`)
	}
	return payload
}

func (s *interactStreamState) scrubDiscretePayloadLocked(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	if json.Valid(raw) {
		scrubbed := s.sec.ScrubJSON(raw)
		if json.Valid(scrubbed) {
			return scrubbed
		}
		encoded, err := json.Marshal(string(scrubbed))
		if err == nil {
			return encoded
		}
		return []byte("null")
	}
	encoded, err := json.Marshal(s.scrubStringLocked(string(raw)))
	if err != nil {
		return []byte("null")
	}
	return encoded
}

func (s *interactStreamState) scrubStringLocked(value string) string {
	if s.sec != nil {
		value = s.sec.ScrubStrict(value)
	}
	return strings.ToValidUTF8(value, "\uFFFD")
}

func (s *interactStreamState) writeEventLocked(event executor.InteractEvent) error {
	line, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if !s.headerSent {
		s.wr.Header().Set("Content-Type", "application/x-ndjson")
		s.wr.WriteHeader(http.StatusOK)
		s.headerSent = true
	}
	if _, err := s.wr.Write(append(line, '\n')); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

func (s *interactStreamState) clearScrubbers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range s.scrubbers {
		if entry != nil && entry.stream != nil {
			entry.stream.Clear()
		}
	}
}

func (s *interactStreamState) handleInteractError(wr http.ResponseWriter, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream && s.headerSent {
		for _, tail := range s.flushScrubbersLocked() {
			_ = s.writeEventLocked(tail)
		}
		_ = s.writeEventLocked(executor.InteractEvent{
			InteractionID: s.interactionID,
			EventType:     "failed",
			Terminal:      true,
			ErrorCode:     s.syntheticErrorCodeLocked(err),
			ErrorMessage:  s.errorMessageLocked(err),
		})
		return
	}
	status, code, message := s.preHeaderErrorLocked(err)
	writeError(wr, status, code, message)
}

func (s *interactStreamState) syntheticErrorCodeLocked(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || (s.ctx != nil && errors.Is(s.ctx.Err(), context.DeadlineExceeded)) {
		return "INTERACT_TIMEOUT"
	}
	return "INTERNAL"
}

func (s *interactStreamState) errorMessageLocked(err error) string {
	message := ""
	if err != nil {
		message = s.scrubStringLocked(err.Error())
	}
	if strings.TrimSpace(message) == "" {
		return "interaction failed"
	}
	return message
}

func (s *interactStreamState) preHeaderErrorLocked(err error) (int, string, string) {
	if errors.Is(err, executor.ErrUnsupportedCapability) {
		return http.StatusUnprocessableEntity, "UNSUPPORTED_CAPABILITY", executor.ErrUnsupportedCapability.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) || (s.ctx != nil && errors.Is(s.ctx.Err(), context.DeadlineExceeded)) {
		return http.StatusGatewayTimeout, "INTERACT_TIMEOUT", "interaction timed out"
	}
	return http.StatusInternalServerError, "INTERNAL", s.errorMessageLocked(err)
}

func (s *interactStreamState) finishWithoutError(wr http.ResponseWriter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tail := range s.flushScrubbersLocked() {
		if s.stream {
			_ = s.writeEventLocked(tail)
		} else {
			s.events = append(s.events, tail)
		}
	}
	terminal := executor.InteractEvent{
		InteractionID: s.interactionID,
		EventType:     "failed",
		Terminal:      true,
		ErrorCode:     "INTERNAL",
		ErrorMessage:  "interaction ended without terminal event",
	}
	if s.stream {
		_ = s.writeEventLocked(terminal)
		return
	}
	s.terminal = &terminal
	writeJSON(wr, http.StatusOK, InteractTaskResp{
		InteractionID: s.interactionID,
		Events:        s.events,
		Terminal:      s.terminal,
	})
}
