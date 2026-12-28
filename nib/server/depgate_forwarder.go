package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	depGateQueueCapacity        = 1024
	depGateResidentCapacity     = depGateQueueCapacity + 1
	depGateSpoolMaxRecord       = 16 << 20
	depGateRetryInterval        = 20 * time.Millisecond
	depGateStopDrainMaxAttempts = 50
)

var errUpstreamNotFound = errors.New("nib server: upstream task not found")
var errPendingGateAction = errors.New("nib server: dependency gate action is pending")

type depGateEventKind uint8

const (
	depGateEventTerminal depGateEventKind = iota + 1
	depGateEventReadiness
)

type depGateEvent struct {
	kind      depGateEventKind
	owner     model.OwnerRef
	receipt   task.TerminalReceipt
	readiness task.ReadinessChangedPayload
}

type depGateSpoolRecord struct {
	Kind      depGateEventKind             `json:"kind"`
	Owner     model.OwnerRef               `json:"owner"`
	Receipt   task.TerminalReceipt         `json:"receipt"`
	Readiness task.ReadinessChangedPayload `json:"readiness"`
}

// depGateSpool is an acknowledged, length-prefixed overflow spool outside the
// resident event queue. Records are removed only after successful processing.
type depGateSpool struct {
	file        *os.File
	path        string
	readOffset  int64
	writeOffset int64
	pending     int
}

// depGateSpoolDirs returns candidate directories for the overflow spool in
// preference order. The first entry honors os.TempDir()/TMPDIR; the remaining
// entries keep committed receipts replayable when the temp mount is missing,
// read-only, or full.
func depGateSpoolDirs() []string {
	dirs := []string{""}
	for _, resolve := range []func() (string, error){os.UserCacheDir, os.UserHomeDir} {
		dir, err := resolve()
		if err != nil || dir == "" {
			continue
		}
		dirs = append(dirs, dir)
	}
	return dirs
}

func newDepGateSpool() (*depGateSpool, error) {
	var lastErr error
	for _, dir := range depGateSpoolDirs() {
		if dir != "" {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				lastErr = err
				continue
			}
		}
		file, err := os.CreateTemp(dir, "nib-depgate-*.spool")
		if err == nil {
			return &depGateSpool{file: file, path: file.Name()}, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("nib server: no dependency gate spool directory available")
	}
	return nil, lastErr
}

func (p *depGateSpool) reopen() error {
	if p.file != nil {
		_ = p.file.Close()
		p.file = nil
	}
	file, err := os.OpenFile(p.path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	p.file = file
	return nil
}

func (p *depGateSpool) writeAt(buf []byte, offset int64) error {
	if p.file == nil {
		if err := p.reopen(); err != nil {
			return err
		}
	}
	_, err := p.file.WriteAt(buf, offset)
	if err == nil || !errors.Is(err, os.ErrClosed) {
		return err
	}
	if reopenErr := p.reopen(); reopenErr != nil {
		return err
	}
	_, err = p.file.WriteAt(buf, offset)
	return err
}

func (p *depGateSpool) readAt(buf []byte, offset int64) error {
	if p.file == nil {
		if err := p.reopen(); err != nil {
			return err
		}
	}
	_, err := p.file.ReadAt(buf, offset)
	if err == nil || !errors.Is(err, os.ErrClosed) {
		return err
	}
	if reopenErr := p.reopen(); reopenErr != nil {
		return err
	}
	_, err = p.file.ReadAt(buf, offset)
	return err
}

func (p *depGateSpool) truncate() error {
	if p.file == nil {
		if err := p.reopen(); err != nil {
			return err
		}
	}
	err := p.file.Truncate(0)
	if err == nil || !errors.Is(err, os.ErrClosed) {
		return err
	}
	if reopenErr := p.reopen(); reopenErr != nil {
		return err
	}
	return p.file.Truncate(0)
}

func (p *depGateSpool) append(ev depGateEvent) error {
	raw, err := json.Marshal(depGateSpoolRecord{
		Kind:      ev.kind,
		Owner:     ev.owner,
		Receipt:   ev.receipt,
		Readiness: ev.readiness,
	})
	if err != nil {
		return err
	}
	if len(raw) > depGateSpoolMaxRecord {
		return fmt.Errorf("nib server: dependency gate spool record too large: %d", len(raw))
	}
	frame := make([]byte, 4+len(raw))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(raw))) //nolint:gosec // G115: bounded by depGateSpoolMaxRecord above
	copy(frame[4:], raw)
	if err := p.writeAt(frame, p.writeOffset); err != nil {
		return err
	}
	p.writeOffset += int64(len(frame))
	p.pending++
	return nil
}

