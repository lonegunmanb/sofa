# Tasks — Slice 052a: `internal/trap/runtime` poller + `trap "probe"` handler

TDD order: failing tests before implementation. Every item is ticked and the Red/Green/gate
evidence is recorded in the verification log at the end.

Blueprint: `docs/stage5/052-trap-polling-probe-and-github-pr.md` §1.2, §2, §3.1–§3.2 (probe
parts). Sub-slice boundaries: `github_pr` is 052b, the daemon `PollTrap` endpoint and
`after_chain` timeout/reminder wiring are 052c.

## Phase 1 — Spec Kit artifacts

- [x] **T001** `specs/052a-trap-runtime-poller-and-probe/spec.md`: purpose, hard scope boundary
  (052b/052c deferred), user stories US1–US6 with Given/When/Then acceptance scenarios
  (default interval + timeout helpers + unified dispatcher, PASS, REWORK, WAITING, env-ref
  isolation), FR-001..FR-007, non-goals, success criteria.
- [x] **T002** `plan.md`: technical approach, Constitution Check table (I–VI), Complexity
  Tracking (none) and the explicit justification for reusing `internal/action/runtime`'s tool
  handler instead of duplicating `internal/tool/runtime` + `internal/sandbox/runtime`.
- [x] **T003** `research.md`: R1–R8 evidence from the inspected sources (`TrapConfig` fields,
  `DefaultPollInterval`, `ToolHandlerOptions`, race-freedom of per-call handler construction,
  why the outer trap `timeout` belongs to 052c).
- [x] **T004** `data-model.md`: `PollState`, `PollRequest`, `PollOutcome`, `ProbeInvocation`,
  `ProbeRunner`, `PollHandler`/`Poller`/`Dispatcher` and invariants 1–11.
- [x] **T005** `contracts/poll-contract.md`: exact Go interfaces, outcome mapping table,
  error/wrapping rules and env isolation rules.
- [x] **T006** `quickstart.md`: how 052b/052c consume the package (no user-facing commands).

## Phase 2 — RED (tests only)

- [x] **T007** Create `internal/trap/runtime/probe_handler_test.go` with `testify/require`,
  table-driven cases and in-memory fakes (`fakePollHandler`, `probeRunnerFunc`,
  `recordingActionHandler`) plus helpers (`testProbeConfig`, `testProbeOutput`,
  `testProbeSandboxValue`, `requireNilProbeOutput`).
- [x] **T008** `TestDefaultTrapPollIntervalIsOneMinute` — alias equals `time.Minute` and
  `trapspec.DefaultPollInterval`; `PollInterval` nil/0/negative → 1m; explicit 30s preserved.
- [x] **T009** `TestPollTimeoutHelpers` — `PollDeadline` nil; `PollExpired` nil/before/equal/
  after; `PollTimeoutError` wraps `ErrPollTimeout` and includes address, duration and last
  observed status.
- [x] **T010** `TestPollerDispatchesByTrapType` — routing, `Types()` order + copy semantics,
  unknown type wraps `ErrUnknownTrapType` and lists registered types, type/address fallback to
  config, nil context normalization.
- [x] **T011** `TestPollerRegistrationErrors` and `TestPollerWrapsHandlerErrorWithAddress` —
  nil/blank/duplicate registration errors; handler errors wrapped with the trap address and
  never mapped to `PollWaiting`.
- [x] **T012** `TestDispatcherIsRaceSafe` — concurrent `Poll`/`Types`/`Register` under `-race`.
- [x] **T013** `TestProbeHandlerPassExposesOutcomeSummaryPayload` and
  `TestProbeHandlerPassWithoutPayloadUsesNullDynamic` — PASS output has exactly `outcome`,
  `summary`, `payload` (no `address`/`kind`/`type`/`name`); `LastObserved` set; missing payload
  is `cty.NullVal(cty.DynamicPseudoType)`.
- [x] **T014** `TestProbeHandlerReworkCarriesSummaryAndReworkName` and
  `TestProbeHandlerReworkUsesFirstMatchingBlockInSourceOrder` — REWORK carries `ReworkName`,
  `ReworkOn`, `Summary` (tool summary with status fallback), nil output, first match wins.
- [x] **T015** `TestProbeHandlerOtherStatusesWait` and
  `TestProbeHandlerPassWinsOverOverlappingRework` — `pending`/`waiting`/`queued`/unknown →
  WAITING with `LastObserved` and no error; `pass_on` wins over an overlapping `rework.on`.
- [x] **T016** `TestProbeHandlerEnvRefsIsolation` with 8 subtests — only declared source names
  looked up, request resolver overrides the handler resolver, `t.Setenv` of an undeclared
  variable never forwarded, missing/blank declared ref fails before invoking the runner,
  reserved `SOFA_`/`DAPR_`/`PLUGIN_`/`GIT_*` destinations rejected (case-insensitive), invalid
  destination names rejected, error text never contains the secret value.
- [x] **T017** `TestProbeHandlerRejectsInvalidOutput` (9 cases) and
  `TestProbeHandlerIgnoresExtraOutputAttributes` — null/non-object/missing status/blank
  status/non-string status/unknown payload/unknown status attribute all wrap `ErrProbeOutput`;
  extra attributes ignored.
