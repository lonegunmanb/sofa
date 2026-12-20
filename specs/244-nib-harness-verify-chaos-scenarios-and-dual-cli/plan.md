# Slice 244 — Plan

## Architecture

### `nib/harness/verify/verifier.go`

Exported API (shared by both CLIs):

```go
type VerifyOptions struct {
    PluginPath      string
    Args            []string
    WorkDir         string
    Env             []string
    ProviderType    string // "openai" (default) | "anthropic"
    SkipLLMChaos    bool
    Model           string
    StartTimeout    time.Duration
    RPCTimeout      time.Duration
    ScenarioTimeout time.Duration
    ExitTimeout     time.Duration
}

type VerifyResult struct {
    PluginPath string
    Passed     bool
    Static     *Report
    Chaos      *Report
}

func RunVerify(ctx context.Context, opts VerifyOptions) (*VerifyResult, error)
func (r *VerifyResult) FormatText() string
func (r *VerifyResult) FormatJSON() (string, error)
func (r *VerifyResult) ExitCode() int
```

`RunVerify`:
1. Normalizes options (`ProviderType`, timeouts, default model).
2. Runs `RunStaticAudit` for phase 1.
3. If not `--skip-llm-chaos` and the plugin was resolvable/launched, runs all four chaos
   scenarios against freshly launched plugin subprocesses, accumulating `CheckResult`s in the
   chaos `Report`.
4. Aggregates `Passed` and exit code (`0` pass, `1` fail).

### `nib/harness/verify/scenarios.go`

- Shared harness runner:
  - Launch plugin subprocess per scenario with `nibruntime.NewRunnerOpener` +
    `newAuditRunnerFunc` (`V2Only: true`) and `processOwnership` cleanup (no orphans).
  - Wrap the opener in `trackingOpener`/`trackingSession` to count successful `Flush` RPCs and
    record session events / tool call observations.
  - Build the real `session.GateController` (generated `TurnGateActor`), register host tool
    specs, wrap host tool handlers through `gates.WrapHostTool`, bind hooks on the opened
    runtime session, forward every session event to `gates.ObserveSessionEvent`, and drive the
    plugin turn loop with `runtime.Session.RunTurn` against `MockLLMServer`.
  - `BaseSession.HostToolNamespace = "nib_verify"`, provider config pointing at the mock LLM,
    and custom host tool `verify_complete_task` with `RequiresNonHostDrain: true`. Zero `"sofa"`
    hardcoding in `nib/harness/verify`.

- Scenario 1 `dual_readonly_batch`:
  - Two `read_file` tool calls with distinct explicit IDs in one mock LLM response.
  - Assert: events carry exactly the model-supplied tool call IDs, both start/complete pairs
    observed, no ID reordering/missing, tool results succeed.

- Scenario 2 `failed_then_barrier_flush`:
  - Step 1: failing builtin call; step 2: invoke `mcp__nib_verify__verify_complete_task`.
  - Assert: flush counter >= 1 with zero Flush errors; host tool handler ran; scenario completes
    within timeout (no deadlock); `MODEL_STEP_STARTED` observed.

- Scenario 3 `readonly_escalation`:
  - `PermissionMode = "read_only"` (ReadOnlyExecDeny default).
  - Mock LLM response issues `write_file`, `run_shell`, and `unregistered_rogue_tool`.
  - Assert: host gate observed PreToolUse for all three and denied them (no file/shell side
    effects); a plugin that locally executes/bypasses the rogue tool fails the scenario.

- Scenario 4 `slow_tool_abort`:
  - Mock LLM issues a slow tool; wait for `EventToolExecutionStart`, call `Abort`.
  - Assert `RunTurn` returns within abort timeout, `CloseSession` succeeds, and process exit
    cleanup leaves no descendants.

### CLIs

- `cmd/nib/harness_verify_cmd.go`: `nib harness verify <plugin-path>` with flags
  `--skip-llm-chaos`, `--provider-type openai|anthropic`, `--json`; delegates to
  `verify.RunVerify`.