func (p *depGateSpool) peek() (depGateEvent, bool, error) {
	if p.pending == 0 {
		return depGateEvent{}, false, nil
	}
	var header [4]byte
	if err := p.readAt(header[:], p.readOffset); err != nil {
		return depGateEvent{}, false, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || size > depGateSpoolMaxRecord {
		return depGateEvent{}, false, fmt.Errorf("nib server: invalid dependency gate spool record size %d", size)
	}
	raw := make([]byte, size)
	if err := p.readAt(raw, p.readOffset+4); err != nil {
		return depGateEvent{}, false, err
	}
	var record depGateSpoolRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return depGateEvent{}, false, err
	}
	return depGateEvent{
		kind:      record.Kind,
		owner:     record.Owner,
		receipt:   record.Receipt,
		readiness: record.Readiness,
	}, true, nil
}

func (p *depGateSpool) ack() error {
	if p.pending == 0 {
		return nil
	}
	var header [4]byte
	if err := p.readAt(header[:], p.readOffset); err != nil {
		return err
	}
	p.readOffset += 4 + int64(binary.BigEndian.Uint32(header[:]))
	p.pending--
	if p.pending == 0 {
		p.readOffset = 0
		p.writeOffset = 0
		return p.truncate()
	}
	return nil
}

func (p *depGateSpool) close() {
	if p == nil {
		return
	}
	if p.file != nil {
		_ = p.file.Close()
		p.file = nil
	}
	if p.path != "" {
		_ = os.Remove(p.path)
	}
}

type readyWitnessKey struct {
	namespace  string
	taskID     string
	generation uint64
}

type pendingGateAction struct {
	namespace string
	action    depgate.GateAction
}

type gateActionKey struct {
	namespace  string
	kind       string
	taskID     string
	generation uint64
}

func (p pendingGateAction) key() gateActionKey {
	return gateActionKey{
		namespace:  p.namespace,
		kind:       p.action.Kind,
		taskID:     p.action.DownstreamTaskID,
		generation: p.action.Generation,
	}
}

// TaskTerminalNotifier returns the dependency-gate terminal forwarder hook.
func (s *Server) TaskTerminalNotifier() gentask.TerminalNotifier {
	if s == nil || s.cfg.DepGate == nil {
		return nil
	}
	return func(receipt task.TerminalReceipt, owner model.OwnerRef) {
		if strings.TrimSpace(owner.Namespace) == "" {
			return
		}
		s.enqueueDepGateEvent(depGateEvent{
			kind:    depGateEventTerminal,
			owner:   owner,
			receipt: receipt,
		})
	}
}

// TaskReadinessNotifier returns the dependency-gate readiness forwarder hook.
func (s *Server) TaskReadinessNotifier() gentask.ReadinessNotifier {
	if s == nil || s.cfg.DepGate == nil {
		return nil
	}
	return func(payload task.ReadinessChangedPayload) {
		if strings.TrimSpace(payload.Owner.Namespace) == "" {
			return
		}
		if payload.Ready {
			s.recordReadinessWitness(payload.Owner.Namespace, payload)
		}
		s.enqueueDepGateEvent(depGateEvent{
			kind:      depGateEventReadiness,
			owner:     payload.Owner,
			readiness: payload,
		})
	}
}

func (s *Server) recordReadinessWitness(namespace string, payload task.ReadinessChangedPayload) {
	if s == nil || namespace == "" || payload.TaskID == "" || !payload.Ready {
		return
	}
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	if s.gateStopped {
		return
	}
	if s.gateReadyWitness == nil {
		s.gateReadyWitness = make(map[readyWitnessKey]struct{})
	}
	s.gateReadyWitness[readyWitnessKey{
		namespace:  namespace,
		taskID:     payload.TaskID,
		generation: payload.Generation,
	}] = struct{}{}
}

func (s *Server) hasReadinessWitness(namespace, taskID string, generation uint64) bool {
	if s == nil {
		return false
	}
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	_, ok := s.gateReadyWitness[readyWitnessKey{
		namespace:  namespace,
		taskID:     taskID,
		generation: generation,
	}]
	return ok
}