- [x] **T018** `TestProbeHandlerPropagatesRunnerError`, `TestProbeHandlerRequiresTool`,
  `TestProbeHandlerRejectsWrongTrapType` and `TestNewProbeHandlerRequiresRunner`.
- [x] **T019** `TestProbeHandlerRequiresResolvedSandbox` with 6 cases — null/missing block,
  wrong `kind`, blank `address`, non-object value.
- [x] **T020** `TestActionToolProbeRunnerInvokesToolHandlerAndCleansTempDir`,
  `TestActionToolProbeRunnerCleansTempDirOnError`,
  `TestActionToolProbeRunnerRejectsBadHandlerType`,
  `TestActionToolProbeRunnerRequiresToolID` and `TestActionToolProbeRunnerTempDirFailure` —
  injected `actionruntime.Handler` observes `Type == "tool"`, `Config`, `EnvVars` and a
  non-empty `WorkDir` that is removed afterwards, on both the success and error paths.
- [x] **T021** Run `go test ./internal/trap/runtime/... -count=1` before any implementation and
  record the compile RED output below.

## Phase 3 — GREEN

- [x] **T022** Stub `poller.go` / `probe_handler.go` (declarations only, no behavior) and
  confirm every assertion fails for the expected reason (stub RED below).
- [x] **T023** `poller.go`: package doc citing the blueprint; `DefaultTrapPollInterval` alias;
  `PollState` constants incl. the 052b-reserved `PollPRClosed`; `PollRequest`/`PollOutcome`;
  `PollHandler`/`Poller`; `Dispatcher` with mutex + handlers map + ordered types;
  `NewDispatcher`/`Register`/`Poll`/`Types` with nil/blank/duplicate rejection, type and
  address fallback, `ErrUnknownTrapType` message listing registered types, handler errors
  wrapped with the trap address and never mapped to a `PollState`.
- [x] **T024** `poller.go`: `ErrPollTimeout`/`ErrUnknownTrapType` sentinels and the
  `PollInterval`/`PollDeadline`/`PollExpired`/`PollTimeoutError` helpers. No timeout
  enforcement, no reminder registration, no sleeping.
- [x] **T025** `probe_handler.go`: `ErrProbeOutput`, `ProbeInvocation`, `ProbeRunner`,
  `ProbeHandlerOptions`, `ProbeHandler` (`TrapType() == "probe"`, runner required).
- [x] **T026** `ProbeHandler.Poll`: address/type normalization, required `tool`, sandbox
  reference resolution via `internal/spec.ValidateBlockReference`, input normalization
  (`NilVal`/null → empty object, map → object, object preserved, wholly known), env resolution
  from `env_refs` only (sorted destinations, reserved/invalid rejection, no `os.Environ`),
  single `Runner.Invoke`, output contract validation wrapping `ErrProbeOutput`, and the
  deterministic PASS → REWORK → WAITING mapping (probe never emits `PollPRClosed`).
- [x] **T027** `probe_handler.go`: `ActionToolProbeRunnerOptions` and
  `ActionToolProbeRunner`/`NewActionToolProbeRunner`/`Invoke` reusing
  `actionruntime.NewToolHandler` with per-call `ToolActionBinding`, one temp work dir per
  invocation removed on every path, handler-type validation, and a `NewHandler` test seam. No
  retry/timeout fields set.
- [x] **T028** REFACTOR: shared helpers (`probeAttribute`, `sortedProbeKeys`,
  `validateProbeEnvKey`, `mapProbeOutcome`, `trapNameFromAddress`) with unchanged behavior;
  every exported identifier documented; package doc lives in `poller.go`. Tests stay green.

## Phase 4 — Gates

- [x] **T029** `gofmt -l .` → no output.
- [x] **T030** `go vet ./...` → success.
- [x] **T031** `go test ./internal/trap/runtime/... -count=1` → pass.
- [x] **T032** `go test ./internal/trap/runtime/... -race -count=1` → pass.
- [x] **T033** `go test ./... -count=1` → pass, no regressions.
- [x] **T034** Inspect `git status --short`; only the three allowed Go files and
  `specs/052a-trap-runtime-poller-and-probe/**` changed. No Git mutations were run.

## Verification log

### Compile RED (T021, test file only — no production files)

`go test ./internal/trap/runtime/... -count=1`:

```
internal/trap/runtime/probe_handler_test.go:141:26: undefined: DefaultTrapPollInterval
internal/trap/runtime/probe_handler_test.go:144:27: undefined: PollInterval
internal/trap/runtime/probe_handler_test.go:172:30: undefined: ErrPollTimeout
internal/trap/runtime/probe_handler_test.go:181:37: undefined: PollOutcome
internal/trap/runtime/probe_handler_test.go:181:75: undefined: PollHandler
internal/trap/runtime/probe_handler_test.go:184:35: undefined: NewDispatcher
internal/trap/runtime/probe_handler_test.go:296:23: undefined: ProbeInvocation
internal/trap/runtime/probe_handler_test.go:297:23: undefined: NewProbeHandler
internal/trap/runtime/probe_handler_test.go:298:23: undefined: ProbeHandlerOptions
too many errors
FAIL	github.com/lonegunmanb/sofa/internal/trap/runtime [build failed]
```

