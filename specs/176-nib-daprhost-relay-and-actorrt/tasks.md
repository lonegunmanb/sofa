# Tasks — Slice 176

TDD order: moved packages carry their existing tests into `nib/`, and the one new parser behavior
(dual `actorspec` marker path) gets a failing fixture/test before the predicate lands. All tasks are
complete and verified.

## Phase 1 — Red: dual marker-path test

- [x] T001 Add `nib/specgen/testdata/nibvalid/spec.go` importing `nib/actorspec`.
- [x] T002 Add `nib/specgen/actorspec_path_test.go` asserting `specgen.Check` returns no findings for
      the nib/local marker path; confirm it fails before the parser predicate exists.

## Phase 2 — Green: specgen dual-path recognition

- [x] T003 Add `nibActorspecImportPath` and an `isActorspecImportPath` predicate in `nib/specgen`.
- [x] T004 Use the predicate in `markerInterface`, `collectImports`, `identity.go` callable
      resolution, and the `actspec.Ctx` parameter check.
- [x] T005 Verify the new test and the existing internal-actor spec tests both pass.
- [x] T005b Unalias `*types.Alias` before Ctx role classification so the real `internal/actorspec`
      alias facade keeps `Require`/`SingleFlight` detection; confirm `internal/specgen` is green.

## Phase 3 — Move `internal/actorspec` → `nib/actorspec`

- [x] T006 Move `compose.go`, `markers.go`, `compose_test.go`, `markers_test.go`.
- [x] T007 Rewrite the moved test import to `nib/actorspec`.
- [x] T008 Add `internal/actorspec/actorspec_alias.go` with aliases for `ClusterCtx`, `WireRecord`,
      `OutboxWire`, `WireOption`, `Domain`, `Effects`, `Ctx`; forwards for all marker/compose
      helpers, including generic `Eval`, `PinID`, `DomainResp`, `Set*`, `Seq*`, `Map*`.

## Phase 4 — Move `internal/actor/relay` → `nib/actor/relay`

- [x] T009 Move `bus.go` and `bus_test.go`; rewrite `internal/protocol` → `nib/protocol`.
- [x] T010 Add `internal/actor/relay/relay_alias.go` with aliases for every exported type and
      forwards for `NewRelayBus`, `NewDaprRelayBus`, `NewInMemoryBus`, `NewTurnLockedInvoker`,
      `DefaultClassifyVerdict`, options and sentinels.

## Phase 5 — Move `internal/daprhost` → `nib/daprhost`

- [x] T011 Move implementation, unit tests, permission/process helpers, and integration test; rewrite
      the integration test import to `nib/daprhost`; rename the test-only permission assertion
      helpers to `permissions_assert_{unix,windows}_test.go` so production nib/daprhost stays free of
      testing dependencies.
- [x] T012 Add `internal/daprhost/daprhost_alias.go` with `Manager`/`Options` aliases, component
      constants and forwards.

## Phase 6 — Move `internal/actorrt` → `nib/actorrt`

- [x] T013 Move envelope, runtime, mem-harness, trace variants and all tests; rewrite
      `internal/actor/relay` → `nib/actor/relay` and `internal/protocol` → `nib/protocol`.
- [x] T014 Add `internal/actorrt/actorrt_alias.go` with generic type aliases for `Config`,
      `Runtime`, `PersistedEnvelope`, all mem-harness types, sentinels/constants and generic
      forwarding functions.

## Phase 7 — Move `internal/specgen` implementation → `nib/specgen`

- [x] T015 Move `compose.go`, `gen_compose.go`, `gen_compose_template.go`, `gen_go.go`, `gen_tla.go`,
      `identity.go`, `ir.go`, `parser.go`, `validate.go` into `nib/specgen` with no source edits
      beyond the dual marker path.
- [x] T016 Keep the generator's emitted `internal/actorrt` / `internal/protocol` import strings
      byte-identical.
- [x] T017 Add `internal/specgen/specgen_alias.go` aliasing every exported IR type/constant and
      forwarding `ParseFile`, `Check`, `Validate`, `GenerateGo`, `GenerateTLA`,
      `ParseComposeFile`, `GenerateCompose`.

## Phase 8 — Verify

- [x] T018 `gofmt -l .` reports no files.
- [x] T019 `go build ./...` succeeds with no call-site edits outside the five facades.
- [x] T020 `go test ./nib/...` passes (daprhost, relay, actorspec, actorrt, specgen).
- [x] T021 `go test -tags with_tla ./nib/actorrt/... ./internal/actorrt/... -count=1` passes.
- [x] T022 `go test ./internal/daprhost/... ./internal/actor/relay/... ./internal/actorspec/... ./internal/actorrt/... ./internal/specgen/... ./internal/actor/gen/... ./cmd/sofa-spec-gen/... -count=1` passes.
- [x] T023 `go run ./cmd/nibboundary ./nib/...` exits 0 with no `[NIB001]`.
- [x] T024 `go run ./scripts/check-go-quality.go` passes end to end.
- [x] T025 Confirm no diff under `web/**`, `verification/**`, `contracts/actors/**`,
      `internal/actor/gen/**`, or the parallel-slice-owned packages (`third_party/wontonsched`,
      `devicehealth`, `sysinfo`, `spec`, `config`, `module`, `provider`, `mcp`, `tool`, `sandbox`,
      `harness`, `plan`, `artifact`, `checkpoint`).

## Phase 9 — Documentation

- [x] T026 Write the implementation summary and verification evidence to
      `/.sofa/artifacts/summary.md`.
