// Package actorspec is the zero-dependency compile-time marker package that
// spec sources under contracts/actors import. Nothing here has runtime
// behaviour: cmd/sofa-spec-gen reads these declarations from the Go AST/types
// and emits production Go plus TLA+. Production binaries must never import this
// package.
package actorspec

import (
	"cmp"
	"slices"
	"time"
)

// Domain marks a lock-held, synchronous, pure in-memory computation interface.
// Implementations live under internal/actor/<name>/domain and MUST pass
// hookspurity.
type Domain interface{ IsActorDomain() }

// Effects marks an external, slow I/O interface executed after the in-process
// turn lock is released:
//  1. if ctrl/domain/outbox are dirty, the generator inserts SaveAtomic before
//     releasing the lock;
//  2. the in-process lock is released and the Effects method runs in the current
//     stack frame;
//  3. the lock is reacquired and LoadEnvelope refreshes the latest state.
type Effects interface{ IsActorEffects() }

// Ctx is the spec-side receiver that the generator rewrites into the Actor
// method's guard/branch/cut-point scaffolding.
type Ctx struct{}

// Require declares an action-level precondition.
func (c *Ctx) Require(cond bool) {}

// BranchRequire declares a per-branch precondition.
func (c *Ctx) BranchRequire(cond bool) {}

// SingleFlight declares a re-entrancy-tolerant orchestration action.
func (c *Ctx) SingleFlight() {}

// Emit declares an outward event boundary crossing.
func (c *Ctx) Emit(boundary, targetActor, targetID, targetMethod string, kv ...any) {}

// WakeSelf declares a post-unlock self wake.
func (c *Ctx) WakeSelf(targetMethod, reason string) {}

// ScheduleReminder declares a durable reminder registration.
func (c *Ctx) ScheduleReminder(name string, ttl time.Duration, bind ...any) {}

// CancelReminder declares a durable reminder cancellation.
func (c *Ctx) CancelReminder(name string) {}

// Eval marks a call whose result is a finite outcome enum. It wraps either a
// Domain method (a single TOut) or an Effects method (a (TOut, error) pair, which
// Go expands into the variadic error slot). The generator requires an exhaustive
// switch over TOut and lowers an Effects call at its own cut point.
//
// TOut may also be a spec-local projection struct declared with a leading
// `Outcome <Enum>` field (see OutcomeFieldName). In that case the generator
// treats `proj.Outcome` as the exhaustive switch tag while the remaining typed
// fields are projected straight into generated control-state assignments,
// removing the need to smuggle hidden json:"-" fields onto request structs.
func Eval[TOut comparable](call TOut, err ...error) TOut { return call }

// OutcomeFieldName is the required field name that links a projection struct
// type to its finite outcome enum for actorspec.Eval[Projection].
const OutcomeFieldName = "Outcome"

// PinID pins an immutable business key (ticketID, claimKey, ...) across an
// Effects cut point, distinguishing it from a mutable state snapshot.
func PinID[T comparable](id T) T { return id }

// DomainResp declares that an action returns the response object its Domain
// decision produced instead of re-deriving it from control state. It is a
// compile-time marker only: the generator rewrites the enclosing `return` into
// the response binding of the preceding Domain call, so the Go body is never the
// source of truth. A DomainResp return with no preceding Domain mutation on the
// same path is a generation error.
func DomainResp[TResp any]() TResp {
	var zero TResp
	return zero
}

// SetPeek reads the first element of an ordered set, or the zero value when the
// set is empty. It is the only legal way for a spec to name one set member: the
// TLA+ backend turns the read into an existential binder over the set's finite
// domain, so TLC explores every member a real flush loop could pick.
func SetPeek[T cmp.Ordered](set []T) T {
	var zero T
	if len(set) == 0 {
		return zero
	}
	return set[0]
}

// SetHas reports whether the ordered set contains item.
func SetHas[T cmp.Ordered](set []T, item T) bool { return slices.Contains(set, item) }

// SetLen reports the ordered set cardinality.
func SetLen[T cmp.Ordered](set []T) int { return len(set) }

// SetForAll reports whether pred holds for every element in set. The TLA+
// backend lowers it to a bounded universal quantifier over the control set, and
// the Go backend lowers it to actorrt.SetForAll.
func SetForAll[T cmp.Ordered](set []T, pred func(T) bool) bool {
	for _, item := range set {
		if !pred(item) {
			return false
		}
	}
	return true
}

// SetAdd inserts item keeping the slice sorted and deduplicated.
func SetAdd[T cmp.Ordered](set *[]T, item T) {
	if set == nil || slices.Contains(*set, item) {
		return
	}
	*set = append(*set, item)
	slices.Sort(*set)
}

// SetDel removes item keeping the slice sorted.
func SetDel[T cmp.Ordered](set *[]T, item T) {
	if set == nil {
		return
	}
	kept := make([]T, 0, len(*set))
	for _, existing := range *set {
		if existing != item {
			kept = append(kept, existing)
		}
	}
	*set = kept
}