The package did not exist, so the tests could not even compile — the expected RED for a
brand-new package.

### Stub RED (T022, declarations only)

`go test ./internal/trap/runtime/... -count=1` with nil/not-implemented stubs:

```
--- FAIL: TestDefaultTrapPollIntervalIsOneMinute (0.00s)   expected: 1m0s actual: 0s
--- FAIL: TestPollTimeoutHelpers (0.00s)                   expected error wrapping ErrPollTimeout, got nil
--- FAIL: TestPollerDispatchesByTrapType (0.00s)            expected: [probe github_pr] actual: []
--- FAIL: TestPollerRegistrationErrors (0.00s)              An error is expected but got nil
--- FAIL: TestPollerWrapsHandlerErrorWithAddress (0.00s)   An error is expected but got nil
--- FAIL: TestProbeHandlerPassExposesOutcomeSummaryPayload (0.00s)
                                                           Not equal: expected: "probe" actual: ""
... (22 top-level FAIL lines, 50 FAIL lines in total)
FAIL	github.com/lonegunmanb/sofa/internal/trap/runtime	0.0xxs
```

Every failure was a missing-behavior failure (wrong `TrapType`, nil where an error was
expected, `errors.New("not implemented")` from the runner), never a test-harness or compile
problem.

### Drift found and fixed during GREEN (T023)

`TestPollerRegistrationErrors` ended with `require.Error` on a `Poll` through a fake handler
that returns `nil` — that asserted the opposite of the contract (the dispatcher must only wrap
handler errors, never invent one). The assertion was replaced with the correct expectation
(no error, `Types()` unchanged) plus a separate dispatcher that proves the error path. No
production behavior was changed to satisfy the bad assertion.

### Green evidence (T031)

```
$ go test ./internal/trap/runtime/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.011s
```

26 top-level tests, 40+ subtests, all passing.

### Race evidence (T032)

```
$ go test ./internal/trap/runtime/... -race -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	1.039s
```

### Format / vet (T029, T030)

```
$ gofmt -l .
(no output)

$ go vet ./...
(exit code 0, no output)
```

### Full suite (T033)

```
$ go test ./... -count=1 | grep -c '^ok'
50
$ go test ./... -count=1 | grep -E '^(FAIL|---)'
(no output)

$ go test ./... -count=1 | grep 'trap/runtime'
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.017s
ok  	github.com/lonegunmanb/sofa/internal/trap/spec	0.025s
```

50 packages ok, zero failures, zero regressions.

### Scope audit (T034)

Only these paths were written:

1. `internal/trap/runtime/poller.go` (new)
2. `internal/trap/runtime/probe_handler.go` (new)
3. `internal/trap/runtime/probe_handler_test.go` (new)
4. `specs/052a-trap-runtime-poller-and-probe/**` (new)

No `github_pr_handler.go`, no `internal/actor/**`, `internal/worker/daemon/**`,
`internal/planner/**`, `internal/applyeval/**`, `internal/trap/spec/**`, `internal/action/**`,
`internal/tool/**`, `internal/sandbox/**`, `docs/**`, `README.md`, `AGENTS.md`, `.specify/**`,
`go.mod` or `go.sum` changes. No new dependencies. No Git commands were run.

## Phase 5 — QC round 1 repairs

Four blockers were raised and accepted in QC round 1. Every repair keeps the frozen slice
contracts intact: probe `pass_on` / `rework.on` matching and the PASS plan value still use
the raw tool status, and `ActionAddress.Name` is still the trap label.

### QC-001 — probe diagnostics never leak materialized `env_refs` values

- [x] **T035** RED: `TestProbeHandlerRedactsEnvValuesFromRunnerError`,
  `TestProbeHandlerRedactsShortEnvValuesFromRunnerError`,
  `TestProbeHandlerRedactsLastObservedForTimeoutDiagnostics`,
  `TestProbeHandlerRedactsReworkDiagnostics`. Before the repair, `Poll` wrapped the runner
  cause with a plain `%w` (leaking the value) and `mapProbeOutcome` copied the raw tool status
  into `LastObserved`, so `PollTimeoutError` interpolated the secret verbatim.
- [x] **T036** GREEN: `probeRedactor` + `newProbeRedactor` collect the *materialized* env
  values only (never `os.Environ`) and `redact` replaces them longest-first. Deliberately
  stricter than `internal/action/runtime`'s `toolActionRedactMinLength = 3`, which skips short
  values; a probe must never leak a declared secret at any length.
- [x] **T037** GREEN: `probeRedactedError` keeps `errors.Is`/`errors.As` working through
  `Unwrap()` while `Error()` returns scrubbed text; `Poll` wraps runner failures as
  `trap <address> probe poll: %w` around it.
- [x] **T038** GREEN: `mapProbeOutcome` now redacts `LastObserved`, `Summary` and `ReworkOn`,
  while state routing and `output.outcome` keep the raw status.

### QC-002 — keyed traps keep their authoritative label

- [x] **T039** RED: `TestProbeHandlerPropagatesAuthoritativeTrapName` and
  `TestActionToolProbeRunnerUsesAuthoritativeTrapName` (keyed address `[blue]`, dotted key
  `[blue.v2]`, unkeyed address). Before the repair `trapNameFromAddress` split on the last dot
  only, yielding `ready_check[blue]` (and `v2]` for a dotted key).
