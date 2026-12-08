# Plan: Slice 129 — `--compose` cluster compilation (M2b)

**Feature**: `specs/129-specgen-compose-merge-registry-cluster/`
**Blueprint**: `docs/stage9/129-specgen-compose-merge-registry-cluster.md`
**Research**: `research.md` (R2 skeleton+substitution, R7 safety proof, R8 liveness proof, R9 ledger
without a container, D1–D7 deviations in §4)

## 1. Execution order (strict Red → Green → Refactor)

| Step | Work | Verification |
| :--- | :--- | :--- |
| 1 | Read the blueprint, `docs/stage9/README.md`, `model-driven-actor-codegen-design.md` and the shipped `internal/specgen/{parser,validate,gen_tla}.go`, `internal/tlcrunner/smart.go`, `contracts/actors/{merge,registry}_spec.go` | — |
| 2 | **Red**: `internal/actorspec/compose_test.go` (nil-safe markers, `WireRPC` name resolution, option recording) | `go test ./internal/actorspec/` → undefined `ClusterCtx` |
| 3 | **Green**: `internal/actorspec/compose.go` | `go test ./internal/actorspec/ -count=1` |
| 4 | Refactor `internal/specgen/parser.go` to expose `parseModelSetLiteral`/`parseModelBoundValue` and to record `//sofa:compose_only` | `go test ./internal/specgen/ -count=1` (no message change) |
| 5 | Author `contracts/actors/merge_spec.go` (`//sofa:compose_only`, `MergeCtrl`, `MergeDomain`, `MergeEffects` + `//tla:rpc`, 3 actions, 2 predicates) and `contracts/actors/merge_registry_compose.go` (header, model sets, bounds, `//tla:wire_reply`, typed wiring, 2 cluster predicates) | `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --check` → `[SPEC001]`–`[SPEC007]` clean |
| 6 | Implement `internal/specgen/compose.go` (`ComposeUnit`, `ParseComposeFile`, participants, wires, outbox, ticket claims, `validate()` fail-closed) | `go test ./internal/specgen/ -run Compose` |
| 7 | **Red/Green**: render the module by hand once (`MergeRegistryCluster.tla`, 21 actions, 12 variables), hand-verify every action's `UNCHANGED` coverage, then freeze it as `gen_compose_template.go` behind `gen_compose.go`'s placeholder substitution | rendered module parses; `gofmt -l` clean |
| 8 | **Green**: `internal/specgen/gen_compose_test.go` — typed interaction graph, deterministic bytes, `.cfg` invariants/properties, 8 fail-closed mutations, non-compose rejection | `go test ./internal/specgen/ -count=1` |
| 9 | Wire the CLI: repeatable `--compose`, bare `--verify` discovery, `--go-out`+`--compose` rejection, `ir.ComposeOnly` skipping, `Kind: "compose"` artefacts with participant `Actors` and participant `GoFiles` | `go test ./cmd/sofa-spec-gen/ -count=1` |
| 10 | Close the incremental-verification hole: a ledger record with `distinct_states <= 0` must be re-verified (**Red** first, then the new `case` in `SelectAffectedModels`) | `go test ./internal/tlcrunner/ -count=1` |
| 11 | Regenerate for real and stamp the ledger (`verification/tla/generated/MergeRegistryCluster.{tla,cfg}` + the `compose` record) | `git status` shows `ProcessRegistry.*` unchanged; `TestCommittedLedgerCoversTheComposeModel` green |
| 12 | **Formal**: `internal/specgen/formal_compose_test.go` behind `//go:build formal` — positive run plus the missing-lease (safety) and leaked-claim (liveness) negative controls, each mutating exactly one fragment | `go vet -tags formal ./internal/specgen/`; skips cleanly without a jar |
| 13 | Scripts + workflow: `--compose` in `scripts/verify-tla.{sh,ps1}`, `--ci`/`--base-ref`/`--force` flags, `.github/workflows/formal-actor-specs.yml` | `bash -n scripts/verify-tla.sh`; YAML reviewed against the blueprint's path list |
| 14 | Full quality gate | `gofmt -l`, `go vet ./...`, `go test ./... -count=1`, `go run ./cmd/hookspurity ./internal/actor/...`, `go run ./scripts/check-go-quality.go` |

