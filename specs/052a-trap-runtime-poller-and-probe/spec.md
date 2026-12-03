# Feature Specification — 052a trap runtime poller + `probe` handler

## Purpose

Create the polling foundation of Stage 5 `052` inside a new `internal/trap/runtime`
package: a type-routed `Dispatcher` with a unified timeout/interval contract, and the
`trap "probe"` `PollHandler` that turns one tool invocation into `PASS` / `REWORK` /
`WAITING`.

Slice `051a` froze the flat `trap "<type>" "<name>"` schema (including `probe` fields),
`051b` validated traps at plan time and exported `plan.NodeSpec{Kind: "trap", Config}`,
and `051d` implemented the `human` / `timer` run/actor suspension. This slice consumes the
frozen `trapspec.TrapConfig` as-is and adds no schema, no daemon endpoint, no actor wiring.

## Mandatory reading

- `docs/stage5/052-trap-polling-probe-and-github-pr.md` §1–§3.2 and §4.
- `docs/stage5/051-trap-schema-and-human-timer-traps.md` §3.1 (`probe` schema, `rework`).
- `.specify/memory/constitution.md` (Principles I–VI).
- `internal/trap/spec/schema.go`, `internal/trap/spec/probe.go`,
  `internal/action/runtime/{executor.go,tool_handler.go}`.

## Scope boundary (explicit)

In scope:

- `internal/trap/runtime/poller.go`: `PollState`, `PollRequest`, `PollOutcome`,
  `PollHandler`, `Poller`, `Dispatcher`, interval/timeout helpers, sentinel errors.
- `internal/trap/runtime/probe_handler.go`: `ProbeHandler`, `ProbeRunner`,
  `ProbeInvocation`, a thin `ActionToolProbeRunner` that reuses the existing
  `actionruntime` `action "tool"` handler.

Out of scope (owned by sibling slices):

- `github_pr` handler and its `PollPRClosed` state machine — **052b**
  (`internal/trap/runtime/github_pr_handler.go` must not exist in this slice).
- Daemon `PollTrap` endpoint, Dapr reminder registration/sleeping, and
  `after_chain.go` timeout/reminder integration — **052c**. The dispatcher and probe
  handler never enforce the outer `timeout`; they only expose helpers 052c calls.
- REST/UI surfaces, `docs/stage5/README.md`, HCL schema changes, new Go dependencies.

## User stories

### US1 — Unified polling contract and dispatch

As the run runtime, I want one poller abstraction that routes by trap type and exposes the
shared default interval and timeout helpers so that `probe` and (later) `github_pr` share
identical polling semantics.

Acceptance:

- `DefaultTrapPollInterval == time.Minute == trapspec.DefaultPollInterval`.
- `PollInterval` returns `1m` for nil, zero and negative configured intervals, and keeps an
  explicit positive interval.
- `PollDeadline` reports `ok=false` for a nil timeout; `PollExpired` is false for a nil
  timeout and true exactly when `now >= armedAt + timeout`.
- `PollTimeoutError` wraps `ErrPollTimeout` and names the trap address, the timeout and the
  last observed status without leaking secrets.
- `Dispatcher.Poll` normalizes a nil context, a zero `Now`, a blank `TrapType` (falls back to
  `Config.Type`) and a blank `Address` (falls back to `Config.Address`).
- Unknown types return an error wrapping `ErrUnknownTrapType` that lists registered types.
- `Register` rejects nil, blank, and duplicate trap types; `Types` preserves registration
  order and is safe under the race detector.

Given/When/Then:

- **Given** a dispatcher with handlers `probe` and `github_pr`, **when** `Types()` is called,
  **then** it returns `["probe", "github_pr"]` in registration order.
- **Given** a request with a blank `TrapType` and `Config.Type = "probe"`, **when** `Poll`
  runs, **then** the `probe` handler receives it.
- **Given** a request with an unknown type, **when** `Poll` runs, **then** the error wraps
  `ErrUnknownTrapType` and lists the registered types.
- **Given** a handler returning an error, **when** `Poll` runs, **then** the error is wrapped
  with the trap address and the outcome is never silently mapped to `WAITING`.

### US2 — Probe PASS

As an operator, when the probe tool returns a status listed in `pass_on`, the host step
succeeds and exposes the tool's `{ outcome, summary, payload }`.

Acceptance:

- `State == PollPass`, `LastObserved == status`.
- `Output` is exactly `{outcome, summary, payload}`; no `address`/`kind`/`type`/`name`
  attribute is added (052c merges the plan value).
- The payload is preserved exactly, including an absent payload as a null dynamic value.

### US3 — Probe REWORK

As an operator, when the probe status matches a `rework.on` entry, the step is routed to the
matching rework with the tool summary as the reason.

Acceptance:

