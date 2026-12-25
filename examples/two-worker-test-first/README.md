# Contract-First + Two-Worker Test-First Template (`two-worker-test-first`)

This template demonstrates the full **Contract-First + Two-Worker Test-First** pipeline (`feature_contracts` → `feature_tests` → `feature_impl`) on `podman` with container resource caps:

0. **`worker.feature_contracts` (Contract-First on fast work model)**:
   - Freezes shared public interfaces, DTOs, query projections, and error codes up front, plus a mock-based end-to-end call-chain smoke test so downstream test and implementation workers compose cleanly with zero read-only hand-raises.
1. **`worker.feature_tests` (Test-Author on strong reasoning / QC model)**:
   - Branches from `worker.feature_contracts` on `harness.codex` + `model_provider.qc` (`var.qc_model`) to front-load blueprint and bug-repro edge cases (boundary, equivalence, dataflow, and exploratory cases).
   - Runs full fixture setup and triggers FIRST, placing `t.Skip("PENDING_IMPL: <expected invariant>")` ONLY immediately before post-impl assertions.
   - Calibrated for **1-round pragmatic Test-QC** (broad coverage check; obscure/contrived non-security edge cases downgraded to `nit`).
2. **`worker.feature_impl` (Implementation on fast work model)**:
   - Branches directly from `worker.feature_tests` on `harness.copilot` + `model_provider.work` (`var.work_model`).
   - Removes every `PENDING_IMPL` skip (enforced mechanically by the `feature_impl` gatekeeper) and implements the feature/fix until all tests and gatekeepers pass.
   - QC strictly forbids deleting or weakening Test-Author assertions and requires concrete regression test cases on any blocker.
3. **Container Resource Caps (`sandbox.go_dev`)**:
   - Configures `resources { cpus = "2"; memory = "4g" }` (overridable via `var.sandbox_cpus` / `var.sandbox_memory`) plus `GOMEMLIMIT=3GiB SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2` in gatekeepers so concurrent `-race` and TLC runs cannot exhaust host VM memory.
4. **`preserve.feature_branch`**: Retains `worker.feature_impl`'s verified work branch for review or merge.

See [`examples/README.md`](../README.md) for the full rationale behind Contract-First, Two-Worker Test-First, Resource Caps, and Incremental Gatekeepers.

## Usage

```bash
go run ./cmd/sofa init ./examples/two-worker-test-first --state-dir ./examples/two-worker-test-first/.sofa
go run ./cmd/sofa plan --state-dir ./examples/two-worker-test-first/.sofa --out ./examples/two-worker-test-first/.sofa/feature.sofaplan
go run ./cmd/sofa apply --server http://127.0.0.1:8080 --detach ./examples/two-worker-test-first/.sofa/feature.sofaplan
```
