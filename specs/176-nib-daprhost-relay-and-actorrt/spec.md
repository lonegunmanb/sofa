# Feature Specification: `nib/daprhost`, `nib/actor/relay` & Model-Driven Actor Runtime

**Feature Branch**: `176-nib-daprhost-relay-and-actorrt`

**Created**: 2026-12-12

**Status**: Approved

**Input**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md`,
`docs/stage12/176-nib-daprhost-relay-and-actorrt.md`,
`.specify/memory/constitution.md`, `.agents/skills/golang-refactoring/SKILL.md`.

## Scope

Slice 176 is the second pure structural Stage 12 slice. It moves the domain-agnostic Dapr host and
model-driven Actor runtime/compiler into the top-level `nib/` substrate:

- `internal/daprhost` → `nib/daprhost`
- `internal/actor/relay` → `nib/actor/relay`
- `internal/actorspec` → `nib/actorspec`
- `internal/actorrt` → `nib/actorrt`
- `internal/specgen` → `nib/specgen`

Each original `internal/` package keeps a genuine Go type-alias / forwarding facade
(`type X = nibpkg.X`) so every existing caller and generated actor keeps compiling unchanged until
slice 191 deletes the facades. No business logic, Dapr state key, `SaveAtomic` behavior, cold-start
repair, generated-code format, TLA+ contract, REST/WS JSON, `.sofaplan`, MCP or Web UI behavior may
change.

## Definitions

- **nib**: the extractable substrate at `github.com/lonegunmanb/sofa/nib/...`. It must never import
  `sofa/internal/...`, `sofa/cmd/...`, or `sofa/tools/...` (`[NIB001]`), including test packages.
- **Real type alias**: `type X = nibpkg.X`, never `type X nibpkg.X`.
- **Facade package**: an `internal/...` package containing only aliases, constant/variable
  re-exports, and one-to-one forwarding functions.

## User Scenarios & Testing

### User Story 1 — Dapr host starts from `nib/daprhost` (Priority: P1)

A downstream workflow engine can start a managed local Dapr scheduler/daprd pair, render component
manifests and bind actor state managers through `nib/daprhost`, without importing sofa internals.

**Acceptance**: every exported daprhost symbol (`Manager`, `Options`, `NewManager`, component
constants, key/component/name-resolution helpers, `NewActorStateManager`) is available from
`nib/daprhost`; the moved unit tests and `//go:build integration` test pass against the new path.

### User Story 2 — Outbox relay and model-driven Actor runtime stay behaviorally identical (Priority: P1)

Generated actors obtain the same `Runtime`, `PersistedEnvelope`, `SaveAtomic`, mem harness and
reminder/outbox helpers from `nib/actorrt`, and cross-actor delivery keeps using the same
`Publisher`/`InMemoryBus`/`DaprRelayBus` contracts from `nib/actor/relay`.

**Acceptance**: `nib/actor/relay` and `nib/actorrt` carry the moved implementations and tests; the
`with_tla` trace build tag compiles; outbox sequence, key layout, retry and verdict behavior are
unchanged; `nib/specgen` still emits code that references `internal/actorrt` and `internal/protocol`
byte-for-byte.

### User Story 3 — Spec compiler recognizes both marker import paths (Priority: P1)

The model-driven Actor compiler in `nib/specgen` continues to parse existing specs that import the
transitional `internal/actorspec` marker package, and also accepts new `nib/actorspec` imports.

**Acceptance**: parsing/validation for `internal/actorspec`-based fixtures still yields zero
findings (including `s.SingleFlight`/`s.Require` role detection through the alias facade), a new
`nib/actorspec`-based fixture yields zero findings, and generated Go/TLA output for existing
contracts is unchanged.

### User Story 4 — Existing sofa packages compile without call-site edits (Priority: P1)

`internal/daprhost`, `internal/actor/relay`, `internal/actorspec`, `internal/actorrt`, and
`internal/specgen` remain importable names whose exported surface is alias-identical to the new nib
packages.

**Acceptance**: `go build ./...`, `go vet ./...`, `cmd/sofa-spec-gen`, and
`internal/actor/gen/{merge,registry,publication}` compile and their tests pass with no edits outside
the five facade packages and the moved files.

## Functional Requirements

- **FR-001**: `nib/daprhost` MUST contain the moved implementation and tests from
  `internal/daprhost`, with the same exported API.
- **FR-002**: `nib/actor/relay` MUST contain the moved relay implementation/tests and import
  `github.com/lonegunmanb/sofa/nib/protocol` rather than `internal/protocol`.
- **FR-003**: `nib/actorspec` MUST contain the moved marker and compose packages/tests with no
  imports of sofa-private packages.
- **FR-004**: `nib/actorrt` MUST contain the moved runtime, envelope, mem-harness and trace
  implementation/tests and import `nib/actor/relay` and `nib/protocol`.
- **FR-005**: `nib/specgen` MUST contain the moved parser/validator/Go/TLA/compose compiler with no
  sofa-private imports.
- **FR-006**: `nib/specgen` MUST recognize both
  `github.com/lonegunmanb/sofa/internal/actorspec` and
  `github.com/lonegunmanb/sofa/nib/actorspec` as the marker package everywhere the parser resolves
  `Domain`/`Effects`/`Ctx`.
- **FR-006a**: Because the transitional `internal/actorspec` facade is a true alias, `go/types`
  presents `actorspec.Ctx` as `*types.Alias`; parameter role classification MUST unalias before
  matching the named Ctx type so existing specs keep their `s.Require`/`s.SingleFlight` semantics.
- **FR-007**: `nib/specgen` MUST keep the generator's emitted import strings
  (`internal/actorrt`, `internal/protocol`) unchanged so committed generated actors stay
  byte-identical.
- **FR-008**: `internal/daprhost`, `internal/actor/relay`, `internal/actorspec`,
  `internal/actorrt`, and `internal/specgen` MUST become facades built only from real type aliases,
  const/var re-exports and forwarding functions.
- **FR-009**: `[NIB001]` MUST stay clean for every package and test package under `nib/`.
- **FR-010**: No file under `web/**`, `verification/**`, `contracts/actors/**`, or
  `internal/actor/gen/**` may change; no behavior may change.

## Non-Goals

- No new runtime behavior, API fields, error codes, Dapr component names, or schema changes.
- No move of `internal/tlcrunner` or other packages owned by later slices.
- No cleanup of the transitional `internal/` facades (slice 191).

## Constitution Check

- **Spec-First**: this slice ships `spec.md`, `plan.md`, and `tasks.md` before production code.
- **TDD**: moved packages carry their failing-to-passing unit tests; the new dual-path actorspec
  recognition gets a dedicated `nib/specgen` fixture/test before implementation.
- **Structural before behavioral**: every edit is a file move, import-path rewrite, alias/forward, or
  the minimal parser dual-path predicate required by the move.
- **Boundary**: nib packages import only stdlib, third-party deps and `nib/`.
- **Preservation**: generated sources, TLA+ contracts, Dapr key layout, relay verdicts, and
  `SaveAtomic` semantics are untouched.
