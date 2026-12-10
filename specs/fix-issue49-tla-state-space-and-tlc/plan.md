# Implementation Plan: Issue #49 — TLA+ state space, liveness and TLC runner

**Feature Directory**: `specs/fix-issue49-tla-state-space-and-tlc/`
**Spec**: `specs/fix-issue49-tla-state-space-and-tlc/spec.md`

## Approach

Fix the three independent problem families at their own layer, then prove the result by regenerating
every committed artifact and running the real model checker:

1. **Runner layer** (`internal/tlcrunner/runner.go`) — make the invocation parallel, heap-bounded and
   liveness-deferred. This is a pure argument-construction change; the mount layout, runtime
   detection and lock schema stay untouched.
2. **Generator layer** (`internal/specgen/`) — stop producing the three abstraction defects that
   multiplied the state space (stale idle `PinID` slots, unconditional `WF_vars`, oversized
   `MaxOutbox`) and fix the compose template's declaration order so SANY accepts the module.
3. **Contract layer** (`contracts/actors/`) — remove the bogus `SingleFlight` markers, replace the
   over-eager ghost effects with control-state guards, turn the two corrupting `case` bodies into
   no-ops, and tighten the model bounds.
4. **Evidence layer** — regenerate the Go actors and TLA models, stamp `proofs.lock.json` with real
   `distinct_states`, restore the CI triggers, and add the Tier-1 regressions.

## Design decisions

- **`-Xmx`/`-workers`/`-lncheck` before `-deadlock`.** `smart_test.go` asserts on the space-joined
  argument string and expects `-deadlock <file>` last; inserting the new flags earlier keeps that
  invariant and mirrors TLC's own documented usage.
- **`-lncheck final`.** Checking liveness once after the reachable graph is complete removes the
  repeated behaviour-graph construction TLC performs during BFS, with no loss of completeness.
- **Idle `SingleFlight` arg reset.** `sf_*_arg*' = "none"` on `pc' = "IDLE"` is the only sound way to
  collapse the idle cartesian product: the pinned values are meaningless once the chain is back in
  `IDLE`, so keeping them reachable only clones business states.
- **`MaxOutbox` default stays `3`.** `internal/specgen/formal_negative_control_test.go` rewrites the
  literal `"MaxOutbox == 3"` to prove that shrinking the bound is what unmasks a missing guard, so the
  default must not move; `//tla:bound MaxOutbox = N` is the opt-in override and the render loop skips
  the name to avoid a duplicate definition.
- **`WF_vars` scope.** Fairness is only claimed for transitions the actor itself controls: the
  `SingleFlight` Stage0/Resume pair and reminder-driven actions. Attaching it to external RPCs made
  `Live_DrainEventuallyClears` vacuously satisfiable by an obliging outside world and cost ~10x.
- **Plain `if`, never `BranchRequire`, for merge ghost-effect gates.** Go's generated merge domain
  legitimately returns stale verdicts (`MergeReportStale`, `MergeCancelAbsent`,
  `MergeWorkerDeadIgnored`); a `BranchRequire` failure would surface `actorrt.ErrGuardRejected` on a
  normal RPC. The guard therefore sits inside the settled/queued branch as an ordinary conditional,
  which is what the TLA projection needs and what Go tolerates.
- **Drop `SingleFlight` from `OnClaimSlot` / `OnReportProbeResults`.** These are zero-cut-point,
  zero-`WakeSelf` inbound RPCs. In TLA+ the `Stage0_*` guard is unreachable, so the actions were dead
  and the generated `Live_*Progress` properties unsatisfiable; in Go the coalescer returned
  `(nil, nil)` and dropped a concurrent lease. Neither side has any reason to keep the marker.
- **`SweepSkipped` / `ProbeStale` become no-ops.** `SweepSkipped` used to set `DrainPhase = "IDLE"`
  while leaving `DrainActive` true (violating `Inv_ConsistentDrainState`); `ProbeStale` used to write
  a worker ID into the lease-keyed `ClaimWorker` map. Both are corrupting, so removing the body is
  the fix rather than adding another guard.
- **Lock stamping without a container runtime.** The sandbox has no `podman`/`docker`, so
  `sofa-spec-gen --verify --update-lock` cannot run. The lock is instead produced by
  `tlcrunner.LoadLock` → `ComputeModelArtifactSHA256` → `SaveLock` (the canonical writer, so field
  order and indentation are preserved) using the `distinct_states` reported by the direct TLC runs,
  which used the same pinned jar and the exact flags the runner builds.

## Regeneration and verification sequence

```bash
# 1. Go actors first (the --verify path compares the on-disk generated files for drift).
go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go    --go-out internal/actor/gen/merge
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out internal/actor/gen/registry

# 2. TLA modules + configs (fingerprints only; distinct_states needs a container runtime).
bash scripts/fetch-tla2tools.sh
go run ./cmd/sofa-spec-gen \
  --spec contracts/actors/merge_spec.go \
  --spec contracts/actors/registry_spec.go \
  --compose contracts/actors/merge_registry_compose.go \
  --tla-out verification/tla/generated

# 3. Real model checking, directly on the pinned jar with the runner's flags
java -Xmx4g -XX:+UseParallelGC -cp tools/tla/tla2tools.jar tlc2.TLC \
  -workers auto -lncheck final -metadir /tmp/tlc-meta-<model> \
  -config verification/tla/generated/<Model>.cfg -deadlock verification/tla/generated/<Model>.tla

# 4. Stamp proofs.lock.json through the canonical tlcrunner writer with the measured counts.

# 5. Gates
go run ./cmd/hookspurity ./internal/actor/...
go test ./internal/tlcrunner/... ./internal/specgen/... ./cmd/sofa-spec-gen/... \
        ./internal/actor/gen/merge/... ./internal/actor/gen/registry/... -count=1
go test -race ./internal/actor/gen/registry/... -count=1
go test -tags formal ./internal/specgen/... ./internal/actor/gen/merge/... \
        ./internal/actor/gen/registry/... -run TestFormal -count=1
go run ./scripts/check-go-quality.go
```

## Risks and mitigations

- **Weakening a production guard to shrink TLA.** Mitigated by keeping every gate as an ordinary `if`
  and by proving the Go actors still pass their behavioural suites plus the new concurrent-claim
  regression.
- **Removing `SingleFlight` regressing the "one background chain at a time" invariant.** Only the two
  inbound RPCs lose it; the three real merged loops (`TryDispatch`, `LaunchClaimed`, `SweepReleases`)
  keep it, and their `sfRunning_*` coalescing is untouched.
- **A tighter bound hiding a real bug.** The safety invariants and liveness properties are unchanged;
  only the numeric domains shrank, and the negative-control mutation suite still catches a removed
  guard because the default `MaxOutbox` stays `3`.
- **No container runtime in the sandbox.** Compensated by running the same jar with the same flags
  directly; all three distinct-state counts and all three fingerprints match the Issue #49 reference,
  so the artifacts are byte-identical to the reviewed ones.
