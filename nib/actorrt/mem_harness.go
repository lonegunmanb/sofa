package actorrt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/protocol"
)

// memBacking is the durable half of the harness. It is shared across
// deactivate/reactivate views, mirroring Dapr's external state store.
type memBacking struct {
	mu        sync.Mutex
	committed map[string][]byte
}

// MemStateManager is a daprd-free actor.StateManagerContext that reproduces the
// cached state manager's dirty-read hazard: staged writes are authoritative for
// reads until a save commits them, and a failed save keeps the staging intact.
// Only an explicit Flush discards staged bytes.
type MemStateManager struct {
	backing *memBacking
	mu      sync.Mutex
	staged  map[string][]byte
	removed map[string]struct{}
	// FailNextSave makes the next Save fail without clearing staged values.
	FailNextSave bool
	// FailNextSet makes the next Set fail.
	FailNextSet bool
	// beforeCommit is a deterministic test hook: Save invokes it while holding
	// the staging lock and before it takes the backing-store lock, so a test can
	// prove the staging lock spans the entire commit.
	beforeCommit func()
}

// NewMemStateManager builds an empty harness state manager.
func NewMemStateManager() *MemStateManager {
	return newMemStateManager(&memBacking{committed: map[string][]byte{}})
}

func newMemStateManager(backing *memBacking) *MemStateManager {
	return &MemStateManager{
		backing: backing,
		staged:  map[string][]byte{},
		removed: map[string]struct{}{},
	}
}

// SimulateDeactivate drops the in-memory cache (staged writes and pending
// removals) while keeping the committed store, as an Actor deactivation does.
func (m *MemStateManager) SimulateDeactivate() *MemStateManager {
	return newMemStateManager(m.backing)
}

// Add stages value only when the key is absent.
func (m *MemStateManager) Add(ctx context.Context, stateName string, value any) error {
	present, err := m.Contains(ctx, stateName)
	if err != nil {
		return err
	}
	if present {
		return fmt.Errorf("duplicate state: %s", stateName)
	}
	return m.Set(ctx, stateName, value)
}

// Get serves staged bytes first, then committed bytes.
func (m *MemStateManager) Get(ctx context.Context, stateName string, reply any) error {
	raw, found, err := m.lookup(ctx, stateName)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("state not found: %s", stateName)
	}
	if err := json.Unmarshal(raw, reply); err != nil {
		return fmt.Errorf("unmarshal state data error = %w", err)
	}
	return nil
}

// Set stages value for the next Save.
func (m *MemStateManager) Set(ctx context.Context, stateName string, value any) error {
	return m.set(ctx, stateName, value)
}

// SetWithTTL stages value; the harness ignores TTL.
func (m *MemStateManager) SetWithTTL(ctx context.Context, stateName string, value any, ttl time.Duration) error {
	if ttl < 0 {
		return errors.New("ttl can't be negative")
	}
	return m.set(ctx, stateName, value)
}

func (m *MemStateManager) set(_ context.Context, stateName string, value any) error {
	if stateName == "" {
		return errors.New("state name can't be empty")
	}
	if err := func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.FailNextSet {
			m.FailNextSet = false
			return errors.New("memstate: injected set failure")
		}
		return nil
	}(); err != nil {
		return err
	}

	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshal state data error = %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged[stateName] = raw
	delete(m.removed, stateName)
	return nil
}

// Remove stages a deletion for the next Save.
func (m *MemStateManager) Remove(_ context.Context, stateName string) error {
	if stateName == "" {
		return errors.New("state name can't be empty")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.staged, stateName)
	m.removed[stateName] = struct{}{}
	return nil
}

// Contains reports staged, then committed presence, honouring staged removals.
func (m *MemStateManager) Contains(ctx context.Context, stateName string) (bool, error) {
	_, found, err := m.lookup(ctx, stateName)
	return found, err
}

// Save commits staged bytes. Like daprhost.cachedStateManager it holds the
// staging lock across the whole commit, so a concurrent read can never observe a
// half-applied state or a false absence. A failed save returns the injected
// error with staging untouched, keeping staged-first visibility until Flush.
// Lock order is always m.mu before backing.mu.
func (m *MemStateManager) Save(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.FailNextSave {
		m.FailNextSave = false
		return errors.New("memstate: injected save failure")
	}

	if m.beforeCommit != nil {
		m.beforeCommit()
	}

	m.backing.mu.Lock()
	defer m.backing.mu.Unlock()

	for name := range m.removed {
		delete(m.backing.committed, name)
	}
	for name, raw := range m.staged {
		m.backing.committed[name] = slices.Clone(raw)
	}
	m.staged = map[string][]byte{}
	m.removed = map[string]struct{}{}
	return nil
}

