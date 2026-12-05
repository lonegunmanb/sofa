# Tasks: Slice 061 (TDD ordered)

Tests are never optional. Each story lists RED test tasks before GREEN implementation tasks.
Every RED task was executed and observed failing for the expected reason (missing field /
function / predicate) before the matching GREEN task was started.

## Story 1 — Registry host-capability persistence and scheduling

- [x] T1.1 RED: `TestRegisterProcessPersistsHostSandboxCapability` in
  `internal/actor/registry/registry_test.go` registers a worker with
  `AllowHostSandbox: true`, asserts the flag round-trips through `ListProcesses`, and asserts a
  later registration with `AllowHostSandbox: false` clears it. Observed RED: `unknown field
  AllowHostSandbox in struct literal of type registry.RegisterProcessReq` and
  `registry.ProcessRecord has no field or method AllowHostSandbox`.
- [x] T1.2 RED: `TestClaimSlotRequireHostSandboxSelectsOnlyCapableWorker` registers a healthy,
  lightly loaded `AllowHostSandbox:false` worker plus a more loaded `AllowHostSandbox:true`
  worker and asserts a `RequireHostSandbox:true` claim is granted to the capable worker only.
  Observed RED: `unknown field RequireHostSandbox in struct literal of type registry.ClaimSlotReq`.
- [x] T1.3 RED: `TestClaimSlotRequireHostSandboxDeniedWithoutCapableWorker` asserts
  `Granted:false` with a retry reason when every healthy worker has `AllowHostSandbox:false`,
  and that a normal (non-host) claim is still granted to the same worker. Observed RED: same
  unknown-field compile error.
- [x] T1.4 GREEN: `internal/actor/registry/types.go` adds `AllowHostSandbox` to
  `ProcessRecord` / `RegisterProcessReq` and `RequireHostSandbox` to `ClaimSlotReq` (all
  `omitempty`, additive, wire compatible).
- [x] T1.5 GREEN: `internal/actor/registry/actor.go` persists the flag on both the create and
  the re-registration paths and threads `RequireHostSandbox` into the selection predicate; a
  host-only claim with no capable worker returns `Granted:false` with
  `no healthy worker allows host sandbox execution (requires --allow-host-sandbox)`.
- [x] T1.6 REFACTOR: selection filters are passed as a small `claimFilter` value instead of
  growing the positional parameter list; the load-balancing score is untouched.

## Story 2 — Control-plane API admission gate

- [x] T2.1 RED: `TestRuns_HostSandboxGuardRequiresDevMode` (first subtest, in
  `internal/server/server_test.go`) asserts the exact body message
  `sandbox runtime "host" requires "sofa server --dev" or "--allow-host-sandbox"` on HTTP 422.
  Observed RED: `c.AllowHostSandbox undefined (type *server.Config has no field or method
  AllowHostSandbox)`.
- [x] T2.2 RED: subtests `distributed --allow-host-sandbox accepts root host sandbox`,
  `... accepts a nested module host sandbox`, `... accepts host sandbox referenced by a tool
  action` assert HTTP 201 with `DevMode:false, AllowHostSandbox:true`. Observed RED: same.
- [x] T2.3 RED: `internal/server/vars_fork_test.go` fork-gate assertion updated to the same
  exact message, proving the second gate site shares one predicate.
- [x] T2.4 GREEN: `internal/server/server.go` adds `Config.AllowHostSandbox`.
- [x] T2.5 GREEN: `internal/server/handlers.go` adds the frozen `hostSandboxRejection` message
  and a `(s *Server) hostSandboxAllowed()` helper; the run-create gate and the
  `vars_handlers.go` fork gate both use it.

## Story 3 — Actor host claims and architecture relaxation

- [x] T3.1 RED: `internal/actor/node/node_test.go` claim assertions record
  `RequireHostSandbox` and `RequiredArch` for a host sandbox dispatch and for a container
  sandbox dispatch. Observed RED: `unknown field RequireHostSandbox in struct literal of type
  registry.ClaimSlotReq`.