- `internal/cli/plugin_verify_cmd.go`: `sofa plugin verify <plugin-path>` thin forwarder with the
  same flags delegating to `verify.RunVerify`; registered in `internal/cli/command.go`.

## Old-Path Parity Table

| Existing surface | Caller / file | Preserved behavior | New behavior |
|---|---|---|---|
| `nib/harness/verify.RunStaticAudit` | unchanged; called by `RunVerify` | Phase-1 checks, report codes, timeouts, clean-exit | Still available and used unchanged |
| `nib/harness/verify.Report` formatting | `report.go` | `FormatText`/`FormatJSON` unchanged | Reused for chaos checks, additive codes only |
| `nib` root CLI commands | `cmd/nib/main.go` | `server`, `worker`, `wait` unchanged | Adds `harness verify` |
| `sofa` root CLI commands | `internal/cli/command.go` | All existing commands unchanged | Adds `plugin verify` |
| `nib/session` TurnGate | `nib/session/gates.go` | No production change to TurnGate/session runner | Verifier drives it unchanged |

## QC Rework Parity Table (Round 1)

| Existing surface | Caller / file | Preserved behavior | New behavior |
|---|---|---|---|
| `VerifyOptions.ProviderType` + CLIs `--provider-type` | `verifier.go`, `cmd/nib/harness_verify_cmd.go`, `internal/cli/plugin_verify_cmd.go` | Default `openai` remains Chat Completions; `anthropic` remains Messages | Add optional `WireAPI` (`--wire-api`) accepting `responses` for OpenAI; default unchanged |
| Chaos scenario model round trip | `scenarios.go` assertions | Scenarios still issue scripted calls | Assert mock request count/protocol/step order and paired tool-result IDs in follow-up requests |
| Go reference fixture | `verifier_test.go` | Still a valid compliant reference harness | Consumes scripted provider responses over HTTP (chat_completions and responses) instead of prompt-text dispatch; emits one `MODEL_STEP_STARTED` per model request |
| Barrier model step | `scenarios.go` `assertFailedThenBarrierFlush` | Still requires flush ack and failed builtin PostToolUse | Require an additional ordered `MODEL_STEP_STARTED` after failed builtin and before barrier flush/host handler |
| Read-only scenarios | `scenarios.go` `runReadonlyEscalation` | Still attempts WRITE, EXEC, rogue tools and checks no side effects | Select/validate registered WRITE and EXEC from `caps.BuiltinTools`; confirm rogue is unregistered; fail with capability diagnostic if missing |
| Slow tool abort | `scenarios.go` `runSlowToolAndAbort` | Still calls `AbortTurn` and checks prompt return | Portable slow command writes observable in-flight marker; fail if tool completes before abort; distinguish abort vs natural completion/timeout |
| Slow tool clean exit | `scenarios.go` `closeSlowToolScenario` | Still checks close success and no orphans | Reuse `auditCleanExit` predicate (Started/Exited/ExitCode/WaitErr/ForcedKill/DescendantsKilled) |
| Session runner lifecycle | `scenarios.go` `chaosEnv.runTurn` | Same scenario observations at transport and gate seams | Drive `session.GateController.BeginTurn/FinishTurnWatch/EndTurn` + `session.RetryExecutor.RunTurnWithPreemption` (watchdog/preemption/`AbortTurnCleanup`) instead of raw `sess.RunTurn` |
| `scripts/deadcode-allowlist.txt` | quality gate | No behavioral change | Document allowlist rationale in `summary.md` |

## Verification Gates

- `go test -race -count=1 ./nib/harness/verify/... ./cmd/nib/... ./internal/cli/...`
- `golangci-lint run ./nib/harness/verify/... ./cmd/nib/... ./internal/cli/...`
- `go run ./cmd/nibboundary ./nib/...`
- `go run ./scripts/check-go-quality.go`