// Flush discards staged bytes and pending removals without touching committed
// state, mirroring cachedStateManager.Flush.
func (m *MemStateManager) Flush(_ context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = map[string][]byte{}
	m.removed = map[string]struct{}{}
}

// Keys returns the currently visible durable keys in ascending order.
func (m *MemStateManager) Keys() []string {
	m.mu.Lock()
	staged := make([]string, 0, len(m.staged))
	for name := range m.staged {
		staged = append(staged, name)
	}
	pendingRemovals := make([]string, 0, len(m.removed))
	for name := range m.removed {
		pendingRemovals = append(pendingRemovals, name)
	}
	m.mu.Unlock()

	m.backing.mu.Lock()
	keys := make([]string, 0, len(m.backing.committed)+len(staged))
	keys = append(keys, staged...)
	for name := range m.backing.committed {
		keys = append(keys, name)
	}
	m.backing.mu.Unlock()

	slices.Sort(keys)
	keys = slices.Compact(keys)
	keys = slices.DeleteFunc(keys, func(name string) bool {
		return slices.Contains(pendingRemovals, name)
	})
	return keys
}

func (m *MemStateManager) lookup(_ context.Context, stateName string) ([]byte, bool, error) {
	if stateName == "" {
		return nil, false, errors.New("state name can't be empty")
	}
	m.mu.Lock()
	if raw, ok := m.staged[stateName]; ok {
		m.mu.Unlock()
		return slices.Clone(raw), true, nil
	}
	_, removed := m.removed[stateName]
	m.mu.Unlock()
	if removed {
		return nil, false, nil
	}

	m.backing.mu.Lock()
	defer m.backing.mu.Unlock()
	raw, ok := m.backing.committed[stateName]
	if !ok {
		return nil, false, nil
	}
	return slices.Clone(raw), true, nil
}

// MemReminder is one recorded reminder registration.
type MemReminder struct {
	Name      string
	ActorType string
	ActorID   string
	DueTime   time.Duration
	Period    time.Duration
}

// reminderKey scopes a reminder to its owning actor. Reminder names are per
// configuration (e.g. "merge-ack-retry"), so every instance of an actor type
// shares them; keying by name alone would let one actor overwrite or cancel
// another's reminder.
type reminderKey struct {
	actorType string
	actorID   string
	name      string
}

func (k reminderKey) String() string {
	return k.actorType + "/" + k.actorID + "/" + k.name
}

// MemReminderScheduler is a ReminderScheduler that records registrations and
// lets tests fire a reminder manually. Registrations are actor-scoped.
type MemReminderScheduler struct {
	mu           sync.Mutex
	registered   map[reminderKey]MemReminder
	unregistered []reminderKey
	triggered    []reminderKey
}

// NewMemReminderScheduler builds an empty scheduler.
func NewMemReminderScheduler() *MemReminderScheduler {
	return &MemReminderScheduler{registered: map[reminderKey]MemReminder{}}
}

// RegisterReminder records an actor-scoped registration.
func (s *MemReminderScheduler) RegisterReminder(
	_ context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registered[reminderKey{actorType: actorType, actorID: actorID, name: reminderName}] = MemReminder{
		Name:      reminderName,
		ActorType: actorType,
		ActorID:   actorID,
		DueTime:   dueTime,
		Period:    period,
	}
	return nil
}

// UnregisterReminder cancels only the named reminder owned by this actor.
func (s *MemReminderScheduler) UnregisterReminder(
	_ context.Context, actorType, actorID, reminderName string,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := reminderKey{actorType: actorType, actorID: actorID, name: reminderName}
	delete(s.registered, key)
	s.unregistered = append(s.unregistered, key)
	return nil
}

// Registered returns the active actor-scoped reminder keys in ascending order.
func (s *MemReminderScheduler) Registered() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.registered))
	for key := range s.registered {
		keys = append(keys, key.String())
	}
	slices.Sort(keys)
	return keys
}

// RegisteredFor returns the reminder names armed for one actor in ascending
// order.
func (s *MemReminderScheduler) RegisteredFor(actorType, actorID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.registered))
	for key := range s.registered {
		if key.actorType == actorType && key.actorID == actorID {
			names = append(names, key.name)
		}
	}
	slices.Sort(names)
	return names
}

// ReminderFor returns one actor-scoped registration.
func (s *MemReminderScheduler) ReminderFor(actorType, actorID, name string) (MemReminder, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reminder, ok := s.registered[reminderKey{actorType: actorType, actorID: actorID, name: name}]
	return reminder, ok
}

// Unregistered returns every cancellation key in call order.
func (s *MemReminderScheduler) Unregistered() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.unregistered))
	for _, key := range s.unregistered {
		keys = append(keys, key.String())
	}
	return keys
}