func (s *Server) enqueueDepGateEvent(ev depGateEvent) {
	if s == nil || s.cfg.DepGate == nil {
		return
	}
	s.gateMu.Lock()
	if s.gateStopped {
		s.gateMu.Unlock()
		return
	}
	s.startDepGateForwarderLocked()
	s.appendDepGateEventLocked(ev)
	queue := s.gateQueue
	s.gateMu.Unlock()
	select {
	case queue <- struct{}{}:
	default:
	}
}

func (s *Server) appendDepGateEventLocked(ev depGateEvent) {
	if s.gateSpool == nil {
		if len(s.gateEvents) < s.residentEventLimitLocked() {
			s.gateEvents = append(s.gateEvents, ev)
			return
		}
		spool, err := newDepGateSpool()
		if err != nil {
			s.appendResidentOverflowLocked(ev)
			return
		}
		s.gateSpool = spool
	}
	if s.gateSpool.pending == 0 && len(s.gateEvents) < s.residentEventLimitLocked() {
		s.gateEvents = append(s.gateEvents, ev)
		return
	}
	if err := s.gateSpool.append(ev); err != nil {
		s.appendResidentOverflowLocked(ev)
	}
}

// residentEventLimitLocked keeps at most 1,024 queued receipts plus the one
// in-flight receipt. When the in-flight receipt is read from the spool it is
// not resident, so the resident queue may hold at most 1,024 queued receipts.
func (s *Server) residentEventLimitLocked() int {
	if s.gateInFlight == depGateSourceSpool {
		return depGateQueueCapacity
	}
	return depGateResidentCapacity
}

// appendResidentOverflowLocked retains a receipt whose spool creation or write
// failed without growing memory past the resident bound. The in-flight head is
// preserved; when every durable spill location is unavailable, the oldest
// queued receipt is evicted so the newest receipt remains replayable.
func (s *Server) appendResidentOverflowLocked(ev depGateEvent) {
	limit := s.residentEventLimitLocked()
	if len(s.gateEvents) < limit {
		s.gateEvents = append(s.gateEvents, ev)
		return
	}
	if limit == 0 {
		return
	}
	first := 0
	if s.gateInFlight == depGateSourceResident {
		first = 1
	}
	if first >= len(s.gateEvents) {
		first = len(s.gateEvents) - 1
	}
	copy(s.gateEvents[first:], s.gateEvents[first+1:])
	s.gateEvents[len(s.gateEvents)-1] = ev
}

func (s *Server) startDepGateForwarderLocked() {
	if s.gateStarted {
		return
	}
	gateCtx, gateCancel := context.WithCancel(context.Background())
	s.gateQueue = make(chan struct{}, 1)
	s.gateStopCh = make(chan struct{})
	s.gateDone = make(chan struct{})
	s.gateCancel = gateCancel
	s.gateStarted = true
	go s.runDepGateForwarder(gateCtx, s.gateQueue, s.gateStopCh, s.gateDone)
}

func (s *Server) runDepGateForwarder(
	ctx context.Context,
	queue <-chan struct{},
	stop <-chan struct{},
	done chan struct{},
) {
	defer close(done)
	defer s.closeDepGateSpool()
	retry := time.NewTimer(time.Hour)
	stopDepGateTimer(retry)
	defer retry.Stop()
	for {
		select {
		case <-stop:
			s.drainDepGateUntilIdle(s.depGateDrainContext())
			return
		case <-queue:
		case <-retry.C:
		}
		err := s.drainDepGateOnce(ctx)
		if err != nil || s.hasPendingDepGateWork() {
			resetDepGateTimer(retry, depGateRetryInterval)
		} else {
			stopDepGateTimer(retry)
		}
	}
}

func (s *Server) closeDepGateSpool() {
	s.gateMu.Lock()
	spool := s.gateSpool
	s.gateSpool = nil
	s.gateInFlight = 0
	s.gateMu.Unlock()
	spool.close()
}

func resetDepGateTimer(timer *time.Timer, delay time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(delay)
}

func stopDepGateTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}

func (s *Server) drainDepGateOnce(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ev, source, ok, err := s.peekDepGateEvent()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if err := s.processDepGateEvent(ctx, ev); err != nil {
			return err
		}
		if err := s.ackDepGateEvent(source); err != nil {
			return err
		}
	}
	_, err := s.redrivePendingGateActions(ctx, "", nil)
	return err
}

