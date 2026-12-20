# Slice 251 Specification: Remove v1 compatibility bridge, relocate nibexecutor to nib/, lock [NIB003]

## Goal
After all official plugins use `nib.harness.v2`, delete every v1 transitional compatibility path, remove the last
`nib/` imports of outer `github.com/lonegunmanb/sofa/pkg/...`, move the executor v1 protocol truth into `nib/`, and
enforce `[NIB003]`: no package under `nib/...` (including tests) may import any `github.com/lonegunmanb/sofa/...`
package outside `nib/...` (including `sofa/pkg/...`).

## Scope / Files
- `tools/linters/nibboundary/analyzer.go`, `analyzer_test.go`: add `[NIB003]` check.
- `pkg/grpcutf8/*` -> `nib/grpcutf8/*` (thin aliases left in `pkg/grpcutf8` for `cmd/sofa-executor`/external callers).
- `proto/nib/executor/v1/executor.proto` -> `nib/proto/nib/executor/v1/executor.proto`;
  `pkg/nibexecutor/v1/*.pb.go` -> `nib/pkg/nibexecutor/v1/*.pb.go` (go_package updated);
  `nib/worker/executor/process/*` + `grpccontrol/control_test.go` switch to `nib/pkg/nibexecutor/v1`;
  outer `pkg/nibexecutor/v1` keeps thin type aliases/forwarders.
- Delete `nib/harness/runtime/v1_bridge.go`, `pkg/harnessplugin/plugin.go`, `pkg/harnessplugin/plugin_test.go`,
  `pkg/harnessplugin/v1/*`, `proto/sofa/harness/v1/harness.proto`.
- `nib/harness/runtime/{client.go,utf8.go}` + runtime tests: v2-only handshake, dispense, RPCs, protocol validation.
- `nib/session/{gates.go,turn_gate_adapter.go}`: remove v1 empty-tool-table / legacy manifest fallback; require
  `ProtocolVersion == 2` and non-empty `BuiltinTools` manifest; remove legacy v1 anonymous hook/flush fallbacks.
- Test plugins upgraded to `nib/sdk/go` v2: `nib/harness/runtime/testdata/loopbackplugin/main.go`,
  `nib/sandbox/runtime/testdata/capprobeplugin/main.go`, `internal/sandbox/runtime/testdata/capprobeplugin/main.go`,
  `internal/worker/runner/testdata/scriptedplugin/main.go`.
- Mock `Opener`s / capabilities in `nib/harness/runtime`, `nib/session`, `nib/harness/verify/static_audit_test.go`,
  `nib/session/watchdog_qc_issue121_test.go`, `internal/worker/runner/runner_test.go`,
  `internal/server/server_integration_test.go`, `internal/actor/run/run_integration_test.go`: protocol 2 + BuiltinTools.
- `plugins/sofa-harness-codex/**`: decouple from sofa root module (zero sofa in go.mod, v2 SDK; sibling slice 245/246
  not present in this worktree so completed here to satisfy acceptance #2 and allow deleting pkg/harnessplugin).

## Core Contracts
1. `nib/` is physically self-contained: every import starting with `github.com/lonegunmanb/sofa` inside `nib/...`
   must be under `github.com/lonegunmanb/sofa/nib/...`. `[NIB001]`, `[NIB002]`, `[NIB003]` all report violations.
2. No hidden v1 protocol fallback: runtime requires v2 handshake and capabilities (`ProtocolVersion == 2`, non-empty
   BuiltinTools manifest); `pkg/harnessplugin` and `proto/sofa/harness/v1` are deleted.
3. Executor protocol truth lives under `nib/proto/nib/executor/v1` + `nib/pkg/nibexecutor/v1`; outer `pkg` only aliases.
4. Go plugins `plugins/sofa-harness-codex/go.mod` and `plugins/sofa-harness-copilot/go.mod` have zero
   `github.com/lonegunmanb/sofa` references; plugins are stateless forwarders using `nib/sdk/go`.
5. All repository quality gates pass: `SOFA_FULL_QUALITY=1 go run ./scripts/check-go-quality.go`.

## Acceptance Evidence
- `go run ./cmd/nibboundary ./nib/...` reports zero warnings (existing nib nodes + new NIB003 tests).
- `go list -f '{{join .Imports "\n"}}' ./nib/...` shows only `github.com/lonegunmanb/sofa/nib/...` for sofa-prefixed imports.
- `grep -rn "lonegunmanb/sofa" plugins/sofa-harness-codex/go.mod plugins/sofa-harness-copilot/go.mod` empty (ignoring module name).
- New adversarial tests: NIB003 rejects `pkg/...`/bare module root while allowing `nib/...` and external `nib/sdk/go`;
  runtime rejects ProtocolVersion 1 capabilities and missing BuiltinTools; v1 bridge file/package gone.
- Changed packages pass `go test -race -count=1`; plugins pass `go test -race ./...`; full quality gate green.
