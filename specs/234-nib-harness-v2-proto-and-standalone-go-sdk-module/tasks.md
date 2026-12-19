# Tasks: 234 — nib Harness v2 proto and standalone Go SDK module

- [x] T1: Read blueprint/design and confirm v2 proto schema additions and go-plugin `GRPCController` contract.
- [x] T2: Write `nib/proto/nib/harness/v2/harness.proto`.
- [x] T3: Generate `nib/sdk/go/harnessv2/*.pb.go`.
- [x] T4: Create `nib/sdk/go/go.mod` and tidy `go.sum` with minimal dependencies.
- [x] T5: Implement `nib/sdk/go/plugin.go` (RSA-4096 mTLS custom serve, handshake, Unix/TCP, health/reflection/controller, env scrub).
- [x] T6: Write adversarial tests in `nib/sdk/go/plugin_test.go`:
  - [x] real `go-plugin.NewClient` AutoMTLS over Unix socket with explicit `PLUGIN_UNIX_SOCKET_DIR` and asserted negotiated `unix` address (Ping, GetCapabilities, RSA-4096 cert check)
  - [x] long Unix path regressions: 76-byte `TMPDIR` fallback and `sockaddr_un` boundary `PLUGIN_UNIX_SOCKET_DIR` (90 bytes on Linux) with real go-plugin clients
  - [x] real `go-plugin.NewClient` over simulated container TCP with asserted negotiated `tcp` transport
  - [x] OS-aware `TestResolveListenSpec` fallback expectations (Windows loopback TCP vs Unix)
  - [x] negative: missing magic cookie, missing `PLUGIN_CLIENT_CERT`, invalid port env, `ScrubPluginEnv`, container port parser edge cases
  - [x] handshake output format and env scrub verified on wire
- [x] T7: Wire root `go.mod`/`go.sum` replace to `./nib/sdk/go`.
- [x] T8: Extend `scripts/check-go-quality.go` for `nib/sdk/go` submodule.
- [x] T9: Run verification (`go test -race ./...` in submodule, dependency audit, targeted root tests, golangci-lint, nibboundary, quality script).
- [x] T10: Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`; tick tasks.
- [x] T11: QC rework — shorten Unix socket paths to stock go-plugin behavior, add long `TMPDIR`/`PLUGIN_UNIX_SOCKET_DIR` real-client regressions, assert negotiated Unix/TCP transports, make fallback expectations Windows-aware, and document the explicit baseline scope amendment in `SCOPE_AMENDMENT.md`.