- [x] **T040** GREEN: `ProbeInvocation.TrapName` carries the authoritative label resolved by
  `probeTrapName` (`req.TrapName`, else `cfg.Name`); `Invoke` uses `probeActionName`
  (`TrapName`, else `trapNameFromAddress`).
- [x] **T041** GREEN: `trapNameFromAddress` strips a trailing `[...]` instance suffix before
  the dot split so hand-built invocations still behave.

### QC-003 — FR-004 input contract proven through `Poll`

- [x] **T042** RED: `TestProbeHandlerInputContract` is table-driven through `Poll` and
  inspects the exact object handed to the runner: `cty.NilVal`, `null` empty object and
  `null` dynamic → `cty.EmptyObjectVal`; object passthrough; map → equivalent object; string /
  number / list / partially-unknown object rejected with **zero** runner calls. Every case also
  asserts the caller's `TrapConfig` is unchanged.
- [x] **T043** GREEN: no production change was required — the existing `normalizeProbeInput`
  already satisfied FR-004; the gap was test coverage only
  (`normalizeProbeInput` 36.4% → 100.0%).

### QC-004 — the real `action 'tool'` adapter path and concurrent registration

- [x] **T044** RED: `TestActionToolProbeRunnerUsesDefaultToolHandler` drives the real
  `actionruntime.NewToolHandler` with an in-memory `ToolCompiler` and a fake
  `sandboxruntime.Engine` (host sandbox, `AllowHost`), asserting the compiled tool id, the
  returned `{count: 1}` output, that `Exec` receives exactly the probe env, and that the temp
  work dir is gone afterwards. No container daemon or network is involved.
- [x] **T045** RED: `TestActionToolProbeRunnerToolHandlerOptionsForwarding` asserts
  `toolHandlerOptions` binds the exact planned `ActionAddress` (and rejects others) and
  forwards `Compiler`/`HostEngine` by identity plus `BundleDir`/`ImportsDir`/`WorkspaceDir`/
  `SkillDirs`/`LookupEnv`/`AllowHost`; `TestActionToolProbeRunnerDefaultHandlerErrorWrapsAddress`
  covers the nil-`NewHandler` failure path.
- [x] **T046** RED: `TestDispatcherIsRaceSafe` now runs four writer goroutines performing 50
  `Register` calls each concurrently with `Poll` and `Types`, asserting a final
  `Types()` length of `1 + 4*50` — the concurrent-write coverage T012 requires.
- [x] **T047** GREEN: no production change was required for T044–T046; `toolHandlerOptions`
  moved from 0.0% to 100.0% coverage.

## Phase 6 — QC round 2 repairs

Round 2 confirmed the round-1 repairs on disk and isolated two residual issues: the redactor
compared against the *untrimmed* materialized value while `validateProbeOutput` trims the status
(and `mapProbeOutcome` trims the rework reason), and the PASS defaults were still asserted only
through a helper that always emits a `summary` key.

### QC-006 — padded echoed values are scrubbed (RED first)

- [x] **T048** RED: `TestProbeHandlerRedactsPaddedEnvValueEchoedAsStatus` (resolver returns
  `"  padded-credential-4ab1  "`, runner echoes it verbatim as the status) and
  `TestProbeHandlerRedactsPaddedEnvValueEchoedAsReworkSummary` (tab/newline padded value echoed
  verbatim and embedded in `"rejected …"`). Before the fix both leaked — captured RED:

  ```
  --- FAIL: TestProbeHandlerRedactsPaddedEnvValueEchoedAsStatus
      "padded-credential-4ab1" should not contain "padded-credential-4ab1"
  --- FAIL: TestProbeHandlerRedactsPaddedEnvValueEchoedAsReworkSummary/verbatim_padding
      "padded-summary-9ce2" should not contain "padded-summary-9ce2"
  --- FAIL: TestProbeHandlerRedactsPaddedEnvValueEchoedAsReworkSummary/padded_inside_a_message
      "rejected \tpadded-summary-9ce2" should not contain "padded-summary-9ce2"
  ```
- [x] **T049** GREEN: `newProbeRedactor` registers each distinct non-empty value **and** its
  trimmed form (`strings.TrimSpace`, empty trim skipped), still ordered longest-first so the
  widest spelling wins. `resolveProbeEnv` continues to forward the declared value verbatim
  (asserted as `received.Env["TOKEN"] == padded`), and outcome matching/`output.outcome` still
  use the raw status.

### QC-005 — PASS defaults pinned exactly

- [x] **T050** RED: `TestProbeHandlerPassOutputDefaults` replaces the former
  `TestProbeHandlerPassWithoutPayloadUsesNullDynamic`, which always sent a `summary` key and
  asserted only `IsNull()` on the payload. The new table covers summary absent, summary
  `null`, summary `""`, and a present `cty.NullVal(cty.String)` payload, asserting an empty
  `Summary`, the exact `{outcome, summary, payload}` attribute set and `RawEquals` against
  `cty.NullVal(cty.DynamicPseudoType)` (or the preserved typed null). Mutation check proving the
  new assertion is load-bearing — defaulting the payload to `cty.NullVal(cty.String)` fails the
  test, which the old `IsNull()` assertion could not detect:

  ```
  --- FAIL: TestProbeHandlerPassOutputDefaults/summary_absent_defaults_to_empty_and_payload_to_the_dynamic_null
      payload = cty.NullVal(cty.String), want cty.NullVal(cty.DynamicPseudoType)
  ```
