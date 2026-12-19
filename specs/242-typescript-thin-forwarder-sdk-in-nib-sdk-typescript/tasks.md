# Tasks — Slice 242

- [x] T001 Create standalone `nib/sdk/typescript/package.json`, `tsconfig.json`, local v2 proto copy, and grpc health proto.
- [x] T002 Write failing vitest suites `tests/handshake.test.ts` and `tests/forwarder.test.ts` covering handshake DER format, health `"plugin"`, `GRPCController/Shutdown`, env scrub, stdout redirection, FlushAck ordering, `buildCapabilities` negative cases, and host tool namespace.
- [x] T003 Implement `src/handshake.ts` AutoMTLS server, handshake emission, health/controller registration, and cleanup.
- [x] T004 Implement `src/manifest.ts`, `src/forwarder.ts`, and `src/index.ts` thin forwarder SDK.
- [x] T005 Implement `examples/echo-harness.ts` reference plugin and `scripts/gen-bin-wrappers.mjs` POSIX + Windows launcher generation.
- [x] T006 Run `npm install`, `npm test`, `npm run build`, and `npm pack --dry-run` in `nib/sdk/typescript`; confirm both launchers generated.
- [x] T007 Add Go interop test `nib/sdk/go/typescript_interop_test.go` using real go-plugin AutoMTLS against TS echo-harness with graceful `t.Skip` when `node`/build missing.
- [x] T008 Run `go test -race -count=1 ./nib/sdk/go/...`, `golangci-lint`, `go run ./cmd/nibboundary ./nib/...`, and write `/.sofa/artifacts/summary.md`.

## QC Rework Round 1

- [x] QC-001 Point npm `bin` at `bin/nib-harness-echo.js` Node entry while retaining direct POSIX `.sh` and Windows `.cmd` launchers; test npm `.bin` link, Node bin entry, and direct launchers (`tests/handshake.test.ts`, `typescript_interop_test.go`).
- [x] QC-002 Select loopback TCP ephemeral listener for default Windows launches (`MinPort=MaxPort=0`) and advertise actual bound port; test transport selection and win32 child fixture (`tests/handshake.test.ts`).
- [x] QC-003 Gate cross-language Go test behind `//go:build tsinterop` and skip when `node_modules/@grpc/grpc-js` absent; default `go test ./...` stays clean-checkout independent (`nib/sdk/go/typescript_interop_test.go`).
- [x] QC-004 Emit `FlushAck` only after `preFlushHook` resolves and queued writes drain successfully; propagate hook/earlier write failures and add regression tests (`tests/forwarder.test.ts`).
- [x] QC-005 Attach rejection handling at correlation-promise creation and settle/reject consistently on write, abort, and close; add async-writer abort tests with unhandledRejection guard (`tests/forwarder.test.ts`).
- [x] QC-006 Finish failed RunTurn handler RPCs through grpc-js status path for sync and async errors; verify real client receives non-OK status (`tests/handshake.test.ts`, `run-turn-error-plugin.js`).
- [x] QC-007 Close server side of completed RunTurn stream and clean forwarder; handle client half-close; verify client drains to EOF (`tests/handshake.test.ts`).
- [x] QC-008 Propagate AbortTurn into pending forwarder waits and re-check cancellation before builtin side effects; add real gRPC abort-then-allow test (`examples/echo-harness.ts`, `tests/handshake.test.ts`).
- [x] QC-009 Route by exact advertised model tool name with builtin precedence over namespaced host tools; add namespace collision test (`examples/echo-harness.ts`, `tests/handshake.test.ts`).
- [x] QC-010 Spawn POSIX shell in own process group and terminate process tree on abort/shutdown; add shutdown child-PID test (`examples/echo-harness.ts`, `tests/handshake.test.ts`).
- [x] QC-011 Require Chat `finish_reason` and Responses `response.completed`; treat premature EOF and `response.incomplete` as structured turn errors; add SSE regression tests (`examples/echo-harness.ts`, `tests/handshake.test.ts`).
- [x] QC-012 Replace source-grep env test with instrumented fixture asserting actual runtime env scrub, handshake-only stdout, and app logs on stderr (`tests/handshake.test.ts`, `instrumented-plugin.js`).
- [x] QC-013 Document `1|2` handshake protocol field for v2 Go host parity in plan.md.
- [x] QC-014 Validate the selected transport before credential creation or binding so both container fixed-port TCP and default Windows loopback TCP fail closed when `PLUGIN_CLIENT_CERT` is missing (scrub env, emit no handshake), while retaining POSIX Unix-socket behavior; add negative default-Windows no-cert launch regression (`src/handshake.ts`, `tests/handshake.test.ts`).
