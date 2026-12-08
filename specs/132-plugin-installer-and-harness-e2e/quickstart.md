# Quickstart: Slice 132

**Feature**: `specs/132-plugin-installer-and-harness-e2e/`

## 1. Install the plugins locally

```bash
# all four, for this host
go run ./scripts/install-local-plugins.go -host

# just the two new ones, into a scratch directory
go run ./scripts/install-local-plugins.go -only codex,claude -plugin-dir /tmp/plug

# container bundle with a deterministic fake app-server (no network)
go run ./scripts/install-local-plugins.go -only codex \
  -codex-src plugins/sofa-harness-codex/scripts/testdata/fakecodex -plugin-dir /tmp/plug

# print the resolved target without building anything
go run ./scripts/install-local-plugins.go -print-target -host
```

Resulting layout: `/tmp/plug/sofa-harness-codex/linux_amd64/bin/codex` plus the plugin entrypoint,
and `/tmp/plug/sofa-harness-claude/linux_amd64/sofa-harness-claude`.

## 2. Run the offline suites

```bash
# main repository
gofmt -s -l .
go vet ./...
go run ./scripts/check-go-quality.go

# codex plugin (separate module)
(cd plugins/sofa-harness-codex && go test ./... -count=1)

# claude plugin (Python)
(cd plugins/sofa-harness-claude && uv run --frozen pytest -q)
```

## 3. Run the Tier 2 acceptance

```bash
go vet -tags=integration ./internal/worker/runner
go test -tags=integration ./internal/worker/runner -run "Test(Codex|Claude)Plugin" -count=1 -v
```

Expected on a developer box without a container runtime:

```
--- PASS: TestClaudePluginBundleLayoutAndCredentialGate
--- PASS: TestClaudePluginHostBundleWorkGatekeeperQC
--- SKIP: TestClaudePluginContainerBundleWorkGatekeeperQC   (no container runtime)
--- PASS: TestCodexPluginHostBundleWorkGatekeeperQC
--- SKIP: TestCodexPluginContainerBundleWorkGatekeeperQC    (no container runtime)
--- PASS: TestCodexPluginRejectsCompletionWireAPIFailsOpenSession
--- PASS: TestCodexPluginContainerSandboxRejectsCredentiallessSession
--- SKIP: TestCodexPluginHostLoginKeepsCodexHomeByteIdentical
ok  github.com/lonegunmanb/sofa/internal/worker/runner
```

On a full workstation with podman (or docker) and a host layout, the container and host-login cases
run instead of skipping.

Environment overrides:

| Variable | Purpose |
| --- | --- |
| `SOFA_TEST_UV` / `UV` | explicit `uv` path for the Claude bundler |
| `UV_INDEX_URL` | Python index for the Claude bundle; set a reachable mirror when pypi.org is throttled |
| `HTTPS_PROXY` / `HTTP_PROXY` | forwarded by `uv`; keep `NO_PROXY=127.0.0.1,localhost` so the loopback auth proxy and gRPC tests stay direct |
| `UV_HTTP_TIMEOUT` / `UV_HTTP_RETRIES` | override the bundler defaults (`120`s / `2`) when the index is slow |
| `SOFA_TEST_CODEX` | explicit `codex` binary for the codex bundle |
| `SOFA_FAKE_WRITE` | files the fake codex app-server materialises (`rel=content;…`) |
| `SOFA_FAKE_TURN` | fake codex turn mode (`stream`, `mcp`, `error`, `slow`, `server-request`, `interrupt`, `write`) |

## 4. Manual live smoke (never committed)

Live-endpoint verification is out of the repository on purpose:

```bash
# 1. read the credential from an untracked file, never from the repo
set -a; . /tmp/anthropic.env; set +a

# 2. open the *installed* bundle, run one turn, print the final text
#    (a throwaway /tmp Go program driving HostSubprocessOpener + RunTurn)

# 3. delete the credential file when done
rm -f /tmp/anthropic.env /tmp/codex.env
```

Record only redacted results (masked key prefix, model, session id shape, streamed delta count,
final text) in `.sofa/artifacts/summary.md`.

## 5. Troubleshooting

| Symptom | Cause | Fix |
| --- | --- | --- |
| `Unrecognized remote plugin message` | the plugin scrubbed `SOFA_HARNESS_PLUGIN` before `Serve` | keep the handshake env intact until after `Serve` |
| `401 AUTHENTICATION` in `runtime = "host"` | no host login present, or the layout forbids it | log in first, or bind a `model_provider` |
| codex `missing bubblewrap` | the Linux sandbox needs `bubblewrap` | install it, or use `runtime = "host"` |
| `Input validation error: 'decisions' is a required property` | MCP schema flattened by an old plugin build | rebuild with the verbatim schema forwarding |
| claude bundle fails to exec | musl container image | use a `glibc >= 2.28` image such as `golang:1.27` |
| `Failed to download claude-agent-sdk` / `network timeout` | the 178MB wheel cannot be fetched | set `HTTPS_PROXY` or `UV_INDEX_URL`; the bundler already raises the uv HTTP budget to 120s / 2 retries and the Tier 2 case skips (never fails) in this situation |
