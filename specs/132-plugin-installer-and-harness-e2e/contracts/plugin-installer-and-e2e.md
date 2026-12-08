# Contract: Four-plugin installer + harness E2E acceptance

**Feature**: `specs/132-plugin-installer-and-harness-e2e/`
**Consumers**: `scripts/install-local-plugins.go`, `internal/worker/runner` integration tests,
`docs/hcl-contract.md`, `docs/harness-plugin-contract.md`.

## 1. Installer CLI

```
go run ./scripts/install-local-plugins.go [flags]

  -plugin-dir string        destination plugin root directory
  -host                     install for the current host OS/arch
  -os string                target OS (linux, darwin, windows); default linux
  -arch string              target arch (amd64, arm64); auto-detected when empty
  -runtime-bin string       container runtime binary for platform detection (default podman)
  -only string              comma-separated subset of copilot,agy,codex,claude (default all)
  -copilot-linux-bin string pre-downloaded Linux copilot binary
  -copilot-src string       Go package or local stub path for bin/copilot
  -codex-linux-bin string   pre-downloaded codex binary (overrides the pinned release)
  -codex-src string         Go package or local stub directory for bin/codex
  -skip-agy-sdk             pass --skip-sdk to the agy bundler (unchanged)
  -skip-claude-sdk          pass --skip-sdk to the claude bundler
  -cache-dir string         cache directory for bundler artefacts (default .sofa/cache)
  -print-target             print the resolved <os>/<arch> target and exit
```

Guarantees:

| Rule | Behaviour |
| --- | --- |
| `-only` empty | installs `copilot`, `agy`, `codex`, `claude` |
| `-only a,b` | installs exactly the named plugins; whitespace trimmed; duplicates collapsed |
| `-only nope` | usage error naming the accepted values, exit non-zero, nothing installed |
| `-codex-linux-bin` + `-codex-src` | usage error (mutually exclusive) |
| `-host` | target becomes `<runtime.GOOS>/<runtime.GOARCH>` and host launchers are written |
| repeated run | `atomicReplaceDir` swaps the staged tree, so no stale files survive |

## 2. Bundle layout contract

| Plugin | Entrypoint | Auxiliary requirement |
| --- | --- | --- |
| `codex` | `sofa-harness-codex[.exe]` | `bin/codex[.exe]` regular file, mode `0755`, never a symlink |
| `claude` | `sofa-harness-claude` (`0755`) / `sofa-harness-claude.cmd` | tree contains no symlinks; bundled CPython + `_bundled/claude` require `glibc >= 2.28` |

## 3. Credential matrix (host side)

| `sandbox.runtime` | `model_provider` | Credential source | Result |
| --- | --- | --- | --- |
| `container` | set (`openai` / `anthropic`) | provider API key / bearer | allowed |
| `container` | `null` | none | `401 AUTHENTICATION`, even with `options._test_runtime_mode = "host"` |
| `host` | `null` | host login (`~/.codex`, `~/.claude`) | allowed, host config stays byte-identical |
| any | `null` in a layout that forbids host login | none | `401` |

## 4. Codex protocol contract used by the E2E

| Step | Frame | Assertion |
| --- | --- | --- |
| handshake | `SOFA_HARNESS_PLUGIN=sofa-harness-v1` + `PLUGIN_*` env intact at `Serve` | plugin must not scrub its own env |
| open | `initialize` → `thread/start` or `thread/resume` | empty `session_id` mints `sess-codex-<16 hex>` |
| turn | `turn/start` → `item/agentMessage/delta`* → `turn/completed` | deltas streamed, `sofa_complete_work` honoured |
| tools | MCP stdio bridge namespaces `sofa` + an independent `ext` | both advertise and execute |
| wire api | `wire_api = "completions"` | `OpenSession` fails `400` |
| exit | child dies | error text carries the drained stderr tail |

## 5. Claude proxy contract used by the E2E

| Header / field | Expected |
| --- | --- |
| `x-api-key` | exact provider API key when auth is api_key |
| `Authorization` | `Bearer <provider token>` when auth is bearer |
| provider `headers` | forwarded verbatim (`X-Stub-Tenant: sofa-int` observed) |
| loopback placeholder | `sofa-loopback` / `******` must never appear upstream |
| deferred schema | host tools callable only after `ToolSearch select:mcp__sofa__<name>` |

## 6. Acceptance command error matrix

| Situation | Expected outcome |
| --- | --- |
| podman missing or `podman info` failing | container cases `t.Skip`, selector still exits `0` |
| layout is a sandbox container (`/.sofa/harness` present) | host-login cases `t.Skip` |
| `uv` missing | bundle-toolchain cases `t.Skip` with the searched locations |
| package index unreachable (`network timeout`, `failed to download`, DNS) | the Claude bundle case `t.Skip`s naming `HTTPS_PROXY` / `UV_INDEX_URL`; every other bundler error stays `t.Fatal` |
| assertion failure inside a running case | `t.Fatal`, selector exits non-zero |
| any live API key present in the environment | never read by these tests; all endpoints are local stubs |

## 7. Invariants

- No file under `proto/` or `internal/actor/**` is modified.
- Host-login credential reuse is reachable only when `sandbox.runtime = "host"`; there is no option,
  flag or environment variable that flips it from the client side.
- Tests never read, log or persist a real credential; committed tests are offline and deterministic.
