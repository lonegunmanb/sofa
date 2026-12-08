# Tasks: Slice 132 — Plugin installer & harness E2E

**Feature**: `specs/132-plugin-installer-and-harness-e2e/`
**Blueprint**: `docs/stage9/132-plugin-installer-and-harness-e2e.md`
**TDD order**: every RED task precedes its implementation task.

Legend: `[x]` done in this workspace. The host captures the workspace; no git command was run by the
agent.

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md` (problem statement, US1–US4, FR-001..FR-020, out-of-scope with the
      `proto/` + `internal/actor/**` freeze, success criteria).
- [x] T002 Author `plan.md` (Constitution Check, exact file table, data flow, decisions D1–D7, empty
      Complexity Tracking).
- [x] T003 Author `research.md` (R1–R12: gate compatibility, installer selection, staging rename,
      credential matrix, glibc requirement, skip semantics, live smoke methodology).
- [x] T004 Author `data-model.md` (installer selection, bundle layout, credential matrix, E2E case
      model, skip reasons).
- [x] T005 Author `contracts/plugin-installer-and-e2e.md` (installer CLI, bundle layout, credential
      matrix, codex/claude protocol contracts, acceptance error matrix, invariants).
- [x] T006 Author `quickstart.md`.
- [x] T007 Author `tasks.md` (this file).

## Phase 2 — RED: case-insensitive read-only gate

- [x] T008 Add `TestGate1_ReadOnlyBuiltInToolsAreCaseInsensitive` to
      `internal/session/gates_test.go`: `Read` / `READ` / `view_image` / `View_Image` are read-only,
      `write` / `Write` / `shell` / `Bash` are not, and the mixed-case `sofa_*` protocol tools stay
      classified by their canonical name.
- [x] T009 Run the focused RED command and record the failure evidence.

RED evidence (T009):

```
$ go test ./internal/session -count=1 -run TestGate1_ReadOnlyBuiltInToolsAreCaseInsensitive
--- FAIL: TestGate1_ReadOnlyBuiltInToolsAreCaseInsensitive
    gates_test.go:590: "Read" must be classified read-only
    gates_test.go:593: "View_Image" must be classified read-only
FAIL
```

## Phase 3 — GREEN: gate implementation

- [x] T010 Rewrite `isReadOnlyBuiltInTool` in `internal/session/gates.go` to compare
      `strings.ToLower(strings.TrimSpace(name))` against a lower-case set, keeping the existing
      `sofa_*` protocol-tool exclusion so `sofa_complete_work` is never treated as read-only.
- [x] T011 Re-run the focused test plus the whole `internal/session` package: green.

## Phase 4 — RED: four-plugin installer

- [x] T012 Add the pure-logic RED tests to `scripts/plugininstall/install_test.go` (17 cases):
      `TestNamesFlagSplitsAndTrimsCommaSeparatedValues`,
      `TestResolveSelectionDefaultsToAllFourPlugins`, `TestResolveSelectionAcceptsEveryKnownPlugin`,
      `TestResolveSelectionRejectsUnknownPlugin`, `TestCodexBundleArgsForwardSourceAndTai`,
      `TestCodexBundleArgsForwardPrebuiltBinaryAndOmitSource`,
      `TestCodexBundleArgsFallBackToPinnedRelease`, `TestClaudeBundleArgsForwardSkipSDK`,
      `TestStageDirUsesOSArchRename`, `TestEntryNamesMatchPlatformConventions`,
      `TestResolveCodexSrcAcceptsADirectory`, `TestResolveCodexSrcResolvesGoPackagePatterns`,
      `TestResolveCodexSrcRejectsEmpty`, `TestVerifyRegularEntrypointAcceptsA0755Launcher`,
      `TestVerifyRegularEntrypointRejectsSymlinksAndNonExecutables`,
      `TestVerifyTreeHasNoSymlinksRejectsLinkButAcceptsIsolatedTree`,
      `TestResolveCodexSrcResolvesGoPackagePatternsInARealModule`.
- [x] T013 Run the focused RED command and record the failure evidence.

RED evidence (T013):

```
$ go test ./scripts/plugininstall/ -count=1
# github.com/lonegunmanb/sofa/scripts/plugininstall
./install_test.go:12:9: undefined: Names
./install_test.go:28:9: undefined: ResolveSelection
./install_test.go:72:9: undefined: CodexBundleArgs
./install_test.go:123:9: undefined: StageDir
FAIL	github.com/lonegunmanb/sofa/scripts/plugininstall [build failed]
```

## Phase 5 — GREEN: installer implementation

- [x] T014 Create `scripts/plugininstall/install.go` with `Names`, `ResolveSelection`, `StageDir`,
      `EntryNames`, `ResolveCodexSrc`, `CodexBundleArgs`, `ClaudeBundleArgs`,
      `VerifyRegularEntrypoint`, `VerifyTreeHasNoSymlinks` — pure functions, no `os/exec` in the
      decision path.
- [x] T015 Rewrite `scripts/install-local-plugins.go` for the four plugins: `-only`, `-host`,
      `-os`/`-arch`/`-print-target`, `-codex-linux-bin`/`-codex-src` mutual exclusion,
      `-skip-agy-sdk` preserved verbatim, new `-skip-claude-sdk`, `atomicReplaceDir` staging.
- [x] T016 Add `TestInstallHostOnlyClaudeSkipsSDKAndRenamesStage` — an offline test that drives the
      real `-host -only claude -skip-claude-sdk` branch against a stub bundler and asserts
      `--skip-sdk` forwarding, the `<os>_<arch>` staging rename, `0755` launcher discovery and a
      symlink-free tree.
- [x] T017 Re-run `go test ./scripts/plugininstall/ -count=1` and `go build -o /dev/null
      scripts/install-local-plugins.go`: green.

## Phase 6 — RED: codex Tier 2 E2E

- [x] T018 Add `internal/worker/runner/codex_plugin_integration_test.go` (5 cases) with shared
      helpers `repoRoot`, `requireContainerRuntime`, `requireHostLayout`, `installCodexBundle`,
      `codexHarnessConfig`, `baseSandboxRef` / `baseHarnessRef` / `baseProviderRef`:
      `TestCodexPluginHostBundleWorkGatekeeperQC`,
      `TestCodexPluginContainerBundleWorkGatekeeperQC`,
      `TestCodexPluginRejectsCompletionWireAPIFailsOpenSession`,
      `TestCodexPluginContainerSandboxRejectsCredentiallessSession`,
      `TestCodexPluginHostLoginKeepsCodexHomeByteIdentical`.
- [x] T019 Run the focused RED command and record the failure evidence.

RED evidence (T019):

```
$ go test -tags=integration ./internal/worker/runner -run TestCodexPlugin -count=1
--- FAIL: TestCodexPluginHostBundleWorkGatekeeperQC
    Error: OpenSession: Unrecognized remote plugin message:
FAIL
```

## Phase 7 — GREEN: codex plugin defects

- [x] T020 Fix `cmd/sofa-harness-codex/main.go`: stop scrubbing the plugin env before `Serve`; the
      go-plugin handshake requires `SOFA_HARNESS_PLUGIN` and `PLUGIN_*` to survive.
- [x] T021 Fix `internal/plugin/server.go` `OpenSession` to mint `sess-codex-<16 hex>` when the host
      sends an empty `session_id`, returning it so the follow-up `RunTurn` resumes the same thread.
- [x] T022 Add `TestCallDrainsStderrTailBeforeReportingChildExit` + the fake `test/bigstderr` case
      (flush + close stdout, then 512 stderr lines) to
      `plugins/sofa-harness-codex/internal/appserver/client_test.go`; fix `client.go` with a
      `processDone` channel closed after `cmd.Wait()` so the reader drains stderr (5s bound) before
      composing `ErrClosed`.
- [x] T023 Re-run the codex cases plus `(cd plugins/sofa-harness-codex && go test ./... -count=1)` and
      `-race` on `internal/appserver`: green.

## Phase 8 — RED: claude Tier 2 E2E

- [x] T024 Add `internal/worker/runner/claude_plugin_integration_test.go` (3 cases) with the SSE
      stub and scripted-conversation helpers:
      `TestClaudePluginBundleLayoutAndCredentialGate`,
      `TestClaudePluginHostBundleWorkGatekeeperQC`,
      `TestClaudePluginContainerBundleWorkGatekeeperQC`.
- [x] T025 Run the focused RED command and record the failure evidence.

RED evidence (T025):

```
$ go test -tags=integration ./internal/worker/runner -run TestClaudePlugin -count=1
--- FAIL: TestClaudePluginHostBundleWorkGatekeeperQC
    Error: RunTurn: max protocol attempts exhausted
FAIL
```

## Phase 9 — GREEN: claude plugin defects

- [x] T026 Stream a unique `toolu_stub_<seq>` id per response in the SSE stub; the bundled
      `claude` 2.1 CLI dedupes `tool_use` by id, so a constant id silently drops every later call.
- [x] T027 Make the scripted conversation call `sofa_checkpoint` before the artifact write (Gate 2
      locks all non-checkpoint tools after the first business tool call) and end the turn with plain
      text once a terminal call is accepted (Gate 3 rejects a second terminal call).
- [x] T028 Add the RED pytest cases
      `test_host_tool_schema_keeps_optional_fields_and_metadata` and
      `test_host_tool_schema_without_schema_stays_empty` to
      `plugins/sofa-harness-claude/tests/test_sdk_backend.py`, then make `_schema_from_spec` forward
      the host JSON Schema verbatim (defaulting to `{"type":"object","properties":{}}`) instead of
      flattening it into `{name: python_type}`, which had marked every parameter required.
- [x] T029 Re-run `(cd plugins/sofa-harness-claude && uv run --frozen pytest -q)`: 78 passed.

## Phase 10 — Tier 2 acceptance + docs

- [x] T030 Add case-insensitive read-only coverage to the Claude `can_use_tool` gate and to the
      codex hook bridge so a mixed-case built-in stays read-only in both plugins.
- [x] T031 Run `go test -tags=integration ./internal/worker/runner -run "Test(Codex|Claude)Plugin"
      -count=1 -v`: exit `0`, 5 `PASS` / 3 named `SKIP`.
- [x] T032 Document the four-plugin installer, the `golang:1.27` glibc requirement and the credential
      matrix in `docs/hcl-contract.md` and `docs/harness-plugin-contract.md`.
- [x] T033 Delete the throwaway live probes (`internal/harness/runtime/livesmoke_live_test.go`,
      `internal/harness/runtime/mcpprobe_test.go`) so no live-network test is committed.

## Phase 11 — Live smoke of the installed bundles (out of repository)

- [x] T034 Install both self-contained bundles with `scripts/install-local-plugins.go` and run one
      real `OpenSession` + `RunTurn` against the live endpoint from `/tmp`, per plugin, using the
      operator-supplied credentials read from an untracked file.
- [x] T035 Record the redacted results (masked key prefix, model, session id shape, delta count,
      final text) in `.sofa/artifacts/summary.md`; document the codex `bubblewrap` environment
      limitation with evidence.
- [x] T036 Delete every credential file and scratch artefact (`/tmp/*.env`, `/tmp/claude-stub-*.json`,
      `/tmp/*probe*.py`, `/root/sofa-live-*`) and confirm nothing sensitive is tracked.

## Phase 12 — Gates

- [x] T037 `gofmt -s -l .` clean.
- [x] T038 `go vet ./...` and `go vet -tags=integration ./internal/worker/runner` clean.
- [x] T039 `go run ./scripts/check-go-quality.go` exit `0`.
- [x] T040 Write `.sofa/artifacts/summary.md` and complete the slice.

## Phase 13 — Network-resilience hardening (QC round 2)

The acceptance selector failed on a cold `uv` cache: `uv`'s 30s default HTTP timeout aborted the
178MB `claude-agent-sdk` wheel (`Failed to download … network timeout`), and the follow-on case then
exhausted the default 10m `go test` budget.

- [x] T041 **RED** `test_bundler_uv_commands_survive_a_slow_mirror` in
      `plugins/sofa-harness-claude/tests/test_sdk_backend.py`: `_run` must pass a generous
      `UV_HTTP_TIMEOUT` / `UV_HTTP_RETRIES` env to every `uv` child, and an operator-set
      `UV_HTTP_TIMEOUT` must win. Failed with `KeyError: 'env'`.
- [x] T042 **GREEN** `_uv_env()` in `scripts/build_linux_bundle.py` (`UV_HTTP_TIMEOUT=120`,
      `UV_HTTP_RETRIES=2`), applied by `_run`; 79 plugin tests pass.
- [x] T043 **RED→GREEN** `TestPackageIndexUnreachableClassifiesOnlyNetworkFailures` plus
      `packageIndexUnreachable` / `tailLines` in `internal/worker/runner/codex_plugin_integration_test.go`:
      the Claude bundle case now emits a named skip (naming `HTTPS_PROXY` / `UV_INDEX_URL`) only for
      genuine index failures, while bundler defects stay fatal. The first run failed on
      `Try increasing UV_HTTP_TIMEOUT`, which is why `uv_http_timeout` is a marker.
- [x] T044 Document the env knobs in `docs/harness-plugin-contract.md`, `contracts/` §6 and
      `quickstart.md`, then re-run every gate.

Post-fix evidence:

```
--- PASS: TestClaudePluginBundleLayoutAndCredentialGate (15.08s)
--- PASS: TestClaudePluginHostBundleWorkGatekeeperQC (16.37s)
--- SKIP: TestClaudePluginContainerBundleWorkGatekeeperQC (0.00s)
--- PASS: TestCodexPluginHostBundleWorkGatekeeperQC (16.91s)
--- SKIP: TestCodexPluginContainerBundleWorkGatekeeperQC (0.00s)
--- PASS: TestCodexPluginRejectsCompletionWireAPIFailsOpenSession (18.87s)
--- PASS: TestCodexPluginContainerSandboxRejectsCredentiallessSession (15.88s)
--- SKIP: TestCodexPluginHostLoginKeepsCodexHomeByteIdentical (0.00s)
ok  github.com/lonegunmanb/sofa/internal/worker/runner  83.127s
```