- `State == PollRework`, `ReworkName == cfg.Reworks[i].Name`, `ReworkOn == status`,
  `LastObserved == status`, `Output == cty.NilVal`.
- The first matching `rework` in source order wins.
- A blank tool `summary` falls back to the status text.
- `pass_on` wins if a malformed plan overlaps `pass_on` and `rework.on`.

### US4 — Probe WAITING

As an operator, when the probe reports any other status (`pending`, `waiting`, `queued`, …),
the step stays armed and is retried on the next tick.

Acceptance:

- `State == PollWaiting`, `LastObserved == status`, `Output == cty.NilVal`, no error.
- A probe never emits `PollPRClosed`.

### US5 — `env_refs` isolation

As a security owner, I want the probe tool to receive only the declared `env_refs`, resolved
from the injected resolver, so undeclared host credentials can never leak.

Acceptance:

- Only declared source names are looked up; the runner receives exactly the declared
  destination map.
- An undeclared host variable (`t.Setenv`) is never forwarded.
- Missing or blank source values error without calling the runner.
- Reserved destination keys (`SOFA_`, `DAPR_`, `PLUGIN_` prefixes, `GIT_DIR`,
  `GIT_WORK_TREE`, `GIT_INDEX_FILE`, `GIT_TERMINAL_PROMPT`) are rejected.
- Error text names keys only and never contains a secret value.
- Diagnostics stay clean even when the tool echoes a declared value back: the raw,
  whitespace-trimmed and NFC-composed spellings of every materialized value are scrubbed from
  `LastObserved`, the rework `Summary` and wrapped runner errors, because the typed tool output
  path decodes with `ctyjson.Unmarshal` and `cty.StringVal` composes to NFC.

### US6 — Reuse the `action "tool"` execution path

As a maintainer, I want probe tool invocation to reuse `actionruntime.NewToolHandler` so
tool compilation, staging, container execution, env filtering and sandbox selection are not
duplicated.

Acceptance:

- `ActionToolProbeRunner` builds `actionruntime.ActionAddress{Type: "tool", Name: <trap name>}`
  and `ToolActionBinding{ToolID, SandboxAddress}` and calls the handler once.
- Exactly one temp work dir is created per invocation and removed on success and error.
- No retry/timeout fields are set; polling is the retry loop.

## Functional requirements

- FR-001 `PollState` values are `WAITING`, `PASS`, `REWORK`, `PR_CLOSED` (the last reserved
  for 052b).
- FR-002 The dispatcher is mutex-protected; `Types()` returns a copy.
- FR-003 The dispatcher does not enforce `timeout`, does not register reminders, and does not
  sleep.
- FR-004 The probe handler validates: `cfg.Type` (when set), `tool`, resolved sandbox
  reference (`kind == "sandbox"`, non-blank address), input object, env refs, output object.
- FR-005 Output contract violations wrap `ErrProbeOutput` and never include payload content.
  This covers `validateProbeOutput` failures on the decoded object and every output rejection
  raised earlier by the reused tool handler: a success response the typed decoder rejects
  (`output type mismatch:`), a decoded output that violates the declared constraint
  (`output constraint failed:`), and a successful process whose response never parsed
  (`invalid response:` for Go tools, `invalid JSON stdout:` for external tools). The adapter
  classifies all of them as `ErrProbeOutput` and renders only the trap address and tool id,
  never stderr, decoder details (which quote payload attribute names) or constraint issues.
  Unrelated compile, staging, sandbox, transport and nonzero-exit failures stay ordinary errors
  so 052c can keep polling them, and that holds even when their diagnostics quote an output
  marker: classification is anchored to the executor's fixed message position, never a search
  of the rendered text. Classification must also survive the handler's own diagnostic
  redaction: because `internal/action/runtime` rewrites every materialized env value of three
  bytes or more to `[REDACTED]` across the whole message, a declared value that overlaps a
  marker (e.g. `mismatch`) must not turn a genuine output rejection into an ordinary error.
- FR-006 Runner errors wrap `trap <address> probe poll: <cause>` and are never converted to
  `WAITING`.
- FR-007 The handler never mutates `cfg`.

## Non-goals

- `github_pr` polling, CI settlement, PR-closed intervention (052b).
- Outer timeout, reminders, daemon endpoint, `after_chain` integration (052c).
- New HCL fields, planner defaults, or sandbox selection rules.
- Real tool/container execution tests (Tier 2); this slice is Tier 1 only.

## Success criteria

- Exactly `poller.go`, `probe_handler.go`, `probe_handler_test.go` under
  `internal/trap/runtime`; no `github_pr_handler.go`.
- All mandated tests pass, including `-race`.
- `gofmt -l .` empty, `go vet ./...` and `go test ./... -count=1` pass.
- No file outside the allowed list changes.
