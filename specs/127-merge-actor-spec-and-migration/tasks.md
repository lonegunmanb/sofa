# Tasks: slice 127

Legend: `[x]` done and verified. Blocked work is listed explicitly with the
reason rather than left unticked-and-silent.

## Phase 1 — Investigation (Red: reproduce the constraints)

- [x] T001 Read `docs/stage9/README.md`, `127-merge-actor-spec-and-migration.md`,
      `model-driven-actor-codegen-design.md` verbatim.
- [x] T002 Map the legacy `MergeActor` API, state shape and all 24 pinned
      behaviours from `actor.go` / `types.go` / `merge_test.go`.
- [x] T003 Probe the shipped DSL with throwaway fixtures: qualified domain types,
      same-package aliases, multiple `dom.X()` calls, effect struct out-params,
      `[SPEC004]` cut points — then delete the fixtures.
- [x] T004 Probe the TLA+ backend. Reproduced three hard errors proving the
      blueprint spec is not expressible (`research.md` §3). Fixtures deleted.

## Phase 2 — `constructor=manual` (Red → Green → Refactor)

- [x] T005 RED: `TestGenGo_ManualConstructorSkipsNewAndKeepsType` fails — the
      generator always emits `New<T>` (constructor collision with the frozen
      `NewMergeActor(opts Options)`).
- [x] T006 RED: `TestGenGo_RejectsUnknownConstructorMode` fails — unknown
      `constructor=` values are silently ignored.
- [x] T007 GREEN: `ActorSpecIR.ManualConstructor` + parser switch (fails closed) +
      `renderConstructor`/`renderActorTypeAccessor` split.
- [x] T008 Fixtures `testdata/manualctor` and `testdata/invalid_constructor`.
- [x] T009 REFACTOR: `Type()` emission factored into `renderActorTypeAccessor` so
      manual and automatic constructors share it.

## Phase 3 — Pure domain extraction (Red → Green → Refactor)

- [x] T010 RED: `internal/actor/merge/domain/logic_test.go` table tests for
      `TicketKey.Matches`, `NormalizeKey`, `CancelFilter.Matches`, `ClaimKey` /
      `NextClaimKey`, `LatestStamp`, `AdvanceLatestTarget`.
- [x] T011 GREEN: `domain/logic.go` (imports only `fmt` and `strings`).
- [x] T012 Wire `findActiveOrTerminalTicket` onto `NormalizeKey` + `Matches`.
- [x] T013 Wire `matchesCancelFilter` onto `CancelFilter` (same wildcard rules).
- [x] T014 Wire `mergePendingLeaseKey` onto `NextClaimKey` — the key is now
      deterministic before the claim, so a never-granted claim stays releasable.
- [x] T015 Wire the two target-tip writes onto `AdvanceLatestTarget`.
- [x] T016 REFACTOR: `ticketKeyOf` adapter keeps domain free of the Actor's types.
- [x] T017 `go run ./cmd/hookspurity ./internal/actor/merge/domain` → exit 0.

## Phase 4 — Envelope migration

- [x] T018 RED: `seedPersistedMergeState` stages `{"domain": …}` and
      `loadPersistedMergeStateMap` unwraps it; the legacy flat seed no longer
      satisfies the actor (state comes back empty).
- [x] T019 GREEN: `mergeEnvelopeKey = actorrt.KeyActorEnvelope`; `loadStateLocked`
      reads `env.Domain` and keeps `ensureDefaults()`; `saveStateLocked` stages one
      `PersistedEnvelope{Control, Domain}`.
- [x] T020 `control.go`: `mergeCtrl` (Queue/InFlight/InFlightClaim/LatestEpoch/
      PendingReleases) + `Clone`, `mergeCtrlFromState`, `InFlightRequestID`,
      `headClaimKey`, `needsWake` (WakeSelf anti-starvation).
- [x] T021 Update `internal/server/server_integration_test.go` diagnostic key.
- [x] T021a QC-001 repair: `PersistedEnvelope.Outbox` is the authoritative ack
      store — `mergeDurableOutboxRow(s)` / `mergeNoticesFromOutbox`, load/save
      wired through the envelope, `PendingAcks` marked `json:"-"`, control gains
      `OutboxLen`/`OutboxHead`.
- [x] T021b QC-001 tests: `TestMergeActor_EnvelopeCarriesControlDomainAndOutbox`
      (all three parts in one envelope, domain blob ack-free, deterministic row
      id) and `TestMergeActor_OutboxIsTheOnlyAckSource` (a domain-blob
      acknowledgement is ignored); existing staged-ack tests now seed envelope
      rows and assert settlement through `outbox`.
- [x] T022 REFACTOR: sentinel `"none"` keeps the control projection total (no
      nullable control fields for the model to reason about).

- [x] T021c QC-002 repair: `mergeNoticesFromOutbox` returns an error
      (`ErrCorruptMergeOutbox`) instead of skipping empty/foreign/undecodable rows;
      `loadStateLocked` propagates it so no save can erase the row, and the
      delivery/flush error paths re-arm the ack retry reminder.
- [x] T021d QC-002 tests:
      `TestMergeActor_CorruptOutboxRowFailsClosed` (three corrupt shapes: reminder
      path delivers nothing, envelope stays byte-identical, retry stays armed, RPC
      returns `ErrCorruptMergeOutbox`) and
      `TestMergeActor_EmptyOutboxIsNotCorrupt` (empty outbox is idle, not
      corruption).

## Phase 5 — Verification

- [x] T023 `go test ./internal/actor/merge/... -count=1` → green (24 legacy
      behaviours + 6 new domain test functions).
- [x] T024 `go test ./internal/specgen/... -count=1` → green.
- [x] T025 `go vet ./...` and `go vet -tags integration ./internal/server/` → clean.
- [x] T026 `go run ./cmd/hookspurity ./internal/actor/merge` (whole actor) → clean.
- [x] T027 `go run ./scripts/check-go-quality.go` → pass.
- [x] T028 Write `contracts/`, `data-model.md`, `plan.md`, `research.md`,
      `quickstart.md`, `summary.md`.

## Phase 6 — Blocked (needs explicit sign-off)

- [ ] T029 BLOCKED: extend `internal/specgen` so pure helper calls have a TLA+
      translation, effect results bind to locals with exhaustive `switch Eval`,
      and mutation responses propagate — prerequisite for any
      `contracts/actors/merge_spec.go` that survives `GenerateTLA`.
- [ ] T030 BLOCKED (depends on T029): author `contracts/actors/merge_spec.go`,
      generate `internal/actor/merge` and replace the hand-written state machine.
- [ ] T031 BLOCKED (depends on T030): generate `Merge.tla` + `Merge.cfg`, run
      containerized TLC under `//go:build formal`, stamp
      `verification/tla/generated/proofs.lock.json`.

Rationale for T029–T031: see `research.md` §3 — the three reproduced generator
errors make the blueprint's own acceptance gate unreachable today. Per AGENTS.md
§2 the remedy is a separate, minimal slice rather than bundling a specgen
redesign into this one.
