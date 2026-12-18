# Tasks: Slice 214b — `sofa server` Dual-Mode Wiring and E2E

> TDD ordering: tests first (red), then minimal implementation (green), then verify.

- [x] T001 Add failing unit tests in `internal/cli/server_cmd_test.go` for `--nib-endpoint` help/validation and external-mode zero local nib actors/worker.
- [x] T002 Implement `--nib-endpoint` flag parsing, validation and mode selection in `internal/cli/server_cmd.go`.
- [x] T003 Implement embedded `--dev` nib stack: embedded nib server actors (`TaskActor`, `ProcessRegistryActor`), dispatcher, co-located `nib/worker` with `BuiltinExecutor` (`sofa.worker.v1`, `sofa.merge.v1`), and shared `daprd`/`LocalStore`.
- [x] T004 Wire one `nib/client` into `internal/server.Config.NibClient`, `run.RunOptions.NibClient`/`DecisionClient`, and `genmerge.Options.TaskClient` for both modes.
- [x] T005 Implement external `--nib-endpoint` pure control-plane mode (no local `TaskActor`, `ProcessRegistryActor` or worker).
- [x] T006 Add failing integration tests in `tests/integration/sofa_dual_mode_test.go` for embedded `--dev` and external `--nib-endpoint` real Runs.
- [x] T007 Make dual-mode real Run E2E green (plan submit -> node exec -> checkpoint/artifact -> `SUCCEEDED`).
- [x] T008 Run `gofmt`, `go vet`, targeted tests, `nibboundary`, and `go run ./scripts/check-go-quality.go`; fix all failures without relaxing gates.
- [x] T009 Write concise `summary.md` and call `sofa_complete_work`.
- [x] T010 QC-001: back `Config.Workers` with a `nibWorkerLister` over the shared `nib/client` in both server constructors and test MCP capacity without a local registry.
- [x] T011 QC-002: pass the resolved host/container dispatch engine and scratch temp root into the active embedded executor and test non-default settings.
- [x] T012 QC-003: resolve the configuration namespace from trusted RunActor metadata, authorize refs independently before lookup, keep env fallback source-scoped, and test distinct namespaces plus unauthorized sources.
- [x] T013 QC-004: use one observed `TaskWorker.Start` registration path, propagate startup failure before public readiness, supervise unexpected worker exit, and cover failure/exit behavior.
- [x] T014 QC-005: authorize configured logical keys through trusted run/ConfigActor metadata without imposing the host prefix, enforce host-source policy only for config misses before environment lookup, and cover per-run configured `GITHUB_TOKEN`, unconfigured unprefixed rejection, authorized prefixed fallback, and invalid owner/scope rejection.
