package taskregistry

import (
	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorspec"
)

// Compose declaration for the deterministic TaskActor x ProcessRegistryActor
// cluster. The model has no logical clock and no consuming outbox: it verifies
// that all three ClosedClaims close paths agree, that a closed ClaimKey never
// reopens, that at most one lease exists per ClaimKey, that cancelled claims
// converge to zero leases even under duplicate and replayed claims, that a
// higher same-owner generation holding a lease or reservation lets a network or
// stale Dapr reminder replay of its older generation be rejected or tombstoned
// without ever entering PendingQueue or ActiveDrain
// (ClusterInv_NoSupersededPendingOrDrain), and that an unrelated queued task is
// never starved by a ghost ActiveDrain (ClusterLive_NoGhostDrainStarvation).
//
//sofa:compose name=TaskRegistryCluster pattern=task_registry specs=../task/task_spec.go,../registry/registry_spec.go
//tla:model_set Workers = {w1, w2}
//tla:model_set Claims = {c1, c2, c3}
//tla:wire_reply ClaimSlot = {Granted}
//tla:wire_reply ReleaseSlot = {Freed}

// TaskActorRegistryBindings anchors the TaskActor side of the cluster's
// synchronous edges. The compose generator reads the method names from the
// typed wiring below, so renaming an edge breaks this package at compile time.
type TaskActorRegistryBindings struct{}

// ClaimSlot binds TaskActor's claim request edge to ProcessRegistryActor.
func (TaskActorRegistryBindings) ClaimSlot() {}

// ReleaseSlot binds TaskActor's lease release edge to ProcessRegistryActor.
func (TaskActorRegistryBindings) ReleaseSlot() {}

// RegistryActorBindings is the callee side of the TaskActor x
// ProcessRegistryActor cluster interaction graph. Each method is a type-level
// anchor: the cluster generator resolves the cross-actor call from the AST, so
// the bindings are never executed. They name the frozen production protocol
// types of the shared registry package, so a rename of ProcessRegistryActor's
// shared DTOs breaks this package at compile time.
type RegistryActorBindings struct{}

// OnClaimSlot binds ProcessRegistryActor.OnClaimSlot.
func (RegistryActorBindings) OnClaimSlot(req *regtypes.ClaimSlotReq) *regtypes.ClaimSlotResp {
	return &regtypes.ClaimSlotResp{}
}

// OnReleaseSlot binds ProcessRegistryActor.OnReleaseSlot.
func (RegistryActorBindings) OnReleaseSlot(req *regtypes.ReleaseSlotReq) *regtypes.ReleaseSlotResp {
	return &regtypes.ReleaseSlotResp{}
}

// ComposeTaskAndRegistry records the two synchronous TaskActor ->
// ProcessRegistryActor edges declared by the frozen task_registry pattern.
func ComposeTaskAndRegistry(c *actorspec.ClusterCtx, task TaskActorRegistryBindings, reg RegistryActorBindings) {
	actorspec.WireRPC(c, task.ClaimSlot, reg.OnClaimSlot)
	actorspec.WireRPC(c, task.ReleaseSlot, reg.OnReleaseSlot)
}
