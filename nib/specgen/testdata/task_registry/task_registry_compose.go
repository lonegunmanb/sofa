package actors

// Deterministic TaskActor x ProcessRegistryActor cluster: no logical clock and
// no consuming outbox, only the three ClosedClaims release paths.

//sofa:compose name=TaskRegistryCluster pattern=task_registry specs=task_spec.go,registry_spec.go
//tla:model_set Workers = {w1, w2}
//tla:model_set Claims = {c1, c2}
//tla:wire_reply ClaimSlot = {Granted}
//tla:wire_reply ReleaseSlot = {Freed}

func ComposeTaskAndRegistry(c, task, reg any) {
	actorspec.WireRPC(c, task.ClaimSlot, reg.OnClaimSlot)
	actorspec.WireRPC(c, task.ReleaseSlot, reg.OnReleaseSlot)
}
