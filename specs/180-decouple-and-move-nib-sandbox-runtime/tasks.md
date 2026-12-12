# Tasks: Decouple and extract the multi-runtime sandbox engine

**Feature**: `180-decouple-and-move-nib-sandbox-runtime` | **Date**: 2026-12-12

## Phase 1 — Decouple the two sofa domain edges

- [x] T001 Audit `go list -f '{{.Imports}}' ./internal/sandbox/runtime` and confirm the only
      domain-coupled imports are `internal/git` and `internal/worker/spec`.
- [x] T002 Add `nib/sandbox/runtime/workspace.go` with the pure `ChangedPath` DTO and the narrow
      `WorkspaceGit` consumer interface (`StatusPaths`, `RevertPaths`).
- [x] T003 Add `nib/sandbox/runtime/gatekeeper.go` with the pure `GatekeeperConfig` DTO and its
      deep-copying `Clone` method.
- [x] T004 Replace `internal/git.ChangedPath` with `type ChangedPath = sandboxruntime.ChangedPath`
      (real alias) and keep `FindUnauthorizedPaths*` behavior unchanged.
- [x] T005 Replace the `internal/worker/spec` struct with
      `type GatekeeperConfig = sandboxruntime.GatekeeperConfig`; keep `GatekeeperBlock`,
      `DecodeGatekeeper`, `ValidateGatekeeper` and all defaults/messages unchanged.

## Phase 2 — Move the engine into `nib/sandbox/runtime`

- [x] T006 Move `backend.go`, `capped_buffer.go`, `devices.go`, `dispatch.go`, `host.go`,
      `podman.go`, `sidecar.go`, `sidecar_tls.go`, `spec.go`, `stream.go`, `utf8.go` to
      `nib/sandbox/runtime`.
- [x] T007 Rewrite imports to `nib/sandbox/spec` and `nib/harness/installer`; drop all
      `sofa/internal/...` imports from the engine.
- [x] T008 Replace `git.Adapter` fields/returns with `WorkspaceGit` and `workerspec.GatekeeperConfig`
      with `GatekeeperConfig` using `gofmt -r` (no hand edits to signatures).
- [x] T009 Remove the nib constructors' built-in `git.NewCLIAdapter` defaults and add the same
      nil-adapter guard for `require_clean_worktree` that the host engine already had, so the
      domain-agnostic package never panics on a missing adapter.

## Phase 3 — Facade and sofa defaults

- [x] T010 Create `internal/sandbox/runtime/runtime_alias.go` with real type aliases for every
      previously exported type and constant re-exports for every exported constant.
- [x] T011 Re-export every exported function (function values) and keep explicit forwarding
      constructors for `NewPodmanEngine`, `NewHostEngine` and `NewDispatchEngine`.
- [x] T012 Keep sofa's historical behavior by injecting
      `git.NewCLIAdapter(git.CLIAdapterOptions{})` in the facade constructors when no
      `WorkspaceGit` is supplied.
- [x] T013 Add a compile-time assertion `var _ nibruntime.WorkspaceGit = git.Adapter(nil)` proving
      the full adapter satisfies the narrow interface without a conversion layer.

## Phase 4 — Tests

- [x] T014 Move 18 of the 19 engine test files into `nib/sandbox/runtime`, rewriting imports to
      the nib equivalents (`run`/`update` in one pass, then `gofmt`).
- [x] T015 Move the in-package tests for unexported helpers (`export_test.go`,
      `podman_port_retry_internal_test.go`) with the engine.
- [x] T016 Add test-only `nib/sandbox/runtime/workspace_git_test.go` implementing `WorkspaceGit`
      over the git CLI with the same status parsing and HEAD/index/untracked restore semantics as
      `internal/git`, so nib tests stay boundary-clean.
- [x] T017 Keep `multi_runtime_integration_test.go` in `internal/sandbox/runtime` because it still
      imports the not-yet-extracted `internal/harness/runtime` (slice 181); replace only the
      facade-only backing-image helper with its literal path and add a local
      `initIntegrationGitRepo` helper.
- [x] T018 Rewrite the host sanitizer parity test as an explicit expectation now that its
      cross-package reference would violate `[NIB001]`; the sanitizer behavior is unchanged.

## Phase 5 — Verification

- [x] T019 `go build ./...` succeeds with no call-site edits outside the moved packages.
- [x] T020 `go vet ./...` succeeds.
- [x] T021 `go vet -tags integration ./nib/sandbox/runtime/ ./internal/sandbox/runtime/` succeeds.
- [x] T022 `go test ./nib/sandbox/runtime/ ./internal/git/ ./internal/worker/spec/
      ./internal/sandbox/runtime/ -count=1` passes.
- [x] T023 `go list -f '{{.Imports}}' ./nib/sandbox/runtime` shows no `sofa/internal/...` path.
- [x] T024 `go run ./cmd/nibboundary ./nib/...` exits 0 with zero `[NIB001]`.
- [x] T025 `go run ./scripts/check-go-quality.go` passes end to end (gofmt, vet, nibboundary,
      `go test ./... -count=1 -p 1`).
- [x] T026 Confirm no diff under `web/**`, `internal/daprhost/**`, `internal/actor/**`,
      `internal/actorrt/**`, `internal/actorspec/**`, `internal/specgen/**`,
      `internal/artifact/**` or `internal/checkpoint/**`.
- [x] T027 Write the slice summary with verification evidence to `/.sofa/artifacts/summary.md`.