## 2. File-level design

### 2.1 `internal/actorspec/compose.go` (compile-time wiring API)

```
ClusterCtx{Name, RPCCalls []WireRecord, Outboxes []OutboxWire}
WireRecord{Caller, Callee, AllowTransientError}      // filled by WireRPC
OutboxWire{From, Boundary, To, Handler}              // filled by WireOutbox
WireOption · AllowTransientError(bool)
WireRPC(c *ClusterCtx, caller, callee any, opts ...WireOption)   // nil-safe
WireOutbox(c *ClusterCtx, from, boundary, to, handler string)     // nil-safe
InFlightRPC / UnconsumedOutbox / SingleFlightPC      // predicate markers, always false at runtime
AllClaimsReleased(claimWorker map[string]string) bool
TicketClaim(ticket string, pairs ...string) string
```

`callableName` (method value → `MergeEffects.ClaimSlot`, bound method → receiver type) uses reflection
plus `runtime.FuncForPC` and strips the `-fm` suffix, so the wiring is type-checked by the compiler and
readable by the AST scanner without string literals for the caller.

### 2.2 `contracts/actors/merge_registry_compose.go` (single cluster declaration)

```
//sofa:compose name=MergeRegistryCluster specs=merge_spec.go,registry_spec.go
//tla:model_set Workers = {w1} / Tickets = {t1, t2} / Claims = {c1, c2}
//tla:bound MaxQueue = 2 / MaxOutbox = 2 / MaxFaults = 2
//tla:wire_reply ClaimSlot = {Granted, Saturated}
//tla:wire_reply ReleaseSlot = {Freed, Failed}
//tla:wire_reply ReportSuspect = {Marked}
RegistryActorBindings{OnClaimSlot, OnReleaseSlot, OnReportSuspect}   // type anchors
ClusterEnv{Quiet bool}
ClusterTicketClaim(ticket) → actorspec.TicketClaim(ticket, "t1","c1","t2","c2")
ComposeMergeAndRegistry(c, merge MergeEffects, reg RegistryActorBindings)
ClusterInv_InFlightClaimConsistent(merge, reg) / ClusterLive_NoLeakedClaimWhenIdle(merge, reg, env)
```

### 2.3 `internal/specgen/{compose,gen_compose,gen_compose_template}.go`

- `compose.go` — `ComposeUnit{Name, File, Specs, Participants, ModelSets, ModelBounds, ReplyDomains,
  Wires, Outboxes, TicketClaims}`, `ParseComposeFile`, `resolveComposeParticipants`,
  `participantActor`, `collectComposeWiring`, `composeWire`, `composeOutbox`, `composeTicketClaims`,
  `selectorName`/`selectorText`/`stringLiteral`, `validate()` (fail closed), `modelSet`, `modelBound`,
  `replyValues`, `ops`, `ticketClaimPairs`.
- `gen_compose.go` — `GenerateCompose(unit) (tla, cfg []byte, err)`; placeholders `%MODULE%`,
  `%DIRECTIVES%`, `%OPS%`, `%REPLY_VALUES%`, `%TICKET_CLAIM%`, `%INIT_QUEUE%`, `%REPLY_DOMAINS%`;
  `renderConfig` emits `SPECIFICATION Spec`, `INVARIANTS TypeOK +
  ClusterInv_InFlightClaimConsistent`, `PROPERTIES ClusterLive_NoLeakedClaimWhenIdle`.
- `gen_compose_template.go` — the frozen joint module: 12 variables, the uniform packet shape, 21
  actions (8 registry, 12 merge, `Quiesce`), `Spec == Init /\ [][Next]_vars /\ 21 × WF_vars`, and the two
  cluster predicates.