- [x] T3.2 RED: `internal/actor/merge/merge_test.go` claim assertions record the same for a
  host `ticket.Sandbox` and a container `ticket.Sandbox`. Observed RED: same.
- [x] T3.3 GREEN: `internal/actor/node/actor.go` resolves the selected sandbox
  (`workerspec.BlockAddress(spec.Worker.Sandbox)`) against `spec.Sandboxes` and sets
  `RequireHostSandbox: true` plus `RequiredArch: ""` when the runtime is
  `sandboxspec.HostRuntime`.
- [x] T3.4 GREEN: `internal/actor/merge/actor.go` does the same from `ticket.Sandbox`.
- [x] T3.5 REFACTOR: lease/idempotency paths untouched; only the claim request literal changed.

## Story 4 — Worker execution gate

- [x] T4.1 RED: `internal/worker/daemon/daemon_test.go` `newHarness` widened to
  `newHarness(t, devMode, allowHostSandbox)`; the matrix asserts `start_node` and
  `run_merge_candidate` are rejected for `DevMode:false, AllowHostSandbox:false` and accepted
  for `DevMode:false, AllowHostSandbox:true` (including a host-only qc sandbox next to a
  container worker sandbox). Observed RED: `unknown field AllowHostSandbox in struct literal of
  type daemon.Options`.
- [x] T4.2 RED: `allow-host-sandbox executes the host tool` in
  `TestWorkerDaemon_ExecuteActionRejectsHostToolSandboxWhenNotDevMode`. Observed RED: same.
- [x] T4.3 RED: `TestWorkerDaemon_PollTrapProbeRejectsHostSandboxOutsideDevMode` split into
  `default worker rejects a host probe sandbox` and `allow-host-sandbox runs the host probe
  sandbox` (asserts `resp.State == "PASS"`). Observed RED: same.
- [x] T4.4 RED: `rejection reason names the --allow-host-sandbox remedy`. Observed RED: same.
- [x] T4.5 GREEN: `daemon.Options.AllowHostSandbox` plus a single
  `(d *WorkerDaemon) hostSandboxAllowed()` predicate consumed by `rejectHostSandboxes`, the
  `execute_action` tool gate, the `poll_trap` probe gate, and both `AllowHost:` runtime
  options.
- [x] T4.6 GREEN: both `RegisterProcessReq` literals (`Start`, `selfFenceAndRotate`) forward
  `AllowHostSandbox` so the capability advertised at registration matches the daemon gate.

## Story 5 — CLI flags and wiring

- [x] T5.1 RED: `TestWorkerAllowHostSandboxFlagWiresDaemonAndCapability` asserts
  `--allow-host-sandbox` sets `daemon.Options.AllowHostSandbox` and that the probed `runtime`
  attribute contains `host` only when the flag is set. Observed RED: `undefined:
  ResolveAllowHostSandbox` / missing `daemon.Options` field.
- [x] T5.2 RED: `TestWorkerDefaultDoesNotAllowHostSandbox` and
  `TestWorkerHelpExposesAllowHostSandboxFlag` pin the safe default and flag registration.
- [x] T5.3 RED: `TestResolveAllowHostSandbox` (in `internal/cli/server_cmd_test.go`) covers
  flag > env > false precedence, `--dev` forcing true last, and an invalid env value
  producing an error that names `SOFA_ALLOW_HOST_SANDBOX`.
- [x] T5.4 RED: `internal/cli/server_host_sandbox_wiring_test.go` captures
  `devServerConfig` / `distributedServerConfig` through injectable seams and asserts the dev
  path always yields `AllowHostSandbox:true` while the distributed path follows
  flag/env/default. Observed RED: `undefined: runDevServerFn`,
  `undefined: runDistributedServerFn`, `devServerConfig has no field AllowHostSandbox`.
- [x] T5.5 GREEN: `internal/cli/worker_cmd.go` adds the flag and forwards it to
  `hostCapacityFlags.AllowHostSandbox` and `daemon.Options.AllowHostSandbox`.
