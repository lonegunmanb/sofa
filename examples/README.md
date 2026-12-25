# Official `sofa` Workflow Examples

This directory contains tracked, CI-verified `sofa` workflow templates. Every template here is compiled and plan-round-tripped by [`examples_test.go`](./examples_test.go).

| Template | Sandbox | Harnesses | Best For |
| --- | --- | --- | --- |
| [`two-worker-test-first`](./two-worker-test-first) | `podman` (`2 vCPU / 4g RAM` + shared `/go/pkg/mod`) | `codex` (Test-Author / QC) + `copilot` (Contracts / Impl) | Complex stateful slices & bug fixes using **Contract-First + Two-Worker Test-First** (`*_contracts` → `*_tests` → `*_impl`) |
| [`copilot-self-host`](./copilot-self-host) | `podman` (`2 vCPU / 4g RAM`) | `copilot` (Work + QC) | Containerized multi-slice planning, parallel `dynamic_worker` execution, and `merge` integration |
| [`copilot-agy-self-host`](./copilot-agy-self-host) | `host` (`sofa server --dev`) | `copilot` (Work) + `agy` (QC) | Serialized slice delivery with optional human approval traps and GitHub PR delivery (`after` chain) |

---

## Recommended Production Workflow Patterns

### 1. Why Two-Worker Test-First (`*_tests` → `*_impl`)?

Running a single fast model to write both tests and implementation invites **confirmation bias**: the model writes tests that mirror the code it just wrote, missing boundary bugs, race conditions, and negative paths. Conversely, running a top-tier reasoning model for the entire implementation is slow and expensive.

Splitting each complex slice or bug fix into **two sequential workers** gives you the best of both worlds (see [`two-worker-test-first/main.sofa.hcl`](./two-worker-test-first/main.sofa.hcl)):

1. **Test-Author Worker (`*_tests`, strong reasoning / QC model)**:
   - Translates the blueprint or bug report into concrete reproduction, positive, negative, and boundary tests using a 4-method checklist (**Boundary values**, **Equivalence partitioning**, **Dataflow/state transitions**, **Exploratory/adversarial edge cases**).
   - Marks pending assertions with `t.Skip("pending implementation in next worker")` (adding minimal compilable stubs only when new exported symbols are introduced) so `go test` compiles and passes green immediately.
   - Uses **pragmatic Test-QC calibration**: QC verifies broad blueprint/repro coverage only and downgrades obscure/contrived edge cases to `nit` (unless security/privacy-related) so `*_tests` converges in ~1 round.
2. **Implementation Worker (`*_impl`, fast work model)**:
   - Branches directly from `worker.*_tests`, removes every `t.Skip("pending implementation in next worker")`, and implements the feature/fix until all tests and gatekeepers pass.
   - Both the worker prompt and QC enforce a hard rule: **never delete or weaken Test-Author assertions** (unless a genuine blueprint contradiction is proven and documented in `summary.md`).

### 2. Concrete Regression Test Code on QC Blockers

When QC rejects an implementation, vague prose feedback ("handle edge case X") leads to multi-round guesswork. Configure QC criteria (and rely on `sofa`'s built-in QC prompt discipline) to require:
- an actionable `repro_snippet` / `repair_hint`, and
- a **concrete regression test case** for every blocker so the work model fixes the exact defect and locks it in with a permanent test in a single rework round.

### 3. Contract-First + Mock Call-Chain Dry-Run for Multi-Layer Tasks

When a batch of tasks spans multiple layers (e.g., Domain → Actor → REST → CLI → UI) with sequential dependencies:
1. Start with a thin **Contract-First** slice that freezes public interfaces, shared DTOs, query projections, and error codes.
2. Include a **mock-based end-to-end call-chain smoke test** simulating the full cross-layer invocation path to confirm signatures and projections compose cleanly.
3. Only after the Contract-First slice passes, fan out parallel implementation workers — eliminating read-only `writable_paths` hand-raises and cutting wall-clock time.

### 4. Incremental Gatekeepers

- On slices whose `writable_paths` exclude `contracts/actors/**` and `verification/tla/**`, omit `verify-tla.sh` from the slice gatekeeper and scope `go test` to affected packages plus their reverse-dependency closure (e.g., `go run ./scripts/check-go-quality.go`).
- Reserve full `verify-tla.sh` and full-repo `-race` runs for formal-model slices and the final acceptance slice.
- For `podman` / `docker` sandboxes, mount the host Go module cache (`go_mod_cache_dir` → `/go/pkg/mod`, `read_only = true`) so workers and gatekeepers do not re-download dependencies on every node.
