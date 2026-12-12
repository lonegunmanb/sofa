# Tasks — Slice 192

## Phase 1 — Characterization and scope

- [x] T001 Read `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md` and
      `docs/stage12/192-nib-minimal-domain-e2e-verification.md` verbatim.
- [x] T002 Inventory the `nib` SPI APIs: `brand`, `plan`, `artifact`, `checkpoint`, `blob`,
      `daprhost`/`actorrt`, `actor/gen/registry`, `actor/run`, `actor/node`, `worker/daemon`,
      `worker/executor`, `server`.
- [x] T003 Record the forbidden areas: no `web/**`, no `MergeActor` semantics, zero
      `sofa/internal|cmd|tools` imports from `nib/**`.

## Phase 2 — Spec-First artifacts

- [x] T004 Write `spec.md` with goals, non-goals, user stories, requirements and success criteria.
- [x] T005 Write `plan.md` with the assembly design, epoch timeline, risks and verification.
- [x] T006 Write `tasks.md` in TDD order and tick every task after implementation.

## Phase 3 — Custom domain surface

- [x] T007 Add the `mini-research` `brand.Config` (`MINI_VAR_`, `.miniplan`).
- [x] T008 Add the two-label `research "brief" "daily"` `golden` block with manual attribute
      decoding, unknown-attribute rejection and a cty config value.
- [x] T009 Add the HCL planner that converts the decoded block into `plan.NodeSpec` and writes a
      valid `.miniplan` archive.
- [x] T010 Add `miniHooks` (`BuildEvalContext`, `EvalReadyWorker`, empty `EvalAfterChain`,
      `EvalPlanOutputs`).
- [x] T011 Add the no-op Git adapter with anchor/promotion success methods.

## Phase 4 — Executor and runtime assembly

- [x] T012 Add the epoch-aware `NodeExecutor`: epoch 1 asks a human, epoch 2 drains interjections
      and yields to cooperative pause, epoch 3 persists a blob checkpoint, publishes an artifact and
      succeeds.
- [x] T013 Add the in-process runtime: `daprhost`/`actorrt` state-manager selection, generated
      `ProcessRegistryActor`, slot/worker/run-notifier adapters, `RunActor`, `NodeActor`s and
      `WorkerDaemon`.
- [x] T014 Add the dispatcher that asynchronously invokes the same executor and reports outcomes.
- [x] T015 Add the `server.Backend` adapter over the local actors and config stubs.

## Phase 5 — E2E and boundary tests

- [x] T016 Write `e2e_test.go` driving plan upload → waiting human → REST decision answer → board
      interjection → cooperative pause → REST resume → checkpoint + artifact + `SUCCEEDED`.
- [x] T017 Assert the published artifact body through the server content route and the evaluated
      plan output on the run snapshot.
- [x] T018 Add the import-boundary test that greps every example `.go` file for
      `github.com/lonegunmanb/sofa/internal/` and requires zero matches.

## Phase 6 — Documentation and registration

- [x] T019 Write `nib/README.md` with the layer map, SPI seams and `r42` `go get` adoption guide.
- [x] T020 Register Stage 12 in `AGENTS.md` Sources of Truth.

## Phase 7 — Verification

- [x] T021 `go test ./nib/examples/minimal_domain/... -v -count=1` green.
- [x] T022 `go run ./cmd/nibboundary ./nib/...` reports zero warnings.
- [x] T023 `go run ./scripts/check-go-quality.go` exits 0.
- [x] T024 Write `/.sofa/artifacts/summary.md` with implementation and verification evidence.