- [x] T5.6 GREEN: `internal/cli/server_cmd.go` adds the flag, the exported
  `ResolveAllowHostSandbox` resolver, `AllowHostSandbox` on both config structs, `--dev`
  forcing true, and the `runDevServerFn` / `runDistributedServerFn` seams.
- [x] T5.7 REFACTOR: `envOrDefault` reused for the env lookup; no new dependency.

## Story 6 — Contract documentation

- [x] T6.1 `docs/hcl-contract.md`: host `runtime` rows describe the dual gate, `--dev`
  auto-true, capability advertisement and the new 422 message.
- [x] T6.2 `docs/architecture-contract.md` §4.1: distributed host dispatch documents the
  dual-sided opt-in, the registry capability field, the no-fallback queueing rule and the
  `RequiredArch` relaxation for host claims (heterogeneous cluster dispatch).

## Verification

Executed from the repository root, in this order, after the REFACTOR step.

- [x] T7.1 `gofmt -l .` → **no output** (no unformatted files).
- [x] T7.2 `go vet ./...` → **exit 0**, no diagnostics.
- [x] T7.3 `go test ./... -count=1` → **55 packages `ok`**, zero `FAIL`. The six packages this
  slice touches pass directly:
  `ok internal/actor/registry`, `ok internal/actor/node`, `ok internal/actor/merge`,
  `ok internal/server`, `ok internal/worker/daemon`, `ok internal/cli`.
- [x] T7.4 RED evidence (recorded before GREEN, one command per package):
  - `go test ./internal/actor/registry/ -run HostSandbox -count=1` →
    `unknown field AllowHostSandbox in struct literal of type registry.RegisterProcessReq`,
    `registry.ProcessRecord has no field or method AllowHostSandbox`,
    `unknown field RequireHostSandbox in struct literal of type registry.ClaimSlotReq` (build failed).
  - `go test ./internal/server/ -run HostSandbox -count=1` →
    `c.AllowHostSandbox undefined (type *server.Config has no field or method AllowHostSandbox)`.
  - `go test ./internal/worker/daemon/ -run 'HostSandbox|HostToolSandbox' -count=1` →
    `unknown field AllowHostSandbox in struct literal of type daemon.Options`.
  - `go test ./internal/cli/ -run 'AllowHostSandbox|HostSandbox' -count=1` →
    `undefined: runDevServerFn`, `undefined: runDistributedServerFn`,
    `devServerConfig has no field or method AllowHostSandbox`.
  - `go test ./internal/actor/node/ -run ClaimRequestsHostCapability -count=1` →
    `claim.RequireHostSandbox undefined (type registry.ClaimSlotReq has no field or method
    RequireHostSandbox)`.
  - `go test ./internal/actor/merge/ -run ClaimRequestsHostCapability -count=1` →
    `claims[0].RequireHostSandbox undefined (type registry.ClaimSlotReq has no field or method
    RequireHostSandbox)`.
- [x] T7.5 `go run ./scripts/build-webui.go` → command **succeeds** (vite build + dist sync), but it
  is **not a no-op on this baseline**. Investigation: `git ls-tree HEAD -- web/src` contains
  `web/src/views/RunDetailView.vue` while `git ls-tree HEAD -- internal/webui/dist` only contains
  `index.html`, `assets/index-CpLlfORu.js`, `assets/index-DkMFr153.css` and `.keep` — i.e. the
  committed embedded bundle predates the lazy `RunDetailView` chunk. That drift is pre-existing
  and unrelated to this slice (this slice changes no `web/` file). Rebuilding rewrote
  `internal/webui/dist` (new content hashes + new `RunDetailView-*` chunks), so the generated
  output was **reverted to the committed bytes** to keep the change surgical: `web/dist` was
  removed and `internal/webui/dist` was restored from `HEAD`. Final `git status --porcelain`
  lists only this slice's 7 files and **no** `web/` or `internal/webui/` entry.
  Note: `npm ci --prefix web` was needed because `web/node_modules` was absent in this
  environment; `node_modules/` is git-ignored so it does not affect the diff.
