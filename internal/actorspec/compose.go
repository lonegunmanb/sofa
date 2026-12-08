// Package actorspec holds the frozen compile-time marker surface from
// docs/stage9/model-driven-actor-codegen-design.md §3.1. The markers are pure
// annotations: their Go bodies carry no behaviour and the code generators
// rewrite them from the AST.
package actorspec

import (
	"reflect"
	"runtime"
	"strings"
)

// ClusterCtx accumulates the cross-actor wiring declared by a `//sofa:compose`
// file. It is only ever allocated by tooling and tests, so production code can
// call the compose function with a nil context.
type ClusterCtx struct {
	Wires    []WireRecord
	Outboxes []OutboxWire
}

// WireRecord is one synchronous request/response edge of the cluster
// interaction graph.
type WireRecord struct {
	Caller              string
	Callee              string
	AllowTransientError bool
}

// OutboxWire is one consuming outbox route: notices published by From on
// Boundary are drained by To's Handler.
type OutboxWire struct {
	From     string
	Boundary string
	To       string
	Handler  string
}

// WireOption mutates one recorded edge.
type WireOption func(*WireRecord)

// AllowTransientError declares whether the transport may drop this call's reply.
// Only a dropped reply needs a compensation branch in the generated model, so an
// un-annotated edge must stay non-transient instead of defaulting to true.
func AllowTransientError(allow bool) WireOption {
	return func(rec *WireRecord) { rec.AllowTransientError = allow }
}

// WireRPC records one synchronous cluster edge. Caller and callee are method
// values so a renamed action breaks the cluster at compile time; the generator
// reads the names from the AST, while the runtime fallback keeps the record
// readable for tests and tooling.
func WireRPC(c *ClusterCtx, caller, callee any, opts ...WireOption) {
	if c == nil {
		return
	}
	rec := WireRecord{Caller: callableName(caller), Callee: callableName(callee)}
	for _, opt := range opts {
		if opt != nil {
			opt(&rec)
		}
	}
	c.Wires = append(c.Wires, rec)
}

// WireOutbox records one consuming outbox route between two actors.
func WireOutbox(c *ClusterCtx, from, boundary, to, handler string) {
	if c == nil {
		return
	}
	c.Outboxes = append(c.Outboxes, OutboxWire{From: from, Boundary: boundary, To: to, Handler: handler})
}

// InFlightRPC is a predicate marker: it is rewritten into the TLA+ packet
// quantifier and always returns false in Go.
func InFlightRPC(caller, callee, key string) bool { return false }

// UnconsumedOutbox is a predicate marker: it is rewritten into the TLA+ notice
// quantifier and always returns false in Go.
func UnconsumedOutbox(from, boundary, key string) bool { return false }

// SingleFlightPC is a predicate marker: it is rewritten into the TLA+ program
// counter comparison and always returns false in Go.
func SingleFlightPC(actor, method, phase string) bool { return false }

// AllClaimsReleased is a predicate marker: it is rewritten into the TLA+
// universal quantifier over the model's claim set and stays executable in Go so
// cluster invariants can be asserted at runtime.
func AllClaimsReleased(claimWorker map[string]string) bool {
	for _, holder := range claimWorker {
		if holder != "none" {
			return false
		}
	}
	return true
}

// TicketClaim returns the claim ownership key for a ticket. Pairs are the flat
// ticket, claim alternation the compose file declares, so the generated model
// never guesses the pairing.
func TicketClaim(ticket string, pairs ...string) string {
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i] == ticket {
			return pairs[i+1]
		}
	}
	return "none"
}

// callableName returns the bare method name of a method value, which is the
// cross-actor action name recorded on the edge.
func callableName(fn any) string {
	if fn == nil {
		return ""
	}
	v := reflect.ValueOf(fn)
	if v.Kind() != reflect.Func {
		return ""
	}
	ptr := v.Pointer()
	if ptr == 0 {
		return ""
	}
	name := runtime.FuncForPC(ptr).Name()
	// Method values are reported as the package-qualified method with a
	// trailing "-fm" trampoline suffix.
	name = strings.TrimSuffix(name, "-fm")
	if idx := strings.LastIndexByte(name, '.'); idx >= 0 {
		name = name[idx+1:]
	}
	return name
}
