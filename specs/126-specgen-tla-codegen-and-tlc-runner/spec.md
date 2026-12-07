# Spec: Slice 126 — `internal/specgen` TLA+ backend, zero-ABA reduction, containerised TLC runner

**Feature**: `specs/126-specgen-tla-codegen-and-tlc-runner/`
**Blueprint**: `docs/stage9/126-specgen-tla-codegen-and-tlc-runner.md`
**Design**: `docs/stage9/model-driven-actor-codegen-design.md` §1.1, §3.3, §5
**Depends on**: `124` (`specgen.ActorSpecIR` + `[SPEC001]`–`[SPEC007]`), `125` (`gen_go.go`)

## 1. Problem statement

Slice `124` proved an actor spec legal and slice `125` turned it into production Go. Both are still
unguarded against the failure mode that motivates the whole model-driven track: an actor state
machine that *looks* correct in Go but starves a queue, leaks an epoch, or silently accepts a stale
reminder. Only an exhaustive model check can catch that, so this slice closes the loop by generating
a TLA+ module from the same IR and running `tlc2.TLC` over it in a container.

Four modelling traps have to be solved inside the generator, because the naive translation is
*worse than useless* — it produces a module that passes:

- **a wake bit that starts itself.** If `Stage 0` may begin from `"IDLE"` unconditionally, an action
  that forgets `s.WakeSelf` after abandoning the queue head is never explored, so the liveness bug
  stays invisible. The model must gate every stage-0 transition on an explicit `sf_<act>_wake` bit
  (or a retry reminder) and must *consume* that bit on entry.
- **grow-only channels.** If `outbox` only ever grows, every "eventually acked" property is trivially
  true. The model must reproduce `actorrt`'s head-ordered contract: `PublishHeadOutbox` copies
  `Head(outbox)` into `network` while leaving `outbox` untouched, and `SettleNetworkMsg` removes the
  message from `network` *and* pops the head of `outbox`.
- **quantified `EXCEPT`.** A `for k, v := range ctrl.M { if cond { MapSet(...) } }` translated as
  `\A k \in Keys : state' = [state EXCEPT !.m[k] = ...]` is identically `FALSE` for two matches, so
  the branch becomes silent dead code. The write must be a single `EXCEPT` with one function
  comprehension `[k \in Keys |-> IF ... THEN ... ELSE ...]`.
- **false ABA from monotonic counters.** `probe_nonce` / `drain_epoch` only increase in Go, so the
  model would need an unbounded domain. Canonicalising them back to `0` while a probe or reminder is
  still in flight creates a *false* ABA trace. The canonicaliser must therefore require the joint
  environment sets to be empty.

## 2. User stories

- **US1 — an actor author gets a counterexample, not a code review.** As the author of a new actor I
  run one command and either get a `TypeOK`/invariant violation with a concrete trace, or see every
  state explored, before the actor ever runs in production.
- **US2 — a forgotten re-arm is caught.** As a reviewer I want deleting `s.WakeSelf` from a fallback
  branch to turn the build red, because otherwise the abandoned queue head is never retried.
- **US3 — a forgotten epoch guard is caught.** As a reviewer I want deleting `rem.Epoch == ctrl.Epoch`
  to produce an invariant violation, because a stale reminder would otherwise be honoured.
- **US4 — verification is cheap on an unchanged tree.** As a developer touching only
  `internal/actor/x/domain/`, I want the gate to finish in under a second without starting a
  container, because the state machine contract did not change.
- **US5 — an unrelated actor does not re-run.** As a developer changing actor `A`'s spec I want only
  `A` and the `//sofa:compose` protocols that reference `A` to be re-verified.
- **US6 — proof stamping cannot be forged by hand.** As the release owner I want a hand-edited
  `.tla`, `.cfg` or `*.gen.go` to be rejected in CI, so a green pipeline always means a real `tlc2.TLC` run over spec-derived artifacts.

## 3. Functional requirements

### 3.1 Generation (`internal/specgen/gen_tla.go`)

- **FR-001 — two artifacts, fixed names.** `GenerateTLA(ir *ActorSpecIR) (tla, cfg []byte, err error)`
  returns exactly `<Module>.tla` and `<Module>.cfg`, where `<Module>` is `ir.Name`, falling back to
  `ir.ActorType`.
- **FR-002 — module skeleton order.** The module is
  `---- MODULE <Module> ----`, `EXTENDS Naturals, Sequences, FiniteSets`, the model sets, the
  `Max*` constants, `Clamp*` operators, the record sets (`LeaseSet`, `MessageSet`, `ReminderSet`,
  `ProbeSet`), then `VARIABLES …`, then `vars == <<…>>`, then `StateSet`/`TypeOK`/`Init`. `vars` may
  never precede `VARIABLES`; a `vars`-only declaration makes every primed variable an unknown
  operator.
