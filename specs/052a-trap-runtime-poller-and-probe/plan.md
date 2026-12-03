# Implementation Plan — 052a trap runtime poller + `probe` handler

## Summary

Add a new, pure Tier-1 `internal/trap/runtime` package with two responsibilities:

1. `poller.go` — a mutex-protected `Dispatcher` implementing `Poller`, plus the shared
   `DefaultTrapPollInterval`/`PollInterval`/`PollDeadline`/`PollExpired`/`PollTimeoutError`
   contract. It routes a `PollRequest` to one `PollHandler` by trap type and normalizes
   context, clock and address/type fallbacks. It deliberately owns no timers and no timeout
   enforcement.
2. `probe_handler.go` — the `probe` `PollHandler` and a thin `ActionToolProbeRunner`
   adapter that delegates actual tool execution to the existing
   `actionruntime.NewToolHandler`.

`github_pr` (052b) and daemon/actor wiring (052c) are explicitly out of scope.

## Technical approach

1. **Poller (`poller.go`)**
   - Sentinel errors `ErrPollTimeout` and `ErrUnknownTrapType`.
   - `Dispatcher{mu sync.RWMutex, handlers map[string]PollHandler, order []string}` with
     `NewDispatcher`, `Register`, `Poll`, `Types`.
   - `Poll` normalizes `ctx`, `Now`, `TrapType` (fallback `Config.Type`), and `Address`
     (fallback `Config.Address`); unknown types list every registered type; handler errors
     are wrapped with `trap <address> poll:`.
   - Helpers: `PollInterval` (nil/≤0 → `1m`), `PollDeadline`, `PollExpired`,
     `PollTimeoutError` (wraps `ErrPollTimeout`, includes address/timeout/last status).
   - No sleeping, no reminder registration, no timeout enforcement.

2. **Probe handler (`probe_handler.go`)**
   - `ProbeHandler` validates the config and calls `ProbeRunner.Invoke` exactly once.
   - Input normalization: `NilVal`/null → `cty.EmptyObjectVal`; map → `cty.ObjectVal`;
     object preserved; anything else or partially unknown → error.
   - Sandbox resolution reuses `internal/spec.ValidateBlockReference(value, "sandbox", …)`
     instead of re-implementing the block-reference checks.
   - Env resolution iterates sorted destination keys, rejects reserved/invalid keys and
     missing/blank sources, and builds a fresh map containing only declared `env_refs`.
     The resolver is `req.LookupEnv` when set, else the handler resolver (default
     `os.LookupEnv`). `os.Environ` is never read.
   - Output validation enforces a wholly-known non-null object, required string `status`,
     optional string `summary`, optional preserved `payload`; violations wrap
     `ErrProbeOutput` and never include payload content.
   - Outcome mapping: `pass_on` (exact) → `PASS` + `{outcome, summary, payload}`; first
     matching `rework.on` in source order → `REWORK`; otherwise `WAITING`. `PollPRClosed`
     is never emitted.

3. **Reusing `action "tool"` (Constitution VI)**
   - `ActionToolProbeRunner` builds one `actionruntime.ActionAddress{Type: "tool", Name:
     <trap name>}` per call and invokes `actionruntime.Handler.Execute` with
     `Request{Address, Type: "tool", Config: input, EnvVars: env, WorkDir: tmp}`.
   - One temp dir per invocation, `defer os.RemoveAll`.
   - `NewHandler` is a test seam; the default constructs `actionruntime.NewToolHandler`
     per call with a `Binding` closure returning `ToolActionBinding{ToolID, SandboxAddress}`.
     The shared compilers/container runner remain shared; only the mutable binding is
     per-call, so concurrent polls cannot cross-contaminate.
   - No retry/timeout fields are set.

## Justification — reuse `actionruntime` instead of `internal/tool/runtime` + `internal/sandbox/runtime`

`actionruntime`'s `toolActionHandler` already owns the entire battle-tested pipeline:
tool-spec resolution, `go_tool` compilation and staging, host vs container selection,
`external_tool` bundle mounting, per-attempt workspace requirements, env validation and
redaction, and typed output validation. Re-implementing any of that inside
`internal/trap/runtime` would duplicate security-critical code (env redaction, host
gating) and violate Constitution VI. The probe handler therefore only orchestrates:
resolve input/env, call the handler once, interpret the result. This also means probe
execution inherits future fixes to the tool pipeline for free.

## Constitution Check

| Principle | Status | Evidence |
| --- | --- | --- |
| I — Spec-First Delivery | PASS | `specs/052a-trap-runtime-poller-and-probe/` contains spec, plan, research, data-model, contracts, quickstart and TDD-ordered `tasks.md`; RED tests precede production code. |
| II — Frozen Skeleton Contracts | PASS | No HCL block/attribute is added or changed; no `TrapConfig` re-decoding; no daemon/actor/REST surface; `docs/` untouched. |
| III — Golden Delegation | PASS | The package never registers blocks, decodes HCL, evaluates variables/locals, or traverses the DAG. It consumes the already-decoded `trapspec.TrapConfig`. |
| IV — Runtime Safety Invariants | PASS | Probe env forwards only declared `env_refs` from an injected resolver; reserved keys are rejected; error messages never contain secret values; no LLM prompt enforces a gate. |
| V — Two-Tier TDD | PASS | All tests are Tier 1 (in-memory fakes, no network/containers/subprocesses/sleeps); RED is recorded before implementation; full `go test ./... -count=1` must stay green. |
| VI — Investigate Before Deciding | PASS | `TrapConfig`, `DefaultPollInterval`, `ToolHandlerOptions`, `ToolActionBinding`, `Handler`/`Request`/`Result`, `Permanent`, and the daemon's existing wiring were inspected; the design reuses them instead of adding parallel machinery. |

## Complexity Tracking

None. The package adds no cross-cutting machinery: it is a dispatcher, one handler, and one
adapter over an existing handler.

## Phases

1. RED: write `probe_handler_test.go`; record compile failure (missing package) and, with
   minimal stubs, the expected assertion failures.
2. GREEN: implement `poller.go` then `probe_handler.go` minimally.
3. REFACTOR: share outcome construction, output validation and env resolution; keep green.
4. Gates: `gofmt -l .`, `go vet ./...`, targeted tests (incl. `-race`), full
   `go test ./... -count=1`, `git status --short` inspection.
