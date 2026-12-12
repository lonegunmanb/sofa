// Package actorrt is the transitional compatibility facade kept for the gradual
// Stage 12 migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain function
// forward to github.com/lonegunmanb/sofa/nib/actorrt. New code must import
// nib/actorrt directly; slice 191 deletes this package.
package actorrt

import (
	"cmp"
	"context"

	"github.com/dapr/go-sdk/actor"

	nibactorrt "github.com/lonegunmanb/sofa/nib/actorrt"
)

// KeyActorEnvelope is the single Dapr state key that holds the actor envelope.
const KeyActorEnvelope = nibactorrt.KeyActorEnvelope

var (
	// ErrGuardRejected signals a failed action-level precondition.
	ErrGuardRejected = nibactorrt.ErrGuardRejected
	// ErrBranchContractViolation signals a Domain outcome that failed its BranchRequire contract.
	ErrBranchContractViolation = nibactorrt.ErrBranchContractViolation
	// ErrUndeclaredOutcome signals a switch that reached no declared enum case.
	ErrUndeclaredOutcome = nibactorrt.ErrUndeclaredOutcome
	// ErrActorIDMismatch rejects a call that names another actor instance.
	ErrActorIDMismatch = nibactorrt.ErrActorIDMismatch
)

// PersistedEnvelope is the atomic persisted unit of one Actor turn.
type PersistedEnvelope[TCtrl any, TDom any] = nibactorrt.PersistedEnvelope[TCtrl, TDom]

// ReminderEnvelope describes one durable reminder binding.
type ReminderEnvelope = nibactorrt.ReminderEnvelope

// MemStateManager is the in-memory actor StateManagerContext harness.
type MemStateManager = nibactorrt.MemStateManager

// MemReminder is one reminder registered in the in-memory harness.
type MemReminder = nibactorrt.MemReminder

// MemReminderScheduler is the in-memory reminder scheduler harness.
type MemReminderScheduler = nibactorrt.MemReminderScheduler

// MemPublisher is the in-memory relay publisher harness.
type MemPublisher = nibactorrt.MemPublisher

// MemHarness bundles the in-memory state, reminder and publisher harnesses.
type MemHarness = nibactorrt.MemHarness

// ReminderScheduler is the reminder adapter a migrated Actor injects.
type ReminderScheduler = nibactorrt.ReminderScheduler

// FallbackHandler is the synchronous in-process loopback used by legacy tests.
type FallbackHandler = nibactorrt.FallbackHandler

// Config configures one generated Actor's controlled runtime.
type Config[TCtrl any, TDom any] = nibactorrt.Config[TCtrl, TDom]

// Runtime is the generated Actor's persistence, outbox and reminder adapter.
type Runtime[TCtrl any, TDom any] = nibactorrt.Runtime[TCtrl, TDom]

// CloneDomain deep-copies a domain value before a Domain method may mutate it.
func CloneDomain[TDom any](dom TDom) (TDom, error) { return nibactorrt.CloneDomain(dom) }

// SortedKeys returns map keys in ascending order.
func SortedKeys[K cmp.Ordered, V any](m map[K]V) []K { return nibactorrt.SortedKeys(m) }

// SetHas reports whether the ordered set contains item.
func SetHas[T cmp.Ordered](set []T, item T) bool { return nibactorrt.SetHas(set, item) }

// SetLen reports the ordered set cardinality.
func SetLen[T cmp.Ordered](set []T) int { return nibactorrt.SetLen(set) }

// SetPeek returns the first ordered-set element or the zero value.
func SetPeek[T cmp.Ordered](set []T) T { return nibactorrt.SetPeek(set) }

// SetInsert returns a new sorted, deduplicated slice containing item.
func SetInsert[T cmp.Ordered](set []T, item T) []T { return nibactorrt.SetInsert(set, item) }