- [x] **T051** GREEN: no production change — `validateProbeOutput` already treats an absent/null
  summary as `""` and an absent payload as the dynamic null; the gap was assertion strength only.

### QC round 2 verification log

```
$ gofmt -l .                                        # (no output)
$ go test ./internal/trap/runtime/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.013s

$ go test ./internal/trap/runtime/... -race -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	1.041s

$ go vet ./...
(no output, exit 0)

$ go test ./... -count=1
EXIT 0 — 50 packages ok, zero FAIL lines

$ go test ./internal/trap/runtime/... -coverprofile
total: (statements) 94.9%   (round 1: 94.1%)
```

Scope unchanged: `internal/trap/runtime/probe_handler.go`,
`internal/trap/runtime/probe_handler_test.go` and this spec directory. `poller.go` still needs no
change — it interpolates whatever safe `LastObserved` the probe boundary hands it. No Git
commands were run.

### QC repair verification log

```
$ gofmt -l internal/trap/runtime/            # (no output)
$ go test ./internal/trap/runtime/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.013s

$ go test ./internal/trap/runtime/... -race -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	1.044s

$ go vet ./...
(no output, exit 0)

$ go test ./... -count=1
EXIT=0   # 50 packages ok, zero FAIL lines

$ go test ./internal/trap/runtime/... -count=1 -coverprofile=/tmp/c.out
total: (statements) 94.1%
  normalizeProbeInput  100.0%   (was 36.4%)
  toolHandlerOptions   100.0%   (was  0.0%)
  probeActionName      100.0%
  probeTrapName        100.0%
  trapNameFromAddress  100.0%
```

Scope audit for the repair round is unchanged: only `internal/trap/runtime/probe_handler.go`,
`internal/trap/runtime/probe_handler_test.go` and this spec directory were touched. `poller.go`
needed no change (it already accepted whatever `LastObserved` value it is given; the probe
boundary now supplies a safe one). No Git commands were run.

## Deferred to later slices

- **052b** — `internal/trap/runtime/github_pr_handler.go`: the `github_pr` state machine, PR
  metadata in `PollOutcome.Details`, and the `PollPRClosed` outcome.
- **052c** — the daemon `PollTrap` endpoint, `after_chain` poll scheduling, per-step reminder
  registration, `PollInterval` scheduling and the outer `timeout` enforcement built on
  `PollDeadline`/`PollExpired`/`PollTimeoutError`.

## Phase 7 — QC round 3 repair

Round 3 accepted QC-007: the diagnostic redactor matched whitespace-trimmed spellings but not the
NFC normalisation the typed tool output path applies, so a non-NFC declared secret echoed by the
tool survived in `LastObserved`, `PollTimeoutError` and the rework `Summary`.

- [x] **T052** RED: added `TestProbeNormalizationFixtureIsMeaningful` (proves the fixture is a real
  decomposition: raw ≠ composed, `cty.NormalizeString(raw) == composed`,
  `cty.StringVal(raw).AsString() == composed`), plus three Poll-level regressions — the resolver
  supplies the decomposed credential and the runner echoes the composed spelling as a WAITING
  `status`, as a REWORK `summary`, and inside a runner error. Each asserts the raw bytes are
  forwarded verbatim and that neither spelling appears in `LastObserved`, `PollTimeoutError` text,
  `Summary` or the wrapped error, while the state mapping and `errors.Is` are unchanged. Captured
  RED before the fix:

  ```
  --- FAIL: TestProbeHandlerRedactsNormalizedEnvValueEchoedAsStatus
      "café-token-7d21" should not contain "café-token-7d21"
      Messages: NFC spelling of the credential leaked
  --- FAIL: TestProbeHandlerRedactsNormalizedEnvValueEchoedAsReworkSummary
      "rejected café-token-7d21" does not contain "[REDACTED]"
  --- FAIL: TestProbeHandlerRedactsNormalizedEnvValueInRunnerError
      "trap trap.probe.ready_check probe poll: echo café-token-7d21: probe tool exploded"
      should not contain "café-token-7d21"
  ```
- [x] **T053** GREEN: `newProbeRedactor` now registers four spellings per distinct non-empty
  materialized value — raw, trimmed, `cty.NormalizeString(raw)` and
  `cty.NormalizeString(TrimSpace(raw))` — empty forms skipped, still deduplicated and ordered
  longest-first. `ProbeInvocation.Env` still carries the original bytes; routing, `pass_on`/`rework.on`
  matching and `output.outcome` are untouched. `poller.go` needed no change.

### QC round 3 verification log

```
$ go test ./internal/trap/runtime/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.016s

$ go test ./internal/trap/runtime/... -race -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	1.046s

$ gofmt -l .
(no output)

$ go vet ./...
(no output, exit 0)

$ go test ./... -count=1
EXIT 0 — 50 packages ok, zero FAIL lines

$ go test ./internal/trap/runtime/... -count=1 -cover
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.015s	coverage: 94.9% of statements
```