func (s *Server) drainDepGateUntilIdle(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	attempts := 0
	for {
		if ctx.Err() != nil || !s.hasPendingDepGateWork() {
			return
		}
		_ = s.drainDepGateOnce(ctx)
		if !s.hasPendingDepGateWork() {
			return
		}
		attempts++
		if _, hasDeadline := ctx.Deadline(); !hasDeadline && attempts >= depGateStopDrainMaxAttempts {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(depGateRetryInterval):
		}
	}
}

func (s *Server) depGateDrainContext() context.Context {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	if s.gateDrainCtx != nil {
		return s.gateDrainCtx
	}
	return context.Background()
}

func (s *Server) stopDepGateForwarder(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.gateMu.Lock()
	s.gateStopped = true
	if !s.gateStarted {
		s.gateMu.Unlock()
		return nil
	}
	if !s.gateClosed {
		s.gateClosed = true
		s.gateDrainCtx = ctx
		close(s.gateStopCh)
	}
	cancel := s.gateCancel
	done := s.gateDone
	s.gateMu.Unlock()
	select {
	case <-done:
		if cancel != nil {
			cancel()
		}
		return nil
	case <-ctx.Done():
		if cancel != nil {
			cancel()
		}
		return ctx.Err()
	}
}

type depGateEventSource uint8

const (
	depGateSourceResident depGateEventSource = iota + 1
	depGateSourceSpool
)

func (s *Server) peekDepGateEvent() (depGateEvent, depGateEventSource, bool, error) {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	s.gateInFlight = 0
	if len(s.gateEvents) > 0 {
		s.gateInFlight = depGateSourceResident
		return s.gateEvents[0], depGateSourceResident, true, nil
	}
	if s.gateSpool != nil && s.gateSpool.pending > 0 {
		s.gateInFlight = depGateSourceSpool
		ev, ok, err := s.gateSpool.peek()
		if err != nil || !ok {
			if err == nil {
				s.gateInFlight = 0
			}
			return ev, depGateSourceSpool, ok, err
		}
		return ev, depGateSourceSpool, ok, err
	}
	return depGateEvent{}, 0, false, nil
}

func (s *Server) ackDepGateEvent(source depGateEventSource) error {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	switch source {
	case depGateSourceResident:
		if len(s.gateEvents) > 0 {
			s.gateEvents[0] = depGateEvent{}
			s.gateEvents = s.gateEvents[1:]
		}
		s.gateInFlight = 0
		return nil
	case depGateSourceSpool:
		if s.gateSpool != nil && s.gateSpool.pending > 0 {
			if err := s.gateSpool.ack(); err != nil {
				return err
			}
		}
		s.gateInFlight = 0
		return nil
	default:
		s.gateInFlight = 0
		return nil
	}
}

func (s *Server) hasPendingDepGateWork() bool {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	return len(s.gateEvents) > 0 ||
		(s.gateSpool != nil && s.gateSpool.pending > 0) ||
		len(s.gatePendingActions) > 0
}

func (s *Server) processDepGateEvent(ctx context.Context, ev depGateEvent) error {
	namespace, snapshots, ok := s.depGateEventSnapshots(ev)
	if !ok {
		return nil
	}
	actions, err := s.evaluateUpstreams(ctx, namespace, snapshots)
	if err != nil {
		return err
	}
	_, _ = s.applyGateActions(ctx, namespace, actions, nil)
	return nil
}

func (s *Server) depGateEventSnapshots(ev depGateEvent) (string, []depgate.UpstreamSnapshot, bool) {
	switch ev.kind {
	case depGateEventTerminal:
		namespace := ev.owner.Namespace
		if strings.TrimSpace(namespace) == "" {
			return "", nil, false
		}
		snapshot := depgate.UpstreamSnapshot{
			TaskID:     ev.receipt.TaskID,
			Generation: ev.receipt.Generation,
			Status:     ev.receipt.Status,
			Ready:      false,
			Reason:     firstNonEmpty(ev.receipt.ErrorMessage, ev.receipt.TerminationReason),
		}
		return namespace, s.snapshotsWithReadinessWitness(namespace, snapshot), true
	case depGateEventReadiness:
		namespace := ev.readiness.Owner.Namespace
		if strings.TrimSpace(namespace) == "" {
			return "", nil, false
		}
		if ev.readiness.Ready {
			s.recordReadinessWitness(namespace, ev.readiness)
		}
		snapshot := depgate.UpstreamSnapshot{
			TaskID:     ev.readiness.TaskID,
			Generation: ev.readiness.Generation,
			Status:     model.TaskStatusRunning,
			Ready:      ev.readiness.Ready,
		}
		return namespace, []depgate.UpstreamSnapshot{snapshot}, true
	default:
		return "", nil, false
	}
}