// SetRemove returns a new sorted slice without item.
func SetRemove[T cmp.Ordered](set []T, item T) []T { return nibactorrt.SetRemove(set, item) }

// SeqLen reports the sequence length.
func SeqLen[T comparable](seq []T) int { return nibactorrt.SeqLen(seq) }

// SeqHas reports whether the sequence contains item.
func SeqHas[T comparable](seq []T, item T) bool { return nibactorrt.SeqHas(seq, item) }

// SeqHead returns the first element or the zero value.
func SeqHead[T comparable](seq []T) T { return nibactorrt.SeqHead(seq) }

// SeqTail returns everything after the head.
func SeqTail[T comparable](seq []T) []T { return nibactorrt.SeqTail(seq) }

// SeqAppend returns a copy of seq with item appended.
func SeqAppend[T comparable](seq []T, item T) []T { return nibactorrt.SeqAppend(seq, item) }

// SeqPrepend returns a copy of seq with item at the head.
func SeqPrepend[T comparable](item T, seq []T) []T { return nibactorrt.SeqPrepend(item, seq) }

// SeqRemove returns a copy of seq without the first occurrence of item.
func SeqRemove[T comparable](seq []T, item T) []T { return nibactorrt.SeqRemove(seq, item) }

// MapGet returns the value for key or the zero value.
func MapGet[K cmp.Ordered, V any](m map[K]V, key K) V { return nibactorrt.MapGet(m, key) }

// MapSet returns a copy of m with key bound to val.
func MapSet[K cmp.Ordered, V any](m map[K]V, key K, val V) map[K]V {
	return nibactorrt.MapSet(m, key, val)
}

// NewMemStateManager builds an in-memory actor state manager.
func NewMemStateManager() *MemStateManager { return nibactorrt.NewMemStateManager() }

// NewMemReminderScheduler builds an in-memory reminder scheduler.
func NewMemReminderScheduler() *MemReminderScheduler { return nibactorrt.NewMemReminderScheduler() }

// NewMemPublisher builds an in-memory relay publisher.
func NewMemPublisher() *MemPublisher { return nibactorrt.NewMemPublisher() }

// NewMemHarness builds the bundled in-memory actor harness.
func NewMemHarness() *MemHarness { return nibactorrt.NewMemHarness() }

// NewRuntime builds a Runtime bound to one actor id and configuration.
func NewRuntime[TCtrl any, TDom any](actorID string, cfg Config[TCtrl, TDom]) *Runtime[TCtrl, TDom] {
	return nibactorrt.NewRuntime(actorID, cfg)
}

// LoadEnvelope reads the single actor envelope.
func LoadEnvelope[TCtrl any, TDom any](ctx context.Context, sm actor.StateManagerContext) (PersistedEnvelope[TCtrl, TDom], error) {
	return nibactorrt.LoadEnvelope[TCtrl, TDom](ctx, sm)
}

// LoadEnvelopeSeeded reads the envelope, seeding absent state.
func LoadEnvelopeSeeded[TCtrl any, TDom any](
	ctx context.Context,
	sm actor.StateManagerContext,
	initCtrl TCtrl,
	initDom TDom,
) (PersistedEnvelope[TCtrl, TDom], error) {
	return nibactorrt.LoadEnvelopeSeeded(ctx, sm, initCtrl, initDom)
}

// SaveAtomic commits Control + Domain + Outbox under the single envelope key.
func SaveAtomic[TCtrl any, TDom any](
	ctx context.Context,
	sm actor.StateManagerContext,
	actorType, actorID string,
	env PersistedEnvelope[TCtrl, TDom],
) error {
	return nibactorrt.SaveAtomic(ctx, sm, actorType, actorID, env)
}

// EmitTransitionTrace compiles to a no-op unless built with -tags with_tla.
func EmitTransitionTrace(actorType, actorID, action string, fields ...any) {
	nibactorrt.EmitTransitionTrace(actorType, actorID, action, fields...)
}
