# Two-Worker Test-First Template (`two-worker-test-first`)

This template demonstrates the **Two-Worker Test-First** pattern (`feature_tests` → `feature_impl`) on `podman`:

1. **`worker.feature_tests` (Test-Author on strong reasoning / QC model)**:
   - Runs on `harness.codex` + `model_provider.qc` (`var.qc_model`) to front-load blueprint and bug-repro edge cases (boundary, equivalence, dataflow, and exploratory cases).
   - Marks pending cases with `t.Skip("pending implementation in next worker")` so the package compiles and passes the incremental gatekeeper immediately.
   - Calibrated for **1-round pragmatic Test-QC** (broad coverage check; obscure/contrived non-security edge cases downgraded to `nit`).
2. **`worker.feature_impl` (Implementation on fast work model)**:
   - Branches directly from `worker.feature_tests` on `harness.copilot` + `model_provider.work` (`var.work_model`).
   - Removes every `t.Skip("pending implementation in next worker")` and implements the feature/fix until all tests and gatekeepers pass.
   - QC strictly forbids deleting or weakening Test-Author assertions and requires concrete regression test cases on any blocker.
3. **`preserve.feature_branch`**: Retains `worker.feature_impl`'s verified work branch for review or merge.

See [`examples/README.md`](../README.md) for the full rationale behind Two-Worker Test-First, Contract-First, and Incremental Gatekeepers.

## Usage

```bash
go run ./cmd/sofa init ./examples/two-worker-test-first --state-dir ./examples/two-worker-test-first/.sofa
go run ./cmd/sofa plan --state-dir ./examples/two-worker-test-first/.sofa --out ./examples/two-worker-test-first/.sofa/feature.sofaplan
go run ./cmd/sofa apply --server http://127.0.0.1:8080 --detach ./examples/two-worker-test-first/.sofa/feature.sofaplan
```
