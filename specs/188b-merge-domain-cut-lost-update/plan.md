# Plan — Slice 188b

## Change

`nib/specgen/gen_go.go` — `renderDomainMutation`:

- remove the `cut := g.action == nil || len(g.action.EffectsCalls) > 0` branch, its
  `g.emitCut()` and the post-call `g.emitReload()`;
- clone and call under the held turn lock; unlock on the clone/call error paths exactly like
  the zero-cut lowering already did;
- document that a `Domain` decision is pure and must never run in an unlocked window.

## Regeneration

```
go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --go-out internal/actor/gen/merge
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out nib/actor/gen/registry
go run ./cmd/sofa-spec-gen --spec contracts/actors/publication_spec.go --go-out internal/actor/gen/publication
```

Only the merge actor changes (8 domain mutations in `TryDispatch`/`LaunchClaimed`). Registry
declares zero Effects methods; publication's single Effects action has no Domain mutation.

## Regression proof

- Red: `TestGenGo_Slice188bEffectDrivenDomainDecisionStaysLocked` against the old emitter —
  `runTryDispatchOnce` clones `sfDomIn2` directly after `a.turnMu.Unlock()` (line 77).
- Red (behavioural): `TestGeneratedMergeActor_SerialDispatchAndDeduplication` loses tickets
  within ~6 iterations under 16 busy loops.
- Green: 8000 iterations of the same scenario under the same load, 30 package runs, and the
  full `internal/specgen` suite.

## Risks

- Lock hold time grows by one JSON clone + one pure method per domain mutation. Every
  generated mutation already clones under the lock in the zero-cut lowering, and Dapr
  serialises actor turns per instance, so no legal execution latency path changes.
- No TLA+ artifact or `proofs.lock.json` entry depends on the Go cut layout.
