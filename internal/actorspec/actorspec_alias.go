// Package actorspec is the transitional compatibility facade kept for the
// gradual Stage 12 migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain function
// forward to github.com/lonegunmanb/sofa/nib/actorspec. New code must import
// nib/actorspec directly; slice 191 deletes this package.
package actorspec

import (
	"cmp"

	nibactorspec "github.com/lonegunmanb/sofa/nib/actorspec"
)

// ClusterCtx accumulates the cross-actor wiring declared by a compose spec.
type ClusterCtx = nibactorspec.ClusterCtx

// WireRecord is one synchronous request/response edge of the cluster graph.
type WireRecord = nibactorspec.WireRecord

// OutboxWire is one consuming outbox route between two actors.
type OutboxWire = nibactorspec.OutboxWire

// WireOption mutates one recorded cluster edge.
type WireOption = nibactorspec.WireOption

// Domain marks a lock-held, synchronous, pure in-memory computation interface.
type Domain = nibactorspec.Domain

// Effects marks an external, slow I/O interface executed after the turn lock.
type Effects = nibactorspec.Effects

// Ctx is the spec-side receiver rewritten by the generator.
type Ctx = nibactorspec.Ctx

// AllowTransientError declares whether the transport may drop this call's error.
func AllowTransientError(allow bool) WireOption { return nibactorspec.AllowTransientError(allow) }

// WireRPC records one synchronous cluster edge.
func WireRPC(c *ClusterCtx, caller, callee any, opts ...WireOption) {
	nibactorspec.WireRPC(c, caller, callee, opts...)
}

// WireOutbox records one consuming outbox route between two actors.
func WireOutbox(c *ClusterCtx, from, boundary, to, handler string) {
	nibactorspec.WireOutbox(c, from, boundary, to, handler)
}

// InFlightRPC is a predicate marker rewritten into the TLA+ packet predicate.
func InFlightRPC(caller, callee, key string) bool {
	return nibactorspec.InFlightRPC(caller, callee, key)
}

// UnconsumedOutbox is a predicate marker rewritten into the TLA+ notice predicate.
func UnconsumedOutbox(from, boundary, key string) bool {
	return nibactorspec.UnconsumedOutbox(from, boundary, key)
}

// SingleFlightPC is a predicate marker rewritten into the TLA+ program counter.
func SingleFlightPC(actor, method, phase string) bool {
	return nibactorspec.SingleFlightPC(actor, method, phase)
}

// AllClaimsReleased reports whether no worker still owns a claim.
func AllClaimsReleased(claimWorker map[string]string) bool {
	return nibactorspec.AllClaimsReleased(claimWorker)
}

// TicketClaim returns the claim ownership key for a ticket.
func TicketClaim(ticket string, pairs ...string) string {
	return nibactorspec.TicketClaim(ticket, pairs...)
}

// Eval marks a finite-outcome Domain or Effects call.
func Eval[TOut comparable](call TOut, err ...error) TOut { return nibactorspec.Eval(call, err...) }

// PinID pins an immutable business key across an Effects cut point.
func PinID[T comparable](id T) T { return nibactorspec.PinID(id) }

// DomainResp declares that an action forwards its Domain response object.
func DomainResp[TResp any]() TResp { return nibactorspec.DomainResp[TResp]() }

// SetPeek reads the first ordered-set element or the zero value.
func SetPeek[T cmp.Ordered](set []T) T { return nibactorspec.SetPeek(set) }

// SetHas reports whether the ordered set contains item.
func SetHas[T cmp.Ordered](set []T, item T) bool { return nibactorspec.SetHas(set, item) }

// SetLen reports the ordered-set cardinality.
func SetLen[T cmp.Ordered](set []T) int { return nibactorspec.SetLen(set) }

// SetAdd inserts item keeping the slice sorted and deduplicated.
func SetAdd[T cmp.Ordered](set *[]T, item T) { nibactorspec.SetAdd(set, item) }

// SetDel removes item keeping the slice sorted.
func SetDel[T cmp.Ordered](set *[]T, item T) { nibactorspec.SetDel(set, item) }

// SeqLen reports the sequence length.
func SeqLen[T comparable](seq []T) int { return nibactorspec.SeqLen(seq) }

// SeqHas reports whether the sequence contains item.
func SeqHas[T comparable](seq []T, item T) bool { return nibactorspec.SeqHas(seq, item) }

// SeqHead returns the first element or the zero value.
func SeqHead[T comparable](seq []T) T { return nibactorspec.SeqHead(seq) }

// SeqTail returns everything after the head.
func SeqTail[T comparable](seq []T) []T { return nibactorspec.SeqTail(seq) }

// SeqAppend appends item to the tail.
func SeqAppend[T comparable](seq []T, item T) []T { return nibactorspec.SeqAppend(seq, item) }

// SeqPrepend inserts item at the head.
func SeqPrepend[T comparable](item T, seq []T) []T { return nibactorspec.SeqPrepend(item, seq) }

// SeqRemove drops the first occurrence of item.
func SeqRemove[T comparable](seq []T, item T) []T { return nibactorspec.SeqRemove(seq, item) }

// MapGet returns the value for key, or the zero value when absent.
func MapGet[K cmp.Ordered, V any](m map[K]V, key K) V { return nibactorspec.MapGet(m, key) }

// MapSet declares an in-place finite-domain map write.
func MapSet[K cmp.Ordered, V any](m *map[K]V, key K, val V) { nibactorspec.MapSet(m, key, val) }

// Implies is the TLA+ `=>` operator.
func Implies(lhs, rhs bool) bool { return nibactorspec.Implies(lhs, rhs) }

// Always is the TLA+ `[]` temporal operator.
func Always(cond bool) bool { return nibactorspec.Always(cond) }

// Eventually is the TLA+ `<>` temporal operator.
func Eventually(cond bool) bool { return nibactorspec.Eventually(cond) }

// LeadsTo is the TLA+ `~>` temporal operator.
func LeadsTo(lhs, rhs bool) bool { return nibactorspec.LeadsTo(lhs, rhs) }

// OutboxEmpty marks the empty-outbox invariant hook.
func OutboxEmpty() bool { return nibactorspec.OutboxEmpty() }