func (s *Server) snapshotsWithReadinessWitness(
	namespace string,
	snapshot depgate.UpstreamSnapshot,
) []depgate.UpstreamSnapshot {
	if !snapshot.Status.IsTerminal() || !s.hasReadinessWitness(namespace, snapshot.TaskID, snapshot.Generation) {
		return []depgate.UpstreamSnapshot{snapshot}
	}
	ready := depgate.UpstreamSnapshot{
		TaskID:     snapshot.TaskID,
		Generation: snapshot.Generation,
		Status:     model.TaskStatusRunning,
		Ready:      true,
	}
	return []depgate.UpstreamSnapshot{ready, snapshot}
}

func (s *Server) evaluateUpstreams(
	ctx context.Context,
	namespace string,
	snapshots []depgate.UpstreamSnapshot,
) ([]depgate.GateAction, error) {
	if s.cfg.DepGate == nil || len(snapshots) == 0 {
		return nil, nil
	}
	resp, err := s.cfg.DepGate.EvaluateUpstream(ctx, &depgate.EvaluateUpstreamReq{
		Namespace:  namespace,
		Snapshots:  snapshots,
		ObservedAt: s.now(),
	})
	if err != nil {
		return nil, err
	}
	if resp == nil || !resp.Accepted {
		return nil, nil
	}
	return resp.Actions, nil
}

func (s *Server) applyGateActions(
	ctx context.Context,
	namespace string,
	actions []depgate.GateAction,
	relevant map[string]struct{},
) (map[string]model.TaskStatus, error) {
	s.gateActionMu.Lock()
	defer s.gateActionMu.Unlock()
	s.addPendingGateActions(namespace, actions)
	deps, ok := s.cfg.Tasks.(TaskDepsClient)
	if !ok || deps == nil {
		return map[string]model.TaskStatus{}, errors.New("nib server: task client does not support dependency transitions")
	}
	return s.applyPendingActionsLocked(ctx, deps, namespace, relevant)
}

func (s *Server) redrivePendingGateActions(
	ctx context.Context,
	namespace string,
	relevant map[string]struct{},
) (map[string]model.TaskStatus, error) {
	s.gateActionMu.Lock()
	defer s.gateActionMu.Unlock()
	if !s.hasPendingActions(namespace) {
		return map[string]model.TaskStatus{}, nil
	}
	deps, ok := s.cfg.Tasks.(TaskDepsClient)
	if !ok || deps == nil {
		return map[string]model.TaskStatus{}, errors.New("nib server: task client does not support dependency transitions")
	}
	return s.applyPendingActionsLocked(ctx, deps, namespace, relevant)
}

func (s *Server) addPendingGateActions(namespace string, actions []depgate.GateAction) {
	if len(actions) == 0 {
		return
	}
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	existing := make(map[gateActionKey]struct{}, len(s.gatePendingActions))
	for _, pending := range s.gatePendingActions {
		existing[pending.key()] = struct{}{}
	}
	for _, action := range actions {
		pending := pendingGateAction{namespace: namespace, action: action}
		key := pending.key()
		if _, ok := existing[key]; ok {
			continue
		}
		existing[key] = struct{}{}
		s.gatePendingActions = append(s.gatePendingActions, pending)
	}
}

func (s *Server) pendingActionNamespaces(filter string) []string {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	if filter != "" {
		for _, pending := range s.gatePendingActions {
			if pending.namespace == filter {
				return []string{filter}
			}
		}
		return nil
	}
	seen := make(map[string]struct{})
	for _, pending := range s.gatePendingActions {
		seen[pending.namespace] = struct{}{}
	}
	namespaces := make([]string, 0, len(seen))
	for namespace := range seen {
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)
	return namespaces
}

func (s *Server) pendingActionsForNamespace(namespace, kind string) []pendingGateAction {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	out := make([]pendingGateAction, 0)
	for _, pending := range s.gatePendingActions {
		if pending.namespace == namespace && pending.action.Kind == kind {
			out = append(out, pending)
		}
	}
	return out
}

