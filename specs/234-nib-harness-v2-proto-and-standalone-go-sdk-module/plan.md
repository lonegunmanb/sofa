# Plan: 234 — nib Harness v2 proto and standalone Go SDK module

## Steps

1. Author `nib/proto/nib/harness/v2/harness.proto` from the v1 contract with package `nib.harness.v2`, `go_package = "github.com/lonegunmanb/nib/sdk/go/harnessv2;harnessv2"`, and the v2 additions enumerated in the slice blueprint.
2. Generate Go + gRPC stubs into `nib/sdk/go/harnessv2` with `protoc`.
3. Create standalone `nib/sdk/go/go.mod` (module `github.com/lonegunmanb/nib/sdk/go`, go 1.27.3) depending only on grpc, protobuf, go-plugin, and go-hclog.
4. Implement `nib/sdk/go/plugin.go`:
   - custom gRPC serve with RSA-4096 self-signed server cert and client cert pool from `PLUGIN_CLIENT_CERT`, TLS 1.3 `RequireAndVerifyClientCert`;
   - Unix socket / container TCP listener selection;
   - handshake line emission, stdout redirect, env scrubbing;
   - health, reflection, manual `plugin.GRPCController` service, harness v2 registration;
   - signal-driven graceful stop.
5. Add tests in `nib/sdk/go/plugin_test.go` using real `go-plugin.NewClient` (AutoMTLS) over Unix socket and simulated container TCP, plus negative tests (missing cookie/cert, bad port env, env scrub, port parser).
6. Wire root `go.mod` with `require github.com/lonegunmanb/nib/sdk/go v0.0.0` and `replace github.com/lonegunmanb/nib/sdk/go => ./nib/sdk/go`.
7. Extend `scripts/check-go-quality.go` to cover the `nib/sdk/go` submodule.
8. Verify: `go test -race ./...` in `nib/sdk/go`, `go list -m all` dependency check, targeted root tests, `golangci-lint`, `nibboundary`, and quality script.

## Old-Path Parity Table

| Existing Path / Contract | Preserved? | Notes |
|---|---|---|
| `proto/sofa/harness/v1/harness.proto` messages & services | Yes (untouched) | v2 is a new package/file; v1 remains for existing plugins. |
| `pkg/harnessplugin` plugin boundary | Yes (untouched) | SDK is additive in `nib/sdk/go`. |
| Root module build & `scripts/check-go-quality.go` existing checks | Yes | Extended, no existing checks removed. |
| `nibboundary` `[NIB001]`/`[NIB002]` import rules | Yes | `nib/sdk/go` is a separate module with no `sofa` imports. |
| go-plugin magic cookie / handshake protocol compatibility | Yes | Uses go-plugin v1.8 handshake line format and protocol version 2. |

## Scope Amendment — Pre-Existing Baseline Gate Repairs

Authorized by `SCOPE_AMENDMENT.md` (`QC-003`): the Slice 234 checkpoint also carries six behavior-neutral repairs required for the mandatory unmodified full quality gate on the frozen baseline:

- `nib/actor/gen/task/actor.go`, `nib/session/watchdog_issue129_test.go` — gofmt only.
- `nib/actor/relay/bus.go` — remove stale `//nolint:nilerr` directives flagged by `nolintlint` (explanatory comments retained).
- `internal/git/branch_delete_test.go` — wrapper exits 0 for setup/query commands so the timeout test exercises the deletion push.
- `nib/worker/sidecar_qc_round2_test.go` — wait for asynchronous `session_closed` publication before counting.
- `tests/arch/testdata/nib_dependency_snapshot.json` — refresh prior-slice dependency drift; no `nib/sdk/go` entries added.

None of these files contain Slice 234 v2 proto/SDK behavior, and reverting any of them reintroduces a hard full-gate failure.

## Risks & Mitigations

- `go-plugin` stock `plugin.Serve` generates ECDSA certs and cannot emit RSA-4096 cert in TLSProvider path; mitigate by implementing custom gRPC serve/handshake using go-plugin's gRPC server pieces (`plugin.GRPCController` service desc must match go-plugin client expectations).
- `panic`/log output polluting stdout handshake; mitigate by redirecting stdout to stderr immediately after emitting the handshake line.
- Module dependency leakage from `sofa`; mitigate by standalone `go.mod` and explicit `go list -m all` verification test/command.
- Unix socket path overflow on long launch directories; mitigate by matching stock go-plugin path construction exactly (`os.CreateTemp(dir, "plugin")`, no extra temp subdirectory) and adding real go-plugin regression tests at Linux/macOS `SUN_LEN` boundaries for both `TMPDIR` and `PLUGIN_UNIX_SOCKET_DIR`.
- Windows portability of the portable quality gate; mitigate by making fallback listener expectations `runtime.GOOS`-aware and keeping Unix-socket integration assertions on supported hosts.