### 2.4 `internal/tlcrunner/smart.go` (one new rule)

`SelectAffectedModels` gains `case recorded.DistinctStates <= 0:` → "proofs.lock.json records no TLC
state count yet", so a committed placeholder is re-verified until a real TLC run stamps a positive count.
`AffectedModelNames` already propagates a single-actor change to every compose model naming that actor;
the cluster record's `Actors` are the participant `//sofa:actor type=` values, which is what makes the
propagation work for the real declaration.

### 2.5 Verification artefacts

- `verification/tla/generated/MergeRegistryCluster.{tla,cfg}` — generated, never hand-edited.
- `verification/tla/generated/proofs.lock.json` — a `compose` record with the real fingerprint and
  `distinct_states: 0` (R9).
- `internal/specgen/formal_compose_test.go` — `//go:build formal`.

## 3. Risks and mitigations

| Risk | Mitigation |
| :--- | :--- |
| The joint model is hand-frozen, so a wrong guard would be "proven" wrongly | Every cluster-specific datum is substituted from the declaration; 8 fail-closed mutation cases; both cluster predicates are hand-proved in `research.md` §R7/§R8, and each is refuted by a dedicated formal mutant. |
| The liveness obligation is vacuous | The antecedent requires channels to be empty, never `pending_releases = {}`; the leak mutant proves the property is falsifiable (`research.md` §R8). |
| No container/Java on the development host, so the shipped model is never machine-checked here | `distinct_states: 0` + the re-verify rule (R9); `scripts/verify-tla.*` and the CI workflow run the real TLC, and `TestCommittedLedgerCoversTheComposeModel` fails the moment the record stops describing the generated bytes. |
| A cluster edit drags in every participant | `kind = compose` never exports actors into the contagion set (`research.md` §R10). |
| The compose file silently drifts from the actors it describes | The wiring is typed: `merge.ReleaseClaim` and `reg.OnReleaseSlot` must exist and match, so `go build ./contracts/...` fails first. |
| `--verify` without `--spec` (blueprint §4 gate 5) had no way to find the files | A bare `--verify` discovers `contracts/actors/*_spec.go` and `*_compose.go` in sorted order. |

## 4. Deviations from the blueprint (all deliberate)

- **D1 — two ledger models, not three.** Slice 127 shipped no `Merge.tla` (its codegen tasks are
  recorded as blocked), so `proofs.lock.json` holds `ProcessRegistry` and `MergeRegistryCluster`.
- **D2 — one shared `--tla-out` directory.** Blueprint §4 gate 1 uses per-model directories; the ledger
  is a single file keyed by model name, so per-model directories would produce identical artefacts in
  different places and an incoherent drift gate.
- **D3 — `--spec merge_spec.go --go-out internal/actor/merge` is not run.** `merge_spec.go` is
  `//sofa:compose_only`; the merge package is still hand-written (slice 127) and generated files would
  not compile there. The CLI skips compose-only specs in the Go and per-actor TLA backends.
- **D4 — the cluster skeleton is frozen text, not a merge of the two participant modules.** `research.md`
  §R2 explains why no participant module exists to merge.
- **D5 — the safety invariant omits the blueprint's "notice still in the outbox/network" disjunct.** It
  would weaken the invariant into near-vacuity (`research.md` §R7).
- **D6 — `scripts/verify-tla.*` keep `--check-lock` as the default.** The blueprint's row says the
  default should be `--update-lock`; a gate that stamps the ledger by default hides the exact drift it
  exists to catch. `--update-lock`, `--force` and `--ci`/`--base-ref` are all one flag away.
- **D7 — the workflow's `paths` list uses `internal/actor/process/**`** (the real slice-128 package) in
  addition to the blueprint's `internal/actor/registry/**`, and adds a final formal negative-control
  step after the three prescribed steps.
