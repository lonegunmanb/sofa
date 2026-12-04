# Implementation Plan: 060b Session Board Reply Tool & Interleaved Timeline Replay

**Spec**: `specs/060b-session-board-reply-tool-and-timeline-replay/spec.md`
**Blueprint**: `docs/stage6/060b-session-board-reply-tool-and-timeline-replay.md`

## 1. Technical Context

- **Language / Runtime**: Go (`github.com/lonegunmanb/sofa`), Tier 1 pure unit tests only.
- **Touched packages**: `internal/harness/runtime`, `internal/worker/daemon` (one switch),
  `internal/session`.
- **Untouched**: `internal/actor/**`, `internal/worker/runner/**`, `internal/server/**`,
  `internal/cli/**`, `web/**`, HCL schemas, `go.mod` / `go.sum`.
- **Determinism**: no map iteration in rendering; stable sort; no clock/network/process use.

## 2. Design Summary

1. `runtime.EventKind`: append two enum members after `EventGatekeeperResult`.
2. `daemon.eventKindLabel`: map the new kinds to `"human_interjection"` / `"board_message"`.
   (The blueprint names `eventKindString`, which does not exist in the tree.)
3. `session/diary.go`: board conversation domain types, `BoardMessageHooks`, no-op hook, and
   pure `FormatInterleavedTimeline`.
4. `session/gates.go`: `HostToolBoardReply` kind, reply counter seeded from
   `InitialUnrepliedHumanCount`, single-emitter interjection events, completion rejection,
   counter clearing on accepted reply / decision / pause.
5. `session/protocol_tools.go`: `sofa_post_message` spec + schema + gated handler mounted in
   `WorkProtocolTools`.
6. `session/runner.go`: delete the isolated pre-turn interjection turn and
   `formatPreTurnInterjectionPrompt`; merge drained messages into the first prompt.

## 3. Constitution Check (I–VI)

| Principle | Check | Result |
|---|---|---|
| I. Spec-First Delivery | `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`, `checklists/`, `tasks.md` authored before production code. | PASS |
| II. Strict TDD | Every story in `tasks.md` lists RED test tasks before implementation tasks; RED failure recorded in `research.md`. | PASS |
| III. Pure Core & Real-Dependency Boundaries | Timeline rendering and gate state machine are pure `internal/session` logic; host I/O stays behind `ControlHooks` / `BoardMessageHooks`; no `os/exec`, no Dapr, no container calls. | PASS |
| IV. Runtime Enforcement Over Prompt Trust | Unreplied-message gate is a deterministic host-tool rejection, not prompt guidance; Gate 1 remains independent. | PASS |
| V. Single-Node & Distributed Parity | The session layer is shared by both modes; only additive config fields (`InitialUnrepliedHumanCount`, `BoardHooks`) are introduced for `060c` to populate. | PASS |
| VI. Research-First & Surgical Sizing | Investigation confirmed `eventKindLabel` naming and existing gate order; no `golden` capability is re-implemented; scope stays in 6 files + tests. | PASS |

### Complexity Tracking

| Item | Why needed | Simpler alternative rejected because |
|---|---|---|
| `TimelineCheckpoint` projection struct | `internal/session` cannot import `internal/checkpoint` (cycle) | Importing checkpoint from session creates a cycle |
| Optional `BoardMessageHooks` + type assertion | `ControlHooks` must stay byte-identical | Adding a method to `ControlHooks` breaks every existing implementer |
| Legacy `TimelineSeq == 0` ordering rule | Historical checkpoints have no timeline sequence yet | Dropping them loses recovery context |
| Mutable `OnEvent` closure in `RunWorkPhase` | `GateController` is built before the session (and thus `emit`) exists | Constructing gates after session open would break tool assembly order |

## 4. Rollout / Verification

1. RED: author `board_conversation_test.go` + daemon metadata test, run, capture failures.
2. GREEN: implement the six changes in dependency order (types → daemon → diary → protocol
   tools → gates → runner).
3. Update the two pre-existing tests that asserted the old split-turn behavior to the new
   single-turn contract (no coverage removed).
4. Gate: `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`, targeted
   `go test ./internal/session/... ./internal/worker/daemon/... -count=1`.