Scope audit: only `internal/trap/runtime/probe_handler.go`,
`internal/trap/runtime/probe_handler_test.go` and this spec directory changed. No new
dependencies (`cty.NormalizeString` and `golang.org/x/text` were already transitive). No Git
commands were run.

## Phase 8 — QC-008 repair (typed tool-output rejection)

QC-008: a malformed tool output rejected by the reused typed tool handler bypassed the probe
output contract. `ActionToolProbeRunner.Invoke` returned the handler error unchanged, so `Poll`
took its generic runner-error branch: the error did not satisfy `errors.Is(err, ErrProbeOutput)`
and the rendered text contained the cty decoder's payload-derived detail (`unsupported attribute
"unexpected_payload_key"`).

- [x] **T054** RED: added `TestProbeHandlerRejectsMalformedTypedToolOutput`, which drives
  `ProbeHandler` → real `ActionToolProbeRunner` → real `actionruntime.NewToolHandler` with an
  in-memory host engine whose stdout is `{"accepted":true,"output":{"count":1,
  "unexpected_payload_key":"do-not-leak-8f2c"}}`. Captured RED (decoder text leaked, no
  `ErrProbeOutput`):

  ```
  Target error should be in err chain:
      expected: "trap probe output"
      in chain: "trap trap.probe.ready_check probe poll: trap trap.probe.ready_check probe:
                 action action.tool.ready_check tool "check_tool" failed: go_tool check_tool
                 output type mismatch: unsupported attribute "unexpected_payload_key""
  ```
- [x] **T055** RED: added `TestProbeHandlerSanitizesToolInvocationFailureText` — a handler failure
  carrying payload-only text (and a wrapped sentinel) must be rendered without that text, must
  **not** be classified as `ErrProbeOutput`, and must keep `errors.Is(err, sentinel)` true.
  Before the fix it failed on the missing tool id (`... does not contain "check_tool"`), i.e. the
  boundary still forwarded handler text.
- [x] **T056** GREEN: added `probeToolFailureError` plus `newProbeToolFailureError` /
  `probeTypedOutputRejection` in `probe_handler.go`. `Invoke` now sanitises every handler
  failure to either `trap <addr> probe: tool "<id>" returned malformed output` or
  `... invocation failed`, preserving `Unwrap` and reporting `ErrProbeOutput` only through an
  `Is` method when the cause carries one of the two frozen output markers
  (` output type mismatch: `, `returned invalid output type`). `Poll` returns that error
  unchanged (already address-scoped) instead of re-wrapping it; output violations never become
  `WAITING`, and transport/compile/sandbox failures keep their ordinary semantics for 052c.
- [x] **T057** `TestProbeToolFailureClassification` pins both frozen markers in a table
  (typed decode mismatch → `ErrProbeOutput`; handler output-type check → `ErrProbeOutput`;
  container transport failure and non-zero exit code → ordinary error). Every case asserts the
  payload text is absent, the address/tool id are present, the expected safe detail is used and
  `errors.Is(err, cause)` still holds.
- [x] **T058** Docs: `contracts/poll-contract.md` gained the QC-008 classification and
  sanitisation table; `spec.md` FR-005 and `data-model.md` invariant 10 were extended.

### QC-008 verification log

```
$ go test ./internal/trap/runtime/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.015s

$ go test ./internal/trap/runtime/... -race -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	1.048s

$ gofmt -l .
(no output)

$ go vet ./...
(no output, exit 0)

$ go test ./... -count=1
EXIT 0 — 50 packages ok, zero FAIL lines

$ go test ./internal/trap/runtime/... -count=1 -cover
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.016s	coverage: 94.2% of statements
```

Scope unchanged: `internal/trap/runtime/probe_handler.go`,
`internal/trap/runtime/probe_handler_test.go` and this spec directory. `poller.go` needed no
change. No edits to `internal/tool/runtime`, `internal/action/runtime` or any other forbidden
package; no new dependencies. No Git commands were run.

## Phase 9 — QC-009: anchored output-violation classification

QC-009: `probeTypedOutputRejection` searched the whole rendered error for either marker, so a
nonzero exit or execution failure whose stderr quoted ` output type mismatch: ` was promoted to
`ErrProbeOutput` — telling 052c to stop polling a real command failure.

- [x] **T059** Replace the substring search with position-anchored regexps:
  `^action \S+ tool "[^"]*" failed: (?:go_tool|external_tool) \S+ output type mismatch: ` and
  the exact form `^action \S+: tool "[^"]*" returned invalid output type$`. Only the executor's
  typed-decode prefix can occupy the slot immediately after the handler's `failed: ` wrapper;
  tool stderr always follows `exited with code <n>: ` or `execution error: ... (`, so it can
  never shift the match.
- [x] **T060** RED first: with the old substring search restored, both new regressions failed —
  `TestProbeToolFailureClassification` collision rows and
  `TestProbeHandlerDoesNotClassifySpoofedOutputMarkerAsOutputViolation` reported
  `found: "trap probe output"` for a nonzero exit and for an execution failure whose stderr
  quoted the marker.
