# Tasks — Slice 049c `action "tool"` runtime handler

TDD order: every test task precedes the implementation task it drives. Tier 1 tests are
in-memory (no podman, no `go build`); Tier 2 is `//go:build integration`.

## Phase 1 — Spec-first artifacts

- [x] T000 Author `spec.md`, `research.md`, `data-model.md`, `plan.md`, `quickstart.md`,
      `contracts/tool-action.md`, `contracts/tool-binding.md`, `tasks.md`.
- [x] T000b Record the binding-resolver and `ContainerRunner` decisions (sealed `Request`,
      no one-shot primitive on `sandboxruntime.Engine`) in `plan.md` §3.1–§3.2.

## Phase 2 — Red (tests before implementation)

- [x] T001 RED `TestToolActionBindingErrors` — unregistered tool, unregistered sandbox, empty tool
      id, missing binding resolver all return `Permanent` errors with the exact §3.1 strings.
- [x] T002 RED `TestToolActionConfigValidation` — non-object config and unknown members are
      `Permanent` and never reach the container runner / host engine.
- [x] T003 RED `TestToolActionEmptyConfigMarshalsEmptyObject` — `config {}` sends `{}` verbatim.
- [x] T004 RED `TestToolActionHostEnvIsolation` — child env is exactly `Request.EnvVars`; ambient
      `SOFA_TEST_HOST_SECRET`, `GITHUB_TOKEN`, `SOFA_API_TOKEN` never appear.
- [x] T005 RED `TestToolActionContainerEnvIsolation` — `ContainerRunRequest.Env` equals
      `Request.EnvVars` only; `A=B` key rejected before `RunOnce`.
- [x] T006 RED `TestToolActionHostGuards` — `AllowHost=false`, nil `HostEngine`, external tool
      without `BundleDir` produce the documented permanent errors; host dispatch uses `WorkDir`.
- [x] T007 RED `TestToolActionHostGoToolStaging` — compiled binary staged `0o755` under the
      per-attempt tools dir and passed to the host engine.
- [x] T008 RED `TestToolActionContainerGoTool` — compiler targets `linux`/`GOARCH`, `Command[0]` is
      `/.sofa/tools/<id>`, `WorkingDir == "/workspace"`, staged mounts, `Stdin` is canonical input
      JSON, one `RunOnce` per attempt.
- [x] T009 RED `TestToolActionContainerExternalTool` — program is the relocated
      `/.sofa/bundle/...` path; working dir derives from the tool `working_dir`.
- [x] T010 RED `TestToolActionContainerGuards` — `container_nesting` and nil `Container` rejected
      before the runner is invoked.
- [x] T011 RED `TestToolActionModelRejectionIsPermanent` — `accepted:false` + issues is permanent
      and costs exactly one attempt through the real `Executor`.
- [x] T012 RED `TestToolActionTransportFailureRetries` — transport failure is retryable; two
      attempts, two `RunOnce` calls, one container per attempt.
- [x] T013 RED `TestToolActionPostconditionViolation` — failed `postcondition` is permanent and the
      message names the declared `error_message`.
- [x] T014 RED `TestToolActionTypedOutput` — `Result.Output` type/value equal the spec
      `output_type`; a mismatched `ValidatedOutput` is permanent.
- [x] T015 RED `TestToolActionNeverLeaksEnvValues` — no handler error string contains an env value.

## Phase 3 — Green

- [x] T016 GREEN `internal/action/runtime/tool_handler.go` — `ToolHandlerOptions`,
      `ToolActionBinding`, `NewToolHandler`, `ToolCompiler`/`toolActionCompiler`,
      `ContainerRunner`/`ContainerRunRequest`/`ContainerRunResult`, host + container adapters,
      env validation/redaction, config marshalling, result mapping, `Type()`.
- [x] T017 REFACTOR — extract shared `toolActionPrepare` staging path, keep `gofmt`/`go vet` clean,
      no package-level identifier without the `toolAction`/`ToolAction` prefix.

## Phase 4 — Tier 2 integration

- [x] T018 `action_integration_test.go` (`//go:build integration`) — real `toolruntime.Compiler` +
      real `sandboxruntime.HostEngine` host run, real Podman one-shot container run, no leftover
      container, `t.Skip` when `go`/`podman`/image unavailable.

## Phase 5 — Gates

- [x] T019 `gofmt -l .` clean.
- [x] T020 `go vet ./...` clean.
- [x] T021 `go test ./... -count=1` green.
- [x] T022 `go test ./internal/action/runtime/ -run 'TestActionExecutor|TestGitPush' -count=1`
      green (no 049a regression).
- [x] T023 `go test -tags integration ./internal/action/runtime/... -count=1` recorded (skips noted)
      in `plan.md` §5.2.
- [x] T024 Write `/.sofa/artifacts/summary.md`.