// SeqLen reports the sequence length.
func SeqLen[T comparable](seq []T) int { return len(seq) }

// SeqHas reports whether the sequence contains item.
func SeqHas[T comparable](seq []T, item T) bool { return slices.Contains(seq, item) }

// SeqForAll reports whether pred holds for every element in seq. The TLA+
// backend lowers it to a bounded universal quantifier over DOMAIN seq.
func SeqForAll[T comparable](seq []T, pred func(T) bool) bool {
	for _, item := range seq {
		if !pred(item) {
			return false
		}
	}
	return true
}

// SeqHead returns the first element or the zero value for an empty sequence.
func SeqHead[T comparable](seq []T) T {
	var zero T
	if len(seq) == 0 {
		return zero
	}
	return seq[0]
}

// SeqTail returns everything after the head.
func SeqTail[T comparable](seq []T) []T {
	if len(seq) <= 1 {
		return nil
	}
	return seq[1:]
}

// SeqAppend appends item to the tail.
func SeqAppend[T comparable](seq []T, item T) []T {
	return append(slices.Clone(seq), item)
}

// SeqPrepend inserts item at the head.
func SeqPrepend[T comparable](item T, seq []T) []T {
	out := make([]T, 0, len(seq)+1)
	out = append(out, item)
	return append(out, seq...)
}

// SeqRemove drops the first occurrence of item.
func SeqRemove[T comparable](seq []T, item T) []T {
	out := make([]T, 0, len(seq))
	removed := false
	for _, existing := range seq {
		if !removed && existing == item {
			removed = true
			continue
		}
		out = append(out, existing)
	}
	return out
}

// MapGet returns the value for key, or the value zero value when absent.
func MapGet[K cmp.Ordered, V any](m map[K]V, key K) V {
	var zero V
	if m == nil {
		return zero
	}
	if value, ok := m[key]; ok {
		return value
	}
	return zero
}

// MapTrueCount returns how many entries in a boolean map are true. The TLA+
// backend lowers it to the cardinality of the true-key subset so per-call
// accounting scalars stay derived from the persisted map.
func MapTrueCount[K cmp.Ordered](m map[K]bool) int64 {
	var count int64
	for _, value := range m {
		if value {
			count++
		}
	}
	return count
}

// MapForAll reports whether pred holds for every entry in m. Spec invariants
// use it to state key-generic properties: the TLA+ backend lowers it to a
// bounded universal quantifier over the control map's finite key set and the
// Go backend lowers it to actorrt.MapForAll.
func MapForAll[K cmp.Ordered, V any](m map[K]V, pred func(K, V) bool) bool {
	for key, value := range m {
		if !pred(key, value) {
			return false
		}
	}
	return true
}

// MapNonZeroCount returns how many entries in a numeric map are non-zero.
func MapNonZeroCount[K cmp.Ordered, V ~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64](m map[K]V) int {
	count := 0
	for _, value := range m {
		if value != 0 {
			count++
		}
	}
	return count
}

// MapDelete declares the removal of one map key. TLA+ functions are total over their model
// set, so the generator lowers this to an assignment of the absent value there and to a real
// Go map deletion at runtime. That keeps the persisted control projection sparse and bounded:
// a released lease key never leaves a permanent false/"none" row behind.
func MapDelete[K cmp.Ordered, V any](m *map[K]V, key K, absent V) {}

// MapSet declares an in-place finite-domain map write. It is a compile-time
// marker only: the generator rewrites it into the copy-returning
// actorrt.MapSet so successive writes in one branch chain on nextCtrl instead
// of clobbering each other.
func MapSet[K cmp.Ordered, V any](m *map[K]V, key K, val V) {}

// MapReset declares a whole-map reset. The generator lowers it to one
// actorrt.MapReset in Go and one total zero-function assignment in TLA+ so a
// rotation clears a large epoch history in linear time instead of one
// persistent map clone per deleted key.
func MapReset[K cmp.Ordered, V any](m *map[K]V) {}

// Implies is the TLA+ `=>` operator used by Inv_* and Live_* predicates.
func Implies(lhs, rhs bool) bool { return !lhs || rhs }

// Always is the TLA+ `[]` (henceforth) temporal operator used by Live_*
// predicates. Like the other markers it is a compile-time annotation: the TLA+
// backend rewrites it and the Go body is never executed.
func Always(cond bool) bool { return cond }

// Eventually is the TLA+ `<>` (eventually) temporal operator used by Live_*
// predicates.
func Eventually(cond bool) bool { return cond }

// LeadsTo is the TLA+ `~>` (leads-to) temporal operator used by Live_*
// predicates.
func LeadsTo(lhs, rhs bool) bool { return !lhs || rhs }

// OutboxEmpty marks the empty-outbox invariant hook read by the generator.
func OutboxEmpty() bool { return true }
