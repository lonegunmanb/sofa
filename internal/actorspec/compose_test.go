package actorspec_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actorspec"
)

// Compile-time assertions binding the frozen compose marker surface of
// docs/stage9/129-specgen-compose-merge-registry-cluster.md §3.1. Any drift
// breaks this file at compile time before a compose spec can silently wire the
// wrong shape.
var (
	_ func(*actorspec.ClusterCtx, any, any, ...actorspec.WireOption) = actorspec.WireRPC
	_ func(*actorspec.ClusterCtx, string, string, string, string)    = actorspec.WireOutbox
	_ func(bool) actorspec.WireOption                                = actorspec.AllowTransientError
	_ func(string, string, string) bool                              = actorspec.InFlightRPC
	_ func(string, string, string) bool                              = actorspec.UnconsumedOutbox
	_ func(string, string, string) bool                              = actorspec.SingleFlightPC
	_ func(map[string]string) bool                                   = actorspec.AllClaimsReleased
	_ func(string, ...string) string                                 = actorspec.TicketClaim
)

// claimSlotEffects is a concrete Effects implementation whose method values are
// resolvable at runtime, so the marker can record a readable caller name.
type claimSlotEffects struct{}

func (claimSlotEffects) IsActorEffects() {}

func (claimSlotEffects) ClaimSlot(claimKey string) string { return claimKey }

func (claimSlotEffects) ReleaseClaim(claimKey string) string { return claimKey }

func (claimSlotEffects) ReportSuspect(workerID string) string { return workerID }

// registryBindings mirrors the RegistryActorBindings adapter the compose spec
// declares, so the marker records a callee name the same way.
type registryBindings struct{}

func (*registryBindings) OnClaimSlot(req string) string { return req }

func (*registryBindings) OnReleaseSlot(req string) string { return req }

func (*registryBindings) OnReportSuspect(req string) string { return req }

// TestWireRPCRecordsTypedEdge pins the record shape the compose compiler reads
// back from a wired cluster: caller method, callee action and the transient
// transport switch.
func TestWireRPCRecordsTypedEdge(t *testing.T) {
	ctx := &actorspec.ClusterCtx{}
	effects := claimSlotEffects{}
	bindings := &registryBindings{}

	actorspec.WireRPC(ctx, effects.ClaimSlot, bindings.OnClaimSlot, actorspec.AllowTransientError(false))
	actorspec.WireRPC(ctx, effects.ReleaseClaim, bindings.OnReleaseSlot, actorspec.AllowTransientError(true))

	require.Len(t, ctx.Wires, 2)
	assert.Equal(t, actorspec.WireRecord{Caller: "ClaimSlot", Callee: "OnClaimSlot"}, ctx.Wires[0])
	assert.Equal(t, actorspec.WireRecord{Caller: "ReleaseClaim", Callee: "OnReleaseSlot", AllowTransientError: true}, ctx.Wires[1])
}

// TestWireRPCDefaultsToNoTransientError pins that a missing option cannot be
// mistaken for an enabled transient transport: only an explicit
// AllowTransientError(true) may add the network-drop branch to the model.
func TestWireRPCDefaultsToNoTransientError(t *testing.T) {
	ctx := &actorspec.ClusterCtx{}
	effects := claimSlotEffects{}
	bindings := &registryBindings{}

	actorspec.WireRPC(ctx, effects.ReportSuspect, bindings.OnReportSuspect)

	require.Len(t, ctx.Wires, 1)
	assert.False(t, ctx.Wires[0].AllowTransientError)
}

// TestWireRPCWithoutContextIsANoop pins that a nil ClusterCtx never panics: the
// markers are compile-time annotations and production code must be able to call
// the compose function without allocating a context.
func TestWireRPCWithoutContextIsANoop(t *testing.T) {
	effects := claimSlotEffects{}
	bindings := &registryBindings{}

	assert.NotPanics(t, func() {
		actorspec.WireRPC(nil, effects.ClaimSlot, bindings.OnClaimSlot)
		actorspec.WireOutbox(nil, "ProcessRegistryActor", "REGISTRY_TO_OWNER", "MergeActor", "OnWorkerDead")
	})
}

// TestWireOutboxRecordsConsumingRoute pins the consuming-outbox route the
// compiler turns into the head-ordered `network` channel.
func TestWireOutboxRecordsConsumingRoute(t *testing.T) {
	ctx := &actorspec.ClusterCtx{}

	actorspec.WireOutbox(ctx, "ProcessRegistryActor", "REGISTRY_TO_OWNER", "MergeActor", "OnWorkerDead")

	assert.Equal(t, []actorspec.OutboxWire{{
		From:     "ProcessRegistryActor",
		Boundary: "REGISTRY_TO_OWNER",
		To:       "MergeActor",
		Handler:  "OnWorkerDead",
	}}, ctx.Outboxes)
}

// TestPredicateMarkersAreFalseAtRuntime pins that the three predicate markers
// never influence production behaviour: they are rewritten into TLA+ and the Go
// body is only ever executed by tests and tooling.
func TestPredicateMarkersAreFalseAtRuntime(t *testing.T) {
	assert.False(t, actorspec.InFlightRPC("MergeActor", "ClaimSlot", "c1"))
	assert.False(t, actorspec.UnconsumedOutbox("ProcessRegistryActor", "REGISTRY_TO_OWNER", "c1"))
	assert.False(t, actorspec.SingleFlightPC("MergeActor", "OnTryDispatch", "WAIT_LAUNCH"))
}

// TestAllClaimsReleased pins the runtime semantics the TLA+ `\A c \in Claims`
// quantifier is generated from.
func TestAllClaimsReleased(t *testing.T) {
	assert.True(t, actorspec.AllClaimsReleased(map[string]string{}))
	assert.True(t, actorspec.AllClaimsReleased(map[string]string{"c1": "none", "c2": "none"}))
	assert.False(t, actorspec.AllClaimsReleased(map[string]string{"c1": "none", "c2": "w1"}))
}

// TestTicketClaim pins the explicit ticket -> claim pairing the compose compiler
// reads out of the spec instead of guessing.
func TestTicketClaim(t *testing.T) {
	pairs := []string{"t1", "c1", "t2", "c2"}

	assert.Equal(t, "c1", actorspec.TicketClaim("t1", pairs...))
	assert.Equal(t, "c2", actorspec.TicketClaim("t2", pairs...))
	assert.Equal(t, "none", actorspec.TicketClaim("t3", pairs...))
	assert.Equal(t, "none", actorspec.TicketClaim("t1"))
}