// TriggerReminder simulates a fired reminder for any actor owning that name.
func (s *MemReminderScheduler) TriggerReminder(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	armed := false
	for key := range s.registered {
		if key.name == name {
			armed = true
			s.triggered = append(s.triggered, key)
		}
	}
	return armed
}

// TriggerReminderFor simulates a fired reminder for exactly one actor.
func (s *MemReminderScheduler) TriggerReminderFor(actorType, actorID, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := reminderKey{actorType: actorType, actorID: actorID, name: name}
	if _, ok := s.registered[key]; !ok {
		return false
	}
	s.triggered = append(s.triggered, key)
	return true
}

// Triggered returns every manually fired reminder key in call order.
func (s *MemReminderScheduler) Triggered() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.triggered))
	for _, key := range s.triggered {
		keys = append(keys, key.String())
	}
	return keys
}

// MemPublisher is a relay.Publisher that records published envelopes.
type MemPublisher struct {
	mu     sync.Mutex
	outbox []protocol.OutboxEnvelope
	wakes  []protocol.WakeEnvelope
}

// NewMemPublisher builds an empty recording publisher.
func NewMemPublisher() *MemPublisher { return &MemPublisher{} }

// PublishOutbox records one outbox envelope.
func (p *MemPublisher) PublishOutbox(_ context.Context, env protocol.OutboxEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.outbox = append(p.outbox, env)
	return nil
}

// PublishWake records one wake envelope.
func (p *MemPublisher) PublishWake(_ context.Context, wake protocol.WakeEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wakes = append(p.wakes, wake)
	return nil
}

// PublishedOutbox returns a copy of the recorded outbox deliveries.
func (p *MemPublisher) PublishedOutbox() []protocol.OutboxEnvelope {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.outbox)
}

// PublishedWake returns a copy of the recorded wake deliveries.
func (p *MemPublisher) PublishedWake() []protocol.WakeEnvelope {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.wakes)
}

// MemHarness bundles a state manager, reminder scheduler, publisher and loopback
// so a generated Actor can be exercised without daprd.
type MemHarness struct {
	state     *MemStateManager
	reminders *MemReminderScheduler
	publisher *MemPublisher

	mu                 sync.Mutex
	fallbackDeliveries []protocol.OutboxEnvelope
	fallbackVerdicts   []protocol.AckVerdict
	fallbackIndex      int
}

// NewMemHarness builds a fresh harness.
func NewMemHarness() *MemHarness {
	return &MemHarness{
		state:     NewMemStateManager(),
		reminders: NewMemReminderScheduler(),
		publisher: NewMemPublisher(),
	}
}

// StateManager returns the harness state manager.
func (h *MemHarness) StateManager() *MemStateManager { return h.state }

// ReminderScheduler returns the harness reminder scheduler.
func (h *MemHarness) ReminderScheduler() *MemReminderScheduler { return h.reminders }

// Publisher returns the harness recording publisher.
func (h *MemHarness) Publisher() *MemPublisher { return h.publisher }

// Fallback builds a synchronous loopback that records deliveries and returns the
// supplied verdict sequence (the last verdict repeats; empty means AckAccepted).
func (h *MemHarness) Fallback(verdicts ...protocol.AckVerdict) FallbackHandler {
	h.mu.Lock()
	h.fallbackVerdicts = slices.Clone(verdicts)
	h.fallbackIndex = 0
	h.mu.Unlock()

	return FallbackHandler{
		DeliverOutbox: func(_ context.Context, env protocol.OutboxEnvelope) protocol.AckVerdict {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.fallbackDeliveries = append(h.fallbackDeliveries, env)
			if len(h.fallbackVerdicts) == 0 {
				return protocol.AckAccepted
			}
			index := h.fallbackIndex
			if index >= len(h.fallbackVerdicts) {
				index = len(h.fallbackVerdicts) - 1
			}
			h.fallbackIndex++
			return h.fallbackVerdicts[index]
		},
	}
}

// FallbackDeliveries returns a copy of the loopback deliveries in call order.
func (h *MemHarness) FallbackDeliveries() []protocol.OutboxEnvelope {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.fallbackDeliveries)
}

// TriggerReminder manually fires an armed reminder.
func (h *MemHarness) TriggerReminder(name string) bool { return h.reminders.TriggerReminder(name) }

// OutOfOrderDeliveries replays the published outbox in reverse order, modelling
// an out-of-order transport.
func (h *MemHarness) OutOfOrderDeliveries() []protocol.OutboxEnvelope {
	published := h.publisher.PublishedOutbox()
	slices.Reverse(published)
	return published
}