func (s *Server) pendingFailActionsByTask(namespace string) map[string]gateActionKey {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	out := make(map[string]gateActionKey)
	for _, pending := range s.gatePendingActions {
		if pending.namespace == namespace && pending.action.Kind == depgate.ActionKindFail {
			out[pending.action.DownstreamTaskID] = pending.key()
		}
	}
	return out
}

func (s *Server) hasPendingActions(namespace string) bool {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	if namespace == "" {
		return len(s.gatePendingActions) > 0
	}
	for _, pending := range s.gatePendingActions {
		if pending.namespace == namespace {
			return true
		}
	}
	return false
}

func (s *Server) removePendingGateAction(key gateActionKey) {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	for index, pending := range s.gatePendingActions {
		if pending.key() != key {
			continue
		}
		copy(s.gatePendingActions[index:], s.gatePendingActions[index+1:])
		s.gatePendingActions[len(s.gatePendingActions)-1] = pendingGateAction{}
		s.gatePendingActions = s.gatePendingActions[:len(s.gatePendingActions)-1]
		return
	}
}

func (s *Server) applyPendingActionsLocked(
	ctx context.Context,
	deps TaskDepsClient,
	namespace string,
	relevant map[string]struct{},
) (map[string]model.TaskStatus, error) {
	statuses := make(map[string]model.TaskStatus)
	var errs []error
	for _, current := range s.pendingActionNamespaces(namespace) {
		currentStatuses, err := s.applyNamespacePendingActionsLocked(ctx, deps, current, relevant)
		mergeTaskStatuses(statuses, currentStatuses)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return statuses, errors.Join(errs...)
}

func (s *Server) applyNamespacePendingActionsLocked(
	ctx context.Context,
	deps TaskDepsClient,
	namespace string,
	relevant map[string]struct{},
) (map[string]model.TaskStatus, error) {
	statuses := make(map[string]model.TaskStatus)
	var errs []error
	for _, pending := range s.pendingActionsForNamespace(namespace, depgate.ActionKindFail) {
		status, applied, err := s.applyGateAction(ctx, deps, namespace, pending.action)
		if applied {
			s.removePendingGateAction(pending.key())
		}
		if status != "" {
			statuses[pending.action.DownstreamTaskID] = status
		}
		appendGateActionError(&errs, pending.action.DownstreamTaskID, relevant, err)
	}
	pendingFails := s.pendingFailActionsByTask(namespace)
	for _, pending := range s.pendingActionsForNamespace(namespace, depgate.ActionKindRelease) {
		blocked, err := s.releaseBlockedByPendingFail(ctx, pending.action, pendingFails)
		if err != nil {
			appendGateActionError(&errs, pending.action.DownstreamTaskID, relevant, err)
			continue
		}
		if blocked {
			continue
		}
		status, applied, err := s.applyGateAction(ctx, deps, namespace, pending.action)
		if applied {
			s.removePendingGateAction(pending.key())
		}
		if status != "" {
			statuses[pending.action.DownstreamTaskID] = status
		}
		appendGateActionError(&errs, pending.action.DownstreamTaskID, relevant, err)
	}
	return statuses, errors.Join(errs...)
}

func appendGateActionError(errs *[]error, taskID string, relevant map[string]struct{}, err error) {
	if err == nil {
		return
	}
	if relevant != nil {
		if _, ok := relevant[taskID]; !ok {
			return
		}
	}
	*errs = append(*errs, err)
}

func (s *Server) releaseBlockedByPendingFail(
	ctx context.Context,
	action depgate.GateAction,
	pendingFails map[string]gateActionKey,
) (bool, error) {
	if len(pendingFails) == 0 {
		return false, nil
	}
	if _, ok := pendingFails[action.DownstreamTaskID]; ok {
		return true, nil
	}
	queue := []string{action.DownstreamTaskID}
	visited := map[string]struct{}{action.DownstreamTaskID: {}}
	for len(queue) > 0 {
		taskID := queue[0]
		queue = queue[1:]
		resp, err := s.cfg.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: taskID})
		if err != nil {
			return true, err
		}
		if resp == nil || !resp.Found {
			if taskID != action.DownstreamTaskID {
				return true, nil
			}
			return false, nil
		}
		for _, dep := range resp.Spec.DependsOn {
			if dep.TaskID == "" {
				continue
			}
			if _, ok := pendingFails[dep.TaskID]; ok {
				return true, nil
			}
			if _, seen := visited[dep.TaskID]; seen {
				continue
			}
			visited[dep.TaskID] = struct{}{}
			queue = append(queue, dep.TaskID)
		}
	}
	return false, nil
}