- [x] T7.6 Scope check: `git status --porcelain` at hand-off lists exactly
  `docs/architecture-contract.md`, `docs/hcl-contract.md`, `internal/actor/merge/actor.go`,
  `internal/cli/server_cmd.go`, `internal/cli/worker_cmd.go`, `internal/cli/worker_cmd_test.go`,
  `internal/worker/daemon/daemon.go` — no `web/`, no `.git/`, no `.sofa/`, no other slice.

## Story 7 — QC round 1 repair: capability-aware idempotent lease reuse

- Finding: `QC-001` [BLOCKER] `spec_and_contracts/idempotent-claim-capability-bypass` —
  `ClaimSlot` returned an existing `LeaseKeys` entry **before** the `RequireHostSandbox`
  predicate from `selectLeastLoadedWorker` was consulted, so a host claim could be served by a
  worker whose `AllowHostSandbox` was `false` (or had been withdrawn), violating INV-3 and the
  eligibility rule in `contracts/slot-claim.md`.
- Verdict: **accepted as a genuine invariant gap** (not disputed).

- [x] T8.1 RED — add
  `TestClaimSlotRequireHostSandboxRejectsIdempotentLeaseOnWithdrawnCapability` to
  `internal/actor/registry/registry_test.go`: register `w1` with
  `AllowHostSandbox: true`; host-claim `leaseKey` (granted); repeat the same host claim
  (idempotent reuse, same `LeaseID`); re-register the **same** `ProcessID` with
  `AllowHostSandbox: false`; host-claim the **same** `LeaseKey` again.
  Run: `go test ./internal/actor/registry/ -run RejectsIdempotentLease -count=1` →
  ```text
  --- FAIL: TestClaimSlotRequireHostSandboxRejectsIdempotentLeaseOnWithdrawnCapability (0.00s)
      registry_test.go:1529:
          Error:       Should be false
          Messages:    a host claim must never reuse a lease held by a non-capable worker
  FAIL
  ```
  The failure is exactly the bypass: the withdrawn-capability host claim returned
  `Granted: true`. It also proves a same-`ProcessID` re-registration really does flip the
  persisted capability, so the scenario is reachable in production, not just in tests.
- [x] T8.2 GREEN — in `ClaimSlot`'s non-DEAD reuse branch (`internal/actor/registry/actor.go`),
  fail closed when `req.RequireHostSandbox && !proc.AllowHostSandbox`: return
  `Granted: false` with `hostSandboxClaimDeniedReason` and leave the lease **intact** (no
  `removeLeaseLocked`, no `delete(state.LeaseKeys, …)`), because — unlike the DEAD-owner branch
  — that worker may still be executing the task, so releasing or transferring the slot would
  risk double execution.
- [x] T8.3 Re-run the RED command → `--- PASS: TestClaimSlotRequireHostSandboxRejectsIdempotentLeaseOnWithdrawnCapability`,
  `ok github.com/lonegunmanb/sofa/internal/actor/registry`.
- [x] T8.4 Preserved-behaviour assertions in the same test: a still-capable worker stays
  idempotently granted with an identical `LeaseID`; a non-host claim on the same `LeaseKey`
  after the denial still resolves to the **original** `LeaseID`/`ProcessID` (lease survived);
  `ListProcesses` shows exactly one lease (the denial created none).
- [x] T8.5 Contract/spec sync: `contracts/slot-claim.md` invariant 2 is now
  "Idempotency (capability-aware)" (same predicates as fresh allocation; fail closed with the
  lease left intact) and invariant 3 records that the reuse path neither deletes nor reassigns
  the pre-existing lease; `spec.md` INV-3 now states the predicate applies to **every** grant
  path including idempotent `lease_key` reuse.
- [x] T8.6 Re-run the full gates after the repair:
  - `gofmt -l .` → no output
  - `go vet ./...` → exit 0
  - `go test ./... -count=1` → **55 packages `ok`**, zero failures
- [x] T8.7 Scope: the repair touches only `internal/actor/registry/actor.go`,
  `internal/actor/registry/registry_test.go`, `specs/061-*/{spec.md,tasks.md,contracts/slot-claim.md}`
  and the summary artifact — no `web/`, no `.git/`, no `.sofa/`, no other slice.
