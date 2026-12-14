# Tasks: Slice 200

## Pure package moves
- [x] T001 Move `nib/actor/{run,config,mergeapi}` to `internal/actor/...`
- [x] T002 Move `nib/{config,module,plan,variableschema,hcloverride}` to `internal/...`
- [x] T003 Move `nib/spec/{condition,cty,sandbox_runtime}.go` into `internal/spec`
- [x] T004 Move `nib/gitx` to `internal/git/substrate` (keep `package gitx`)
- [x] T005 Move `nib/actor/mcpjournal` and `nib/mcpserver` to `internal/...`
- [x] T006 Rewrite import paths and confirm `go build ./...`

## Legacy execution stack
- [x] T007 Move `nib/actor/node` (+ `internal/actor/node`, `sofahooks`) to `internal/legacy/node`
- [x] T008 Move `nib/worker/{daemon,executor}` to `internal/legacy/worker/...`
- [x] T009 Merge `nib/server` into `internal/server` and re-add domain wiring
- [x] T010 Move `nib/examples/minimal_domain` to `internal/examples/minimal_domain`
- [x] T011 Rewrite imports and confirm `go build ./...`

## Mixed-package splits
- [x] T012 Split `nib/harness/spec`: pure `HarnessConfig` stays, HCL/cty moves to `internal/harness/spec`
- [x] T013 Add `HarnessConfig.Pure()` / `HarnessConfigFromPure` and update callers
- [x] T014 Split `nib/sandbox/spec`: pure DTOs stay, `SandboxBlock` moves to `internal/sandbox/spec`
- [x] T015 Add `internal/sandbox/spec/alias.go` + `ValidateConstraintAttribute` wrapper
- [x] T016 Split `nib/tool/gotool`: `ValidateDependency` stays, AST/cty analysis moves to `internal/tool/gotool`
- [x] T017 Split `nib/provider`: `RetryPolicy` stays, HCL/cty code moves to `internal/provider`

## Tests and boundary gates
- [x] T018 Move `nib/sandbox/spec/schema_driver_test.go` to `internal/sandbox/spec`
- [x] T019 Drop obsolete `TestExampleImportsNoSofaInternals`; fix unused import
- [x] T020 Restore `nibboundary` analyzer test fixtures to `nib/...` paths
- [x] T021 Add `TestNibHasZeroHCLAndLegacyCoupling` and regenerate dependency snapshot
- [x] T022 Fix gofmt import ordering across affected `internal/...` files

## Verification
- [x] T023 `go list -deps ./nib/...` shows zero `golden`/`hcl`/`cty`/`internal` imports
- [x] T024 `go build ./...`, `go vet ./...` pass
- [x] T025 `nibboundary ./nib/...` and `hookspurity ./nib/...` pass
- [x] T026 `go run ./scripts/check-go-quality.go` passes
- [x] T027 Confirm `nib/specgen/**` and `cmd/sofa-spec-gen/**` untouched
- [x] T028 Write `summary.md`

## QC rework (round 1)
- [x] QC-001 Project the three integration-tag installer call sites to `nib/harness/spec.HarnessConfig` via `.Pure()`; `go test -tags=integration -exec /bin/true ./internal/worker/runner` compiles
- [x] QC-002 Restore `nib/sandbox/spec` as the Slice 197 forbidden import/selector path in `tests/arch/stage13_slice197_test.go`
- [x] QC-003 Restore full harness options validation before the pure installer at the host, container and node-preparation boundaries; add focused host/container launcher tests
- [x] Re-run `go build ./...`, `go vet ./...`, `go run ./scripts/check-go-quality.go`, and formal/chaos tag compilation