- **FR-003 — explicit wake modelling.** Every `s.SingleFlight()` action `<act>` declares
  `sf_<act>_pc` (`"IDLE"`), `sf_<act>_wake` (`FALSE`) and `sf_<act>_arg`; `s.WakeSelf` renders as
  `sf_<act>_wake' = TRUE`, every other action emits `UNCHANGED sf_<act>_wake`.
- **FR-004 — stage 0 preconditions.** `Stage0_<Method>` requires `sf_<act>_pc = "IDLE"` **and**
  `sf_<act>_wake = TRUE` (or a matching retry reminder), sets `sf_<act>_wake' = FALSE` and
  `sf_<act>_pc' = "WAIT_1"`.
- **FR-005 — single cut point.** Exactly one `WAIT_1` cut point per single-flight action: the
  generated `<Method>_Resume` guards `sf_<act>_pc = "WAIT_1"` and restores `pc' = "IDLE"`. Chained
  `WAIT_k` states are deliberately not generated: they explode the state space and make the fairness
  conjunct vacuous.
- **FR-006 — head-ordered consuming channels.** `PublishHeadOutbox` requires `Len(outbox) > 0` and
  `Head(outbox) \notin network` and only adds to `network`; `SettleNetworkMsg(m)` removes `m` from
  `network` and conditionally pops the head
  (`\/ (Len(outbox) > 0 /\ Head(outbox) = m /\ outbox' = Tail(outbox)) \/ outbox' = outbox`);
  `RetryHeadOutbox` models `AckRetryableError` re-publishing the in-flight head. `Next` includes
  `\/ \E m \in network : SettleNetworkMsg(m)`.
- **FR-007 — bounded map range.** A range body writing `ctrl.<map field>` folds into one
  `EXCEPT` carrying `[k \in Keys |-> IF … THEN … ELSE …]`. `\A … state' = …` is never generated (the
  Tier 1 test asserts the forbidden shape is absent).
- **FR-008 — sequence range.** A range body filtering `ctrl.<seq field>` or emitting `s.Emit` folds
  into a top-level `RECURSIVE EmittedFor_<Method>(_, _)` operator appended with
  `outbox' = outbox \o EmittedFor_<Method>(state, 1)`.
- **FR-009 — probes.** A dispatch action adds `[worker |-> w, nonce |-> nextNonce]` to `probes` with
  the in-flight bound `Cardinality({p \in probes : p.worker = w}) < MaxInFlightProbes` (`1`), and
  `OnReportProbeResults` consumes `probes' = probes \ {p}`; `MaxNonce` defaults to
  `MaxInFlightProbes + 2 = 3`.
- **FR-010 — zero-ABA canonicalisation.** Every action writes
  `state' = CanonicalizeState(raw', nextProbes, nextReminders)`; the operator resets a monotonic
  generation field to `0` only when the joint environment sets are empty, e.g.
  `!.nonce = [w \in Workers |-> IF raw.worker_status[w] \in {"NONE", "HEALTHY"} /\ ~(\E p \in nextProbes : p.worker = w) THEN 0 ELSE raw.nonce[w]]`
  and `!.drain_epoch = IF raw.drain_phase = "IDLE" /\ ~(\E r \in nextReminders : r.name = "drain-ttl") THEN 0 ELSE raw.drain_epoch`.
- **FR-011 — spec line.** `Spec == Init /\ [][Next]_vars /\ WF_vars(Stage0_<M>) /\ WF_vars(<M>_Resume)`;
  the `.cfg` lists `SPECIFICATION Spec`, every `INVARIANTS` entry and every `PROPERTIES` entry.
- **FR-012 — determinism.** Repeated generation of the same IR is byte-identical; map iteration goes
  through a sorted key helper.
- **FR-013 — noise-free names.** Identifiers are snake-cased with acronym awareness
  (`ticketID` → `ticket_id`, not `ticket_i_d`).

### 3.2 Execution (`internal/tlcrunner`)

- **FR-014 — repo-root discovery.** `FindRepoRoot()` walks up from the working directory to the first
  directory containing `go.mod` and returns its absolute path, so the gate works from the repo root
  or any sub-package.