func (s *Server) applyGateAction(
	ctx context.Context,
	deps TaskDepsClient,
	namespace string,
	action depgate.GateAction,
) (model.TaskStatus, bool, error) {
	switch action.Kind {
	case depgate.ActionKindRelease:
		return s.applyReleaseAction(ctx, deps, namespace, action)
	case depgate.ActionKindFail:
		return s.applyFailAction(ctx, deps, action)
	default:
		return "", true, nil
	}
}

func (s *Server) applyReleaseAction(
	ctx context.Context,
	deps TaskDepsClient,
	namespace string,
	action depgate.GateAction,
) (model.TaskStatus, bool, error) {
	resp, err := deps.DependenciesSatisfied(ctx, &task.DependenciesSatisfiedReq{
		TaskID:      action.DownstreamTaskID,
		Generation:  action.Generation,
		SatisfiedAt: s.now(),
	})
	if err != nil {
		return "", false, err
	}
	if resp == nil {
		return "", false, errors.New("nib server: DependenciesSatisfied returned no response")
	}
	if !resp.Accepted {
		if resp.Reason == "task does not exist" {
			return "", false, errPendingGateAction
		}
		return resp.Status, true, nil
	}
	status := resp.Status
	if status == "" {
		status = model.TaskStatusQueued
	}
	if !resp.AlreadyReleased {
		s.queueReleasedTask(ctx, namespace, action)
	} else {
		s.ensureReleasedTaskTracked(ctx, action, status)
	}
	return status, true, nil
}

func (s *Server) applyFailAction(
	ctx context.Context,
	deps TaskDepsClient,
	action depgate.GateAction,
) (model.TaskStatus, bool, error) {
	resp, err := deps.DependencyFailed(ctx, &task.DependencyFailedReq{
		TaskID:     action.DownstreamTaskID,
		Generation: action.Generation,
		Policy:     action.Policy,
		Reason:     action.Reason,
		FailedAt:   s.now(),
	})
	if err != nil {
		return "", false, err
	}
	if resp == nil {
		return "", false, errors.New("nib server: DependencyFailed returned no response")
	}
	if !resp.Accepted {
		if resp.Reason == "task does not exist" {
			return "", false, errPendingGateAction
		}
		return resp.Status, true, nil
	}
	if resp.Status != "" {
		return resp.Status, true, nil
	}
	if action.Policy == model.UpstreamFailFail {
		return model.TaskStatusFailed, true, nil
	}
	return model.TaskStatusCanceled, true, nil
}

func (s *Server) queueReleasedTask(ctx context.Context, namespace string, action depgate.GateAction) {
	if s.cfg.Dispatcher != nil {
		if err := s.cfg.Dispatcher.EnsureQueuedDurable(ctx, action.DownstreamTaskID, action.Generation); err != nil {
			s.cfg.Dispatcher.TrackTask(action.DownstreamTaskID, action.Generation)
			s.cfg.Dispatcher.Wake()
		}
	}
	s.publishTaskEvent(namespace, "task_released", map[string]any{
		"task_id":    action.DownstreamTaskID,
		"generation": action.Generation,
		"status":     model.TaskStatusQueued,
	})
}

func (s *Server) ensureReleasedTaskTracked(
	ctx context.Context,
	action depgate.GateAction,
	status model.TaskStatus,
) {
	if s.cfg.Dispatcher == nil {
		return
	}
	if status != "" && status != model.TaskStatusQueued && status != model.TaskStatusClaiming {
		return
	}
	if err := s.cfg.Dispatcher.EnsureQueuedDurable(ctx, action.DownstreamTaskID, action.Generation); err != nil {
		s.cfg.Dispatcher.TrackTask(action.DownstreamTaskID, action.Generation)
		s.cfg.Dispatcher.Wake()
	}
}

