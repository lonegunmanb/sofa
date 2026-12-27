package actors

import (
	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorspec"
)

// Compose declaration for the M2b cross-actor cluster. The file is not an actor
// spec: `sofa-spec-gen --compose` reads the `//sofa:compose` header, the
// `//tla:model_set` / `//tla:bound` declarations, the `//tla:wire_reply` reply
// domains and the typed wiring recorded by ComposeMergeAndRegistry, and renders
// MergeRegistryCluster.tla from them.
//
// The typed wiring is the point of the file: renaming MergeActor's ClaimSlot,
// ReleaseClaim or ReportSuspect — or ProcessRegistryActor's OnClaimSlot,
// OnReleaseSlot, OnReportSuspect and OnWorkerDead — breaks this package at
// compile time, so the interaction graph can never silently drift from the
// actors it describes.

//sofa:compose name=MergeRegistryCluster pattern=owner_registry owner_outbox=merge_outbox result_op=MergeResult owner_prefix=Merge specs=merge_spec.go,registry_spec.go
//tla:model_set Workers = {w1}
//tla:model_set Tickets = {t1, t2}
//tla:model_set Claims = {c1, c2}
//tla:bound MaxQueue = 2
//tla:bound MaxOutbox = 2
//tla:bound MaxFaults = 2
//tla:wire_reply ClaimSlot = {Granted, Saturated}
//tla:wire_reply ReleaseSlot = {Freed, Failed}
//tla:wire_reply ReportSuspect = {Marked}

// RegistryActorBindings is the callee side of the cluster interaction graph.
// Each method is a type-level anchor: the cluster generator resolves the
// cross-actor call from the AST, so the bindings are never executed. They name
// the frozen production protocol types of the shared registry package, so a
// rename of ProcessRegistryActor's shared DTOs breaks this package at compile
// time.
type RegistryActorBindings struct{}

// OnClaimSlot binds ProcessRegistryActor.OnClaimSlot.
func (RegistryActorBindings) OnClaimSlot(req *regtypes.ClaimSlotReq) *regtypes.ClaimSlotResp {
	return &regtypes.ClaimSlotResp{}
}

// OnReleaseSlot binds ProcessRegistryActor.OnReleaseSlot.
func (RegistryActorBindings) OnReleaseSlot(req *regtypes.ReleaseSlotReq) *regtypes.ReleaseSlotResp {
	return &regtypes.ReleaseSlotResp{}
}

// OnReportSuspect binds ProcessRegistryActor.OnReportSuspect.
func (RegistryActorBindings) OnReportSuspect(req *regtypes.ReportSuspectReq) *regtypes.ReportSuspectResp {
	return &regtypes.ReportSuspectResp{}
}

// ClusterEnv is the environment assumption the cluster liveness property needs:
// Quiet is set once no new ticket is injected, which is what makes
// "eventually no claim is held" a reachable and stable obligation.
type ClusterEnv struct {
	Quiet bool
}

// ClusterTicketClaim returns the claim a ticket leases. The generator reads the
// flat ticket/claim alternation below, so the pairing is declared once instead
// of being inferred from identical identifiers.
func ClusterTicketClaim(ticket string) string {
	return actorspec.TicketClaim(ticket, "t1", "c1", "t2", "c2")
}

// ComposeMergeAndRegistry records the whole M2b cluster: the three synchronous
// edges from MergeActor to ProcessRegistryActor (each with its own transient
// policy) and the consuming REGISTRY_TO_OWNER outbox route that ends in
// MergeActor.OnWorkerDead.
func ComposeMergeAndRegistry(c *actorspec.ClusterCtx, merge MergeEffects, reg RegistryActorBindings) {
	actorspec.WireRPC(c, merge.ClaimSlot, reg.OnClaimSlot, actorspec.AllowTransientError(false))
	actorspec.WireRPC(c, merge.ReleaseClaim, reg.OnReleaseSlot, actorspec.AllowTransientError(true))
	actorspec.WireRPC(c, merge.ReportSuspect, reg.OnReportSuspect, actorspec.AllowTransientError(true))
	actorspec.WireOutbox(c, "ProcessRegistryActor", "REGISTRY_TO_OWNER", "MergeActor", "OnWorkerDead")
}

// ClusterInv_InFlightClaimConsistent asserts the owner never runs a ticket on a
// claim that is neither held nor awaiting release.
func ClusterInv_InFlightClaimConsistent(merge MergeCtrl, reg RegistryCtrl) bool {
	if merge.InFlight == "none" || merge.InFlightClaim == "none" {
		return merge.InFlight == "none" && merge.InFlightClaim == "none"
	}
	return reg.ClaimHeld[merge.InFlightClaim] || actorspec.SetHas(merge.PendingReleases, merge.InFlightClaim)
}

// ClusterLive_NoLeakedClaimWhenIdle asserts that once the cluster is quiet with
// an empty queue and no in-flight ticket, no claim stays leased to a retired
// worker. The antecedent deliberately excludes PendingReleases: a leaked lease
// is exactly what keeps a compensation entry behind, so requiring the
// compensation set to be empty would make the obligation vacuous on the states
// it has to catch. The rendered model additionally requires both outboxes and
// the in-flight RPC channel to be empty, which a ctrl projection cannot name.
func ClusterLive_NoLeakedClaimWhenIdle(merge MergeCtrl, reg RegistryCtrl, env ClusterEnv) bool {
	idle := env.Quiet && merge.InFlight == "none" && len(merge.Queue) == 0
	return actorspec.LeadsTo(idle, actorspec.AllClaimsReleased(reg.ClaimWorker))
}