- **FR-015 — containerised TLC.** The jar at `<root>/tools/tla/tla2tools.jar` is mounted read-only at
  `/opt/tla/tla2tools.jar` into `eclipse-temurin:21-jre-alpine`, the model directory is mounted
  read-only, and `java -XX:+UseParallelGC -cp /opt/tla/tla2tools.jar tlc2.TLC -config <cfg> -deadlock <tla>`
  runs with `-w <model dir>`. `podman` is preferred over `docker`.
- **FR-016 — LF fingerprint.** `ComputeModelArtifactSHA256(tla, cfg) = sha256(normalizeLF(tla) ++
  "\n---CFG---\n" ++ normalizeLF(cfg))`, so a Windows `core.autocrlf` checkout and a Linux CI agree.
- **FR-017 — deterministic ledger.** `verification/tla/generated/proofs.lock.json` carries
  `schema_version`, `tla2tools_sha256` and `models` sorted by model name, records
  `kind`/`actors`/`source_specs`/`tla_file`/`cfg_file`/`artifact_sha256`/`distinct_states`, and holds
  **no timestamps**; re-marshalling is idempotent.
- **FR-018 — contagion.** Only single-actor models seed `changedActors`; a `compose` model inherits
  contagion but never spreads it. An unchanged tree verifies `0` models.
- **FR-019 — reason precedence.** `--force` → ledger missing → `tla2tools_sha256` changed → model not
  recorded → fingerprint drift → actor touched by `--base-ref` → `SKIP (proofs.lock.json fingerprint
  matched)`.
- **FR-020 — drift gate.** `CheckDrift` fails on a fingerprint mismatch and on a ledger entry that is
  no longer generated. `CheckDiskDrift` additionally compares the artifacts **already in the
  workspace** with the regenerated bytes *before* the caller overwrites them, so a hand-edited
  `<Module>.tla`/`.cfg` cannot be laundered by regeneration.
- **FR-021 — atomic lock write.** `SaveLock` writes a temp file in the target directory and renames
  it into place.
- **FR-022 — nil-context safety.** `OSRunner.Run` and `SmartRunner.Execute` treat a nil `context` as
  `context.Background()`; no panic on a bare library call.

### 3.3 CLI (`cmd/sofa-spec-gen`)

- **FR-023 — new flags.** `--tla-out <dir>`, `--verify`, `--update-lock`, `--check-lock`,
  `--base-ref <ref>`, `--force`. `--tla-out=` is a usage error (exit 2). The ledger flags require
  `--verify`.
- **FR-024 — check writes nothing.** `--check` never writes `.tla`, `.cfg` or a ledger, even when the
  output directories are supplied.
- **FR-025 — merge semantics.** `--update-lock` merges only freshly verified models into the existing
  ledger, so a skipped model keeps its committed record and an unchanged tree produces a
  byte-identical file.
- **FR-026 — generated-Go drift.** When `--check-lock` is set, a `*.gen.go` that differs from what
  the spec would produce is rejected (`hand-edited generated file(s) detected`).
- **FR-027 — compose stays reserved.** `--compose` still fails closed on presence (slice 129).

### 3.4 Scripts

- **FR-028 — pinned jar.** `scripts/fetch-tla2tools.sh` / `.ps1` download TLA+ `v1.7.1`
  (`sha256 d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5`), verify the digest,
  and move the file into `tools/tla/` atomically; an already-pinned jar short-circuits.
- **FR-029 — one-shot gate.** `scripts/verify-tla.sh` / `.ps1` fetch the jar when missing, refuse to
  run without a container runtime, loop over `contracts/actors/*_spec.go` (`--check-lock` by default,
  `--update-lock` with `UPDATE_LOCK=1`, `--force` with `FORCE=1`, `--base-ref` with `BASE_REF`), and
  then run `go test -tags formal ./internal/specgen/... -run TestFormal`.
- **FR-030 — jar stays out of Git, ledger stays in.** `tools/tla/.gitignore` ignores `*.jar`;
  `proofs.lock.json` must never be ignored.

## 4. Acceptance criteria

1. `go test ./internal/specgen ./internal/tlcrunner ./cmd/sofa-spec-gen -count=1` is green with the
   six `TestGenTLA_*`, the five `tlcrunner` tests and the CLI tests above.
2. `go test ./... -count=1` stays zero-external-dependency: the containerised tests live behind
   `//go:build formal`.
3. With a container runtime and the pinned jar, `go test -tags formal ./internal/specgen/...
   -run TestFormal` is green: the positive fixture passes, the missing-epoch-guard fixture fails on
   the invariant, and the missing-`WakeSelf` fixture fails on the temporal property.
4. `go run ./scripts/check-go-quality.go` exits `0`.
