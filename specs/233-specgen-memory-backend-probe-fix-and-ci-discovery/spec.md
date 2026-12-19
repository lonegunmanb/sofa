# Feature Specification: Slice 233 — `nib/specgen` `runtime=memory` backend, `discoverProbeChannel` fix, and CI spec auto-discovery

## Goal

Complete the `nib/specgen` toolchain for compiling pure in-memory state machines, fix the numeric-map probe hijack defect in `gen_tla.go`, and align local plus GitHub Actions gates with unified `nib/contracts/` spec discovery.

## Requirements

1. **Probe channel discovery fix**: `discoverProbeChannel()` must only select a control map whose Go field name ends in `Nonce`. The blind fallback that treats the first numeric map as the probe channel MUST be removed. Existing actor TLA+ artifacts remain byte-identical and `proofs.lock.json` fingerprints drift zero.
2. **`runtime=actor|memory` directive**: `//sofa:actor ...` accepts `runtime=actor|memory`, defaulting to `actor`. Unsupported values fail closed at parse time. `ActorSpecIR` records the resolved runtime.
3. **`runtime=memory` Go backend**: `GenerateGo` emits `domain_iface.gen.go` plus `<snake>_machine.gen.go` for memory specs. Generated code:
   - imports `nib/turnrt` (overridable via `ModuleImports`) and never imports `github.com/dapr/go-sdk/actor`;
   - wraps `turnrt.Machine[TCtrl, TDomain]`;
   - runs actions through `turnrt.Turn`, translating `WakeSelf` to asynchronous `Turn.PublishWake` (no synchronous drain loop);
   - commits effects through `Turn.Cut` and returns guard errors (`actorrt.ErrGuardRejected` / `ErrBranchContractViolation`).
4. **Spec discovery & module imports**: `cmd/sofa-spec-gen` discovers specs/composes from both `contracts/actors` and `nib/contracts/turngate`, maps the `turnrt` qualifier in `nibModuleImports`, and scans `nib/session/gen` generated packages.
5. **Local + CI parity**: `scripts/verify-tla.sh` and `.ps1` aggregate specs/composes from both roots and append `go test -tags formal ./nib/specgen/...`. `.github/workflows/formal-actor-specs.yml` updates trigger paths (`nib/contracts/**`, `nib/turnrt/**`, `nib/session/**`), runs `hookspurity ./nib/...`, uses auto-discovery/full spec verification, and runs `./nib/specgen/...` formal negative controls.

## Acceptance Criteria

- A memory spec containing `SlotStep map[string]int` with no `*Nonce` field generates TLA+ with no `probes` variable injection and no silent zeroing of the numeric map.
- A memory spec generates Go that has no Dapr import and uses asynchronous `turnrt` wake (`PublishWake`), avoiding synchronous drain deadlocks.
- Default incremental `bash scripts/verify-tla.sh` prints `SKIP (proofs.lock.json fingerprint matched)` for existing models.
- `go test -race ./nib/specgen/... ./cmd/sofa-spec-gen/...`, `go run ./cmd/nibboundary ./nib/...`, and `go run ./scripts/check-go-quality.go` pass.
