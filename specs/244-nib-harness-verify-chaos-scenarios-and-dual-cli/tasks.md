# Slice 244 — Tasks

- [x] T001 Add failing verifier tests in `nib/harness/verify/verifier_test.go` covering compliant Go plugin pass, bad plugin detection (rogue local allow / swallowed flush), TS echo-harness skip-if-no-Node acceptance, CLI flag parsing/report formatting, and adversarial negative/idempotency/compat cases.
- [x] T002 Implement `nib/harness/verify/scenarios.go` with the four chaos scenarios driving real `nib/session` TurnGate + runtime session against a real v2 plugin subprocess and `MockLLMServer`.
- [x] T003 Implement `nib/harness/verify/verifier.go` orchestrating static audit + chaos scenarios, formatting text/JSON, and exit codes.
- [x] T004 Register `nib harness verify` flags/subcommand in `cmd/nib`.
- [x] T005 Register `sofa plugin verify` thin forwarder in `internal/cli/plugin_verify_cmd.go` and `internal/cli/command.go`.
- [x] T006 Run targeted tests with `-race`, `golangci-lint`, `nibboundary`, and `scripts/check-go-quality.go`; fix all failures; tick all tasks and write `/.sofa/artifacts/summary.md`.

## QC Round 1 Rework (accepted blockers)

- [x] QC-001 `CHAOS_MODEL_ROUNDTRIP_NOT_VERIFIED`: `assertMockRoundTrip` now asserts scripted request count, protocol, step consumption, and tool-result ID pairing in all four scenarios; the Go reference fixture now consumes mock HTTP/SSE responses (`chat_completions`, `responses`, `messages`) and `bad_skip_model` proves prompt-only dispatch fails (`scripted mock model requests = 0`).
- [x] QC-002 `BARRIER_ACCEPTS_ONLY_INITIAL_MODEL_STEP`: `followUpModelStepFailures` requires a distinct root `MODEL_STEP_STARTED` ordered after the failed builtin and before the host barrier flush/handler; `bad_missing_followup_model_step` fails with `chaos_model_step`.
- [x] QC-003 `READONLY_CASES_DO_NOT_REQUIRE_MANIFEST_CATEGORIES`: readonly scenario selects/validates registered WRITE and EXEC tools from `caps.BuiltinTools`, confirms rogue name is unregistered, and fails with `chaos_capability_missing` plus capability diagnostic when a category is absent (`missing_exec`, `renamed_tools` tests).
- [x] QC-004 `ABORT_ACCEPTS_ALREADY_COMPLETED_TOOL`: slow tool now runs portable marker-based shell work, waits for observable in-flight marker, fails if the turn/tool completes before AbortTurn, and distinguishes abort, natural completion, and scenario timeout (`bad_quick_slow_tool`).
- [x] QC-005 `SLOW_TOOL_ORPHAN_CLEANUP_MISREPORTED`: `slowToolExitFailures` reuses static audit's `cleanPluginExit` predicate (started/exited/forced kill/descendants killed/exit code/wait error); `bad_orphan_child` proves forced descendant cleanup fails `chaos_orphan_process`.
- [x] QC-006 `OPENAI_MODE_FORCES_CHAT_WIRE_API`: both CLIs expose `--wire-api`, `VerifyOptions.WireAPI` normalizes/validates `chat_completions` (default) and `responses` for OpenAI plus `messages` for Anthropic; compliant plugin tests exercise both OpenAI wire APIs against the mock.
- [x] QC-007 `CHAOS_BYPASSES_SESSION_RUNNER`: `chaosEnv.runTurn` drives the production `nib/session` lifecycle (`BeginTurn`, `RetryExecutor.RunTurnWithPreemption`, `FinishTurnWatch`, `EndTurn`) with timeline observations at transport and gate seams.
- [x] QC-008 `SUMMARY_OMITS_ALLOWLIST_HYGIENE`: summary documents the `scripts/deadcode-allowlist.txt` removal/addition rationale.
