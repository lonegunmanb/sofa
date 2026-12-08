# Plan: Slice 132 — Case-insensitive read-only gate, four-plugin installer, container/host E2E

**Feature**: `specs/132-plugin-installer-and-harness-e2e/`
**Blueprint**: `docs/stage9/132-plugin-installer-and-harness-e2e.md`

## 1. Constitution check

| Principle | How this slice complies |
| --- | --- |
| Golden capabilities are never re-implemented | No HCL decoding, DAG, variable or meta-attribute logic is touched; the slice only adds plugin installation and tests. |
| No spec, no code | This directory is the spec/plan/tasks set for every source change in the slice. |
| Actor control plane is frozen | Zero edits under `internal/actor/**`; the only main-repo production edit is `internal/session/gates.go`. |
| Harness proto is frozen | Zero edits under `proto/`; both plugins speak the existing 7-RPC `harness.proto`. |
| Runtime safety invariants | Credential reuse is gated by `sandbox.runtime = "host"`; container sessions fail closed with `401`; a forged `options._test_runtime_mode` cannot flip the mode. |
| TDD, tests are never optional | Every fix below has a RED test recorded in `tasks.md` before its implementation. |
| Tier 1 stays hermetic | Installer logic is pure (`scripts/plugininstall`); plugin suites run fully offline; the only endpoints in Tier 1 are `httptest` stubs. |
| Per-slice atomic commit | The host captures the workspace; no git command is run by the agent. |

## 2. Files touched

| Operation | Path | Responsibility |
| --- | --- | --- |
| Modify | `internal/session/gates.go` | Case-insensitive `isReadOnlyBuiltInTool`. |
| Modify | `internal/session/gates_test.go` | Gate 1 allow/deny matrix for upper-case built-ins. |
| Modify | `scripts/install-local-plugins.go` | Four-plugin selection, `-codex-linux-bin`/`-codex-src`/`-skip-claude-sdk`, `buildAndInstallCodex`/`buildAndInstallClaude`. |
| Create | `scripts/plugininstall/install.go` | Pure selection/staging/validation helpers. |
| Create | `scripts/plugininstall/install_test.go` | 17 offline unit tests. |
| Create | `plugins/sofa-harness-codex/**` | Self-contained Go `codex app-server` plugin (slice 130). |
| Create | `plugins/sofa-harness-claude/**` | Self-contained Python + bundled CPython/`claude` plugin (slice 131). |
| Create | `internal/worker/runner/codex_plugin_integration_test.go` | Tier 2 codex acceptance. |
| Create | `internal/worker/runner/claude_plugin_integration_test.go` | Tier 2 claude acceptance. |
| Modify | `docs/hcl-contract.md` | `harness "codex"`/`"claude"`, glibc, OAuth race warning. |
| Modify | `docs/harness-plugin-contract.md` | §6 mapping and §7 incubation tree. |
| Modify | `scripts/check-go-quality.go` | `go test ./... -count=1 -p 1` so actor latency-budget tests are not starved by parallel packages. |

## 3. Data flow

```
sofa run (host)
  └── WorkerRunner.Run(NodeExecutionRequest)
        ├── sandbox engine  (HostEngine | container)
        ├── installer.Prepare(pluginDir)  →  .sofa/plugins/<name>/<os>_<arch>/bin/<entry>
        └── HostSubprocessOpener / container exec
              └── go-plugin handshake (SOFA_HARNESS_PLUGIN cookie)
                    ├── OpenSession(session_config, credentials)
                    │     ├── codex : spawn `codex app-server`, JSON-RPC, MCP stdio bridge
                    │     └── claude: loopback proxy → bundled CPython + claude_agent_sdk
                    └── RunTurn(stream)
                          ├── PreToolUse gate (checkpoint/round/read-only)
                          ├── host tool call (sofa_checkpoint / complete_work / qc_submit_verdict)
                          └── PostToolUse accounting
```

## 4. Decisions

- **D1 — Gate normalisation stays a lookup table change.** Lowercasing only the comparison keeps
  HCL quota keys and UI events on the original spelling (FR-002).
- **D2 — Installer logic is extracted, not mocked.** `scripts/plugininstall` holds pure functions
  (`ResolveSelection`, `StageDir`, `CodexBundleArgs`, `ClaudeBundleArgs`, `ResolveCodexSrc`,
  `VerifyRegularEntrypoint`, `VerifyTreeHasNoSymlinks`); the `main` file keeps only process,
  filesystem and bundler wiring. This makes the acceptance command's Tier 1 tests hermetic.
- **D3 — `-codex-src` accepts a directory or a package pattern.** Tests need a deterministic fake
  app-server; operators need the real pinned release. Directory-first resolution avoids invoking
  `go list` in the test path while keeping `go list -f {{.Dir}}` for package patterns.
- **D4 — Container image is pinned per plugin.** `golang:1.27` (glibc) for `claude` because bundled
  CPython is `*-gnu` and `_bundled/claude` is `manylinux_2_28`; `alpine` is rejected by assertion,
  not convention.
- **D5 — Tier 2 cases skip, never soften.** Missing podman or a `/ .sofa/harness` sandbox container
  produces a named `t.Skip`; assertions inside a running case stay fatal.
- **D6 — The Claude E2E drives the real SDK pipeline.** A deterministic `httptest` SSE endpoint
  replaces only the model; the loopback proxy, credential injection, MCP bridge and CLI tool
  execution are all real.
- **D7 — MCP tool schemas are forwarded verbatim.** The SDK accepts a raw JSON Schema dict; that is
  the only form that preserves `required`, `enum`, item schemas and `additionalProperties`.
- **D8 — Stderr drain is ordered before exit reporting.** `cmd.Wait()` also reaps the stderr copy, so
  the reader waits for that before composing `ErrClosed`.
- **D9 — Quality gate runs packages serially.** `internal/actor/merge` asserts a `<15ms` intake
  budget; parallel package execution starves the goroutine and the actor is frozen by the slice
  guardrails, so the gate runs `-p 1`.

## 5. Test strategy

| Tier | Command | Scope |
| --- | --- | --- |
| 1 | `go test ./... -count=1` (via the quality script) | Gate normalisation, installer pure logic, all existing packages. |
| 1 | `cd plugins/sofa-harness-codex && go test ./... -count=1` | app-server client, bridge, server config/auth (fake `codex`, no network). |
| 1 | `cd plugins/sofa-harness-claude && uv run pytest` | auth matrix, proxy headers, schema forwarding, scrubber, packaging. |
| 2 | `go test -tags=integration ./internal/worker/runner -run "Test(Codex|Claude)Plugin" -count=1 -v` | installed bundles on `HostEngine` and in `golang:1.27`. |
| Manual | out-of-repo `/tmp` smoke | one real `OpenSession` + `RunTurn` per installed bundle against the live endpoint. |

## 6. Complexity tracking

No violations. The slice adds no new subsystem: it fixes one gate predicate, extends an existing
installer, and adds two integration test files plus the two plugin modules that slices 130/131
specify.