- [x] **T061** `TestProbeToolFailureClassification` fixtures were rewritten to the real composed
  shapes (`action <addr> tool "<id>" failed: go_tool|external_tool <name> output type mismatch: …`,
  the handler's own `action <addr>: tool "<id>" returned invalid output type`) and extended with
  three collision rows: nonzero exit whose stderr imitates the marker, execution error whose
  message imitates it, and stderr imitating the whole handler wrapper. All render
  `... invocation failed` and never `ErrProbeOutput`.
- [x] **T062** `TestProbeHandlerDoesNotClassifySpoofedOutputMarkerAsOutputViolation` drives the
  real `ProbeHandler` → `ActionToolProbeRunner` → `NewToolHandler` chain with a scripted host
  engine (`probeScriptedEngine`) for the same three collisions: `require.NotErrorIs(err,
  ErrProbeOutput)`, no `WAITING`, address and tool id present, and the payload key, payload
  value and `output type mismatch` phrase all absent from the diagnostic.
- [x] **T063** `TestProbeHandlerStillClassifiesGenuineTypedOutputMismatch` keeps the positive
  path honest: a decoder mismatch from the same scripted engine still yields `ErrProbeOutput`
  with no payload key in the text.
- [x] **T064** Docs: `contracts/poll-contract.md` now states the position-anchored rule and the
  reachability argument for the `returned invalid output type` branch; `spec.md` FR-005 and
  `data-model.md` invariant 10 note that command failures quoting a marker stay ordinary errors.

### QC-009 verification log

```
$ go test ./internal/trap/runtime/... -run 'TestProbeToolFailureClassification|TestProbeHandlerDoesNotClassifySpoofedOutputMarkerAsOutputViolation|TestProbeHandlerStillClassifiesGenuineTypedOutputMismatch' -count=1 -v
--- PASS: TestProbeToolFailureClassification (7 subtests)
--- PASS: TestProbeHandlerDoesNotClassifySpoofedOutputMarkerAsOutputViolation (3 subtests)
--- PASS: TestProbeHandlerStillClassifiesGenuineTypedOutputMismatch
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime

$ go test ./internal/trap/runtime/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.032s
```

Scope unchanged: `internal/trap/runtime/probe_handler.go`,
`internal/trap/runtime/probe_handler_test.go` and this spec directory. No forbidden package
edits, no new dependencies, no Git commands.

## Phase 10 — QC-010 / QC-011: redaction-independent classification and unparsable success responses

Round-3 review found two remaining holes after the QC-009 anchoring work:

- **QC-010** — the anchor itself is unstable because the frozen handler rewrites the message.
  `internal/action/runtime/tool_handler.go:193` and `:624-648` run `toolActionRedactError` over
  the *whole* composed message, replacing every materialized env value of
  `toolActionRedactMinLength` (= 3) bytes or more with `[REDACTED]` in sorted-key order. A
  permitted `env_refs` value of `mismatch` therefore renders
  `go_tool check_tool output type [REDACTED]: …`, which no anchored literal/regex can match: the
  diagnostic stayed safe, but `errors.Is(err, ErrProbeOutput)` was lost.
- **QC-011** — `internal/tool/runtime/executor.go:345-347` and `:408-410` reject a *successful*
  process whose response cannot be parsed, as `invalid response: ` (Go protocol) and
  `invalid JSON stdout: ` (external protocol). Both are output-contract violations, but neither
  was in the classified set, so they behaved like transport failures.

### Design decision

Matching rendered text cannot be made correct, because redaction may rewrite any byte of the
message. Classification is therefore **symbolic**: the expected message shape is replayed
through the same substitution the handler performs.

- [x] **T065** Added `probeToolRedactMinLength` / `probeToolRedactedValue`, mirroring the frozen
  handler constants, and `probeToolRedactableValues`, which collects the substitutions in the
  handler's own sorted-key order.
- [x] **T066** Added `probeRedactedDiagnosticMatches(actual, expected, values, whole)`: a
  memoised DP in which each `[REDACTED]` occurrence consumes exactly one redactable value (a run
  of adjacent markers is handled by the same recursion) and every other byte must match
  literally. The search is bounded to `len(expected)` plus the maximum substitution growth, so a
  large tool stderr cannot blow up the table.
- [x] **T067** Replaced `probeDecodeFailurePattern` / `probeInvalidOutputTypePattern` /
  `probeTypedOutputRejection` with `probeToolFailureIsOutputViolation(addrString, toolID, env,
  cause)`, which matches `action <addr> tool "<id>" failed: (go_tool|external_tool) <id> <marker>`
  as a prefix for each marker and the defensive
  `action <addr>: tool "<id>" returned invalid output type` as a whole-message match. The anchor
  position is unchanged, so QC-009's anti-spoof guarantee holds.
- [x] **T068** Extended the classified markers with `output constraint failed: `,
  `invalid response: ` and `invalid JSON stdout: ` (QC-011), keeping exit/exec failures
  (`exited with code <n>: `, `execution error: … (`) out of the classified set.
- [x] **T069** `newProbeToolFailureError` now takes the rendered action address
  (`addr.String()`, which is exactly what the handler embeds) in addition to
  `ProbeInvocation`, whose `Address` stays the *trap* address used for the safe diagnostic.
- [x] **T070** Refactored the test helper into `newProbeRealToolRunnerForTool(t, tool, engine)`
  and added `probeTestExternalSpec` so both tool protocols can be driven through the real
  `actionruntime.NewToolHandler`.
- [x] **T071** **QC-010 regression** —
  `TestProbeHandlerClassifiesTypedOutputMismatchWhenEnvValueOverlapsMarker`: real handler, host
  Go tool, `cfg.EnvRefs = {"TOKEN": "HOST_TOKEN"}`, resolver returns `mismatch`, stdout carries
  an unexpected payload key. Asserts `errors.Is(err, ErrProbeOutput)`, no `WAITING`, that the
  underlying handler message *did* redact (`[REDACTED]` present, `output type mismatch:` absent —
  proving the fixture exercises the defect), and that neither the secret, the payload key nor the
  payload value appear in the diagnostic.
- [x] **T072** **QC-011 regression** —
  `TestProbeHandlerClassifiesMalformedSuccessfulToolResponse` table: Go tool stdout
  `{"accepted":true,<junk>` and external tool stdout `<junk>`. Asserts `errors.Is(err,
  ErrProbeOutput)`, no `WAITING`, address and tool id present, and no parser detail,
  `invalid response` or `invalid JSON stdout` text in the diagnostic.
- [x] **T073** Widened `TestProbeHandlerDoesNotClassifySpoofedOutputMarkerAsOutputViolation` into
  a 3×3 matrix: each of the three marker families (`output type mismatch:`,
  `invalid response:`, `invalid JSON stdout:`) quoted from a nonzero exit's stderr, from a
  transport/execution failure, and from stderr imitating the whole handler wrapper. All nine stay
  `NotErrorIs(ErrProbeOutput)`.
- [x] **T074** Docs: `contracts/poll-contract.md` gained a "Redaction replay (QC-010)" section, a
  four-row marker table and an updated classification table; `spec.md` FR-005 lists every
  classified rejection and the redaction constraint; `data-model.md` invariants 10/10a record the
  symbolic rule.

### RED evidence (captured before the implementation)

```
$ go test ./internal/trap/runtime/... -count=1 -run 'TestProbeHandlerClassifiesTypedOutputMismatchWhenEnvValueOverlapsMarker|TestProbeHandlerClassifiesMalformedSuccessfulToolResponse'
--- FAIL: TestProbeHandlerClassifiesTypedOutputMismatchWhenEnvValueOverlapsMarker
    Error: Target error should be in err chain:
           expected: "trap probe output"
           in chain: "trap trap.probe.ready_check probe: tool \"check_tool\" invocation failed"
                     "action action.tool.ready_check tool \"check_tool\" failed: go_tool check_tool output type [REDACTED]: unsupported attribute \"unexpected_payload_key\""
    Messages: handler redaction of an overlapping env value must not lose the output classification
--- FAIL: TestProbeHandlerClassifiesMalformedSuccessfulToolResponse/go_tool_success_response_is_not_valid_JSON
    in chain: "... failed: go_tool check_tool invalid response: invalid character 'n' looking for beginning of object key string"
--- FAIL: TestProbeHandlerClassifiesMalformedSuccessfulToolResponse/external_tool_success_stdout_is_not_valid_JSON
    in chain: "... failed: external_tool check_tool invalid JSON stdout: invalid character 'o' in literal null (expecting 'u')"
FAIL
```

Both chains are already sanitized (`trap <addr> probe: tool "<id>" invocation failed`), confirming
the residual defect was classification only, exactly as the review stated.

### Mutation check

Restoring the previous literal-prefix matching (`strings.HasPrefix` on the un-redacted expected
shape) re-fails the QC-010 case, and removing `invalid response: ` / `invalid JSON stdout: ` from
`probeToolOutputViolationMarkers` re-fails both QC-011 subtests, so the new assertions are
load-bearing rather than incidentally satisfied.

### Verification log

```
$ gofmt -l .
(no output)

$ go vet ./...
(no output)

$ go build ./...
BUILD_OK

$ go test ./internal/trap/runtime/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.025s

$ go test ./internal/trap/runtime/... -race -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	1.067s

$ go test ./internal/trap/runtime/... -cover -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.026s	coverage: 93.9% of statements

$ go test ./... -count=1
FAIL	github.com/lonegunmanb/sofa/internal/actor/run	0.553s   (TestRunActor_TrapTimerZeroSlotSuspension)
(all other packages ok)

$ go test ./internal/actor/run/ -count=1 -run TestRunActor_TrapTimerZeroSlotSuspension
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.022s

$ go test ./internal/actor/run/ -count=1   (x3)
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.175s / 0.187s / 0.248s

$ go test ./... -count=1   (rerun)
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.549s
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.038s
```

The single `internal/actor/run` failure is a load-sensitive timer-slot test in a package this
slice does not touch and does not import; it passes in isolation, on three consecutive package
runs, and on the full-suite rerun, so it is recorded as pre-existing flakiness rather than a
regression.

Scope: `internal/trap/runtime/probe_handler.go`,
`internal/trap/runtime/probe_handler_test.go` and this spec directory only. No forbidden package
edits, no new dependencies, no schema/daemon/actor changes, no Git commands.