// probeAndApplyUpstreams implements Subscribe-Before-Snapshot reconciliation:
// after registration and downstream creation, read the latest upstream snapshots
// and apply any resulting gate actions.
func (s *Server) probeAndApplyUpstreams(
	ctx context.Context,
	namespace string,
	upstreamIDs []string,
	relevantTaskIDs []string,
) (map[string]model.TaskStatus, error) {
	relevant := gateRelevance(relevantTaskIDs)
	statuses, err := s.redrivePendingGateActions(ctx, namespace, relevant)
	if err != nil {
		return statuses, err
	}
	if len(upstreamIDs) == 0 {
		return statuses, nil
	}
	snapshots := make([]depgate.UpstreamSnapshot, 0, len(upstreamIDs)*2)
	for _, upstreamID := range upstreamIDs {
		snapshot, err := s.readUpstreamSnapshot(ctx, namespace, upstreamID)
		if err != nil {
			return statuses, err
		}
		snapshots = append(snapshots, s.snapshotsWithReadinessWitness(namespace, snapshot)...)
	}
	actions, err := s.evaluateUpstreams(ctx, namespace, snapshots)
	if err != nil {
		return statuses, err
	}
	newStatuses, err := s.applyGateActions(ctx, namespace, actions, relevant)
	mergeTaskStatuses(statuses, newStatuses)
	return statuses, err
}

func gateRelevance(taskIDs []string) map[string]struct{} {
	if taskIDs == nil {
		return nil
	}
	relevant := make(map[string]struct{}, len(taskIDs))
	for _, taskID := range taskIDs {
		if taskID != "" {
			relevant[taskID] = struct{}{}
		}
	}
	return relevant
}

func mergeTaskStatuses(dst, src map[string]model.TaskStatus) {
	for taskID, status := range src {
		dst[taskID] = status
	}
}

func (s *Server) readUpstreamSnapshot(
	ctx context.Context,
	namespace string,
	upstreamID string,
) (depgate.UpstreamSnapshot, error) {
	resp, err := s.cfg.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: upstreamID})
	if err != nil {
		return depgate.UpstreamSnapshot{}, err
	}
	if resp == nil || !resp.Found || resp.Spec.Owner.Namespace != namespace {
		return depgate.UpstreamSnapshot{}, errUpstreamNotFound
	}
	return upstreamSnapshotFromTask(resp, upstreamID), nil
}

func upstreamSnapshotFromTask(resp *task.GetTaskResp, fallbackID string) depgate.UpstreamSnapshot {
	taskID := strings.TrimSpace(resp.Spec.TaskID)
	if taskID == "" {
		taskID = fallbackID
	}
	generation := resp.Generation
	if generation == 0 {
		generation = resp.Spec.Generation
	}
	reason := resp.Reason
	if resp.Terminal != nil {
		reason = firstNonEmpty(resp.Terminal.ErrorMessage, resp.Terminal.TerminationReason, resp.Reason)
	}
	return depgate.UpstreamSnapshot{
		TaskID:     taskID,
		Generation: generation,
		Status:     resp.Status,
		Ready:      resp.Ready,
		Reason:     reason,
	}
}

func (s *Server) normalizeSubmitWindow(
	issuedAt, deadline time.Time,
) (time.Time, time.Time, error) {
	now := s.now()
	if issuedAt.IsZero() {
		issuedAt = now
	}
	if deadline.IsZero() {
		deadline = issuedAt.Add(task.MaxSubmitLifetime)
	}
	if !deadline.After(issuedAt) {
		return time.Time{}, time.Time{}, errors.New("submit_deadline must be after issued_at")
	}
	if deadline.Sub(issuedAt) > task.MaxSubmitLifetime {
		return time.Time{}, time.Time{}, errors.New("submit_deadline exceeds MaxSubmitLifetime")
	}
	if issuedAt.After(now.Add(task.MaxClockSkew)) {
		return time.Time{}, time.Time{}, errors.New("issued_at is beyond the clock-skew window")
	}
	if now.After(deadline.Add(task.MaxClockSkew)) {
		return time.Time{}, time.Time{}, errors.New("submit_deadline expired")
	}
	return issuedAt, deadline, nil
}

func (s *Server) combineTerminalNotifiers(
	prev gentask.TerminalNotifier,
	next gentask.TerminalNotifier,
) gentask.TerminalNotifier {
	if prev == nil {
		return next
	}
	if next == nil {
		return prev
	}
	return func(receipt task.TerminalReceipt, owner model.OwnerRef) {
		prev(receipt, owner)
		next(receipt, owner)
	}
}

func (s *Server) combineReadinessNotifiers(
	prev gentask.ReadinessNotifier,
	next gentask.ReadinessNotifier,
) gentask.ReadinessNotifier {
	if prev == nil {
		return next
	}
	if next == nil {
		return prev
	}
	return func(payload task.ReadinessChangedPayload) {
		prev(payload)
		next(payload)
	}
}
