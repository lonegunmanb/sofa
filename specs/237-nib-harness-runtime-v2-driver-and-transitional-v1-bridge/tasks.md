# Slice 237 Tasks

- [x] T001 Add `BuiltinToolSpec`, `ObservationChannel`, `ModelStepStarted`, `HostToolNamespace`, and `FlushFunc` to `nib/harness/runtime/types.go`.
- [x] T002 Write failing `turn_driver_v2_test.go` loopback harness covering back-to-back host tools, mid-flush Pre/PostToolUse no-deadlock, and v2 subprocess handshake auto-routing, plus lock/installer prefix tests (`lock_test.go`, `installer_prefix_test.go`) and QC-001 container/exec v2 cookie + sandbox handshake validation tests (`handshake_cookie_test.go`, `handshake_env_test.go`).
- [x] T003 Implement `turn_driver_v2.go` dedicated Recv goroutine, bounded ordered dispatch, Flush waiter, and concurrent host-tool writes.
- [x] T004 Extract transitional v1 compatibility into `v1_bridge.go` with `TODO(slice-251): delete` and preserve all v1 test behavior.
- [x] T005 Route `client.go` by handshake/capabilities between v2 driver and v1 bridge; expose `BuiltinTools` on `Capabilities`.
- [x] T006 Add configurable `BinaryPrefix`/`BinaryPrefixes` probing (`nib-harness-`, fallback `sofa-harness-`) to `lock.go` and `installer/installer.go`, including QC-002 propagation through `LockOptions`, checksum discovery, lock read/validation/cache reuse/resolution, remote lock asset resolution, and `internal/harness/hcl_init.go`.
- [x] T007 Run targeted new tests, `go test -race ./nib/harness/...`, `golangci-lint run ./nib/harness/...`, and `go run ./cmd/nibboundary ./nib/...`.
- [x] T008 Write `/.sofa/artifacts/summary.md` with Production Wiring and Rerun & Compat Tests.
