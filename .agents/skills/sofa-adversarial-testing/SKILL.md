---
name: "sofa-adversarial-testing"
description: "Project-agnostic mechanical adversarial testing discipline: mode-safe TDD (test-author vs implementation), real entry/serialization seams, and a 5-probe bug-escape matrix targeting sibling-method interference, key/quota collisions, weak oracles, fault-rollback pollution, and in-memory seam bypasses."
---

# Adversarial Testing Discipline

Tests written to confirm your own mental model typically verify the happy path while leaving real failure seams wide open. Before completing your task, switch hats and **mechanically falsify** the change across real boundaries.

## 1. Execution Mode Contract (Test-Author vs. Implementation)

Identify your role in the workflow first and follow its exact gate:

- **Test-Author Mode (pre-implementation / `*_tests` worker)**:
  - Strictly respect allowed `writable_paths`. Do not write tests requiring hooks in read-only modules unless those hooks already exist.
  - **Compilation & Unimplemented Symbols**: Drive new behavior through **existing public entrypoints** (CLI args, command dispatchers, config/DSL parsers, message envelopes, public interfaces) whenever feasible. Reference brand-new symbols only if stubs already exist or your writable scope explicitly permits adding minimal signature stubs.
  - **No Line-1 Skip**: Execute full fixture setup and the real production trigger FIRST. For bug fixes, assert that the **current broken behavior reproduces** first (for greenfield features, assert valid fixture setup and baseline pre-state instead), then place a single greppable skip marker (`PENDING_IMPL: <expected post-fix invariant>`) **immediately before** assertions requiring unimplemented code.
- **Implementation / Standalone Mode (`*_impl` or single-pass worker)**:
  - **Zero Ghost Skips**: Eliminate every `PENDING_IMPL` skip in touched modules (searching for `PENDING_IMPL` across your target scope must return zero matches) and turn pre-authored assertions green without weakening them.
  - When fixing bugs or reworking without pre-authored tests: write the failing test reproducing the **exact real failure shape** FIRST, confirm it fails, then implement the fix.

## 2. The 5 Mechanical Adversarial Probes

Consolidate adversarial scenarios into a dedicated `Adversarial` test suite/matrix (plus race/concurrency checks where applicable). At the top of that test function, write a 5-line comment mapping **Probe 1–5** to either the specific subtest covering it or `N/A (<concrete structural reason, e.g., pure stateless math function>)`.

1. **Sibling Entrypoints & Background Loops (`New State × Existing Operations`)**
   - Locate the state owner (struct, class, actor, module, or state machine) and enumerate **all existing public operations, lifecycle teardown hooks (`Close`/`Stop`/`Cancel`), and background loops/timers**.
   - While the owner is in the **new or modified state**, interleave and concurrently invoke existing sibling read/write operations and teardown hooks (with the language's race detector enabled) to catch state clobbering, stale caches, data races, and false completion signals.

2. **Shared Container, Key-Space & Quota Collision**
   - Whenever distinct concepts share a map, table, cache, queue, slice, or namespace: inject **identical raw IDs/names across distinct entity kinds, scopes, or versions** and assert zero overwrite or cross-scope leakage.
   - **Full-Quota Preemption**: Fill user/payload capacity to its exact hard limit (e.g., `N/N` slots, max buffer/queue size), then trigger system-level control actions (shutdown, eviction, tombstoning, administrative override) to verify control paths are not starved or bypassed by user data limits.

3. **Independent Oracles & Lifecycle Survival (No Self-Blinding)**
   - **Do not trust self-reported telemetry** (e.g., `result.ItemsScanned`, `result.Truncated`, or status flags cleared within the same step). Wrap underlying I/O, storage, or compute sinks with an independent spy/counter to verify actual read/write counts, pushed-down limits, and resource bounds.
   - Verify state invariants survive **persistence reload / component restart AND a subsequent sibling mutation** — not merely an immediate in-memory getter.
   - **Killability Check**: Mentally (or temporarily during implementation) remove the production guard; if the test would still pass, the assertion is self-blinding and must be rewritten.

4. **Fault-Rollback Purity, In-Flight Cancellation & Context Switch**
   - **Failed-Write / Failed-Load Purity**: Inject persistence/sink write failures and startup load errors; assert in-memory caches or projections **do not expose uncommitted mutations** and do not cache transient read failures as valid empty state.
   - **In-Flight & Idempotent Replay**: Mutate inputs or cancel execution while an async task/operation is in-flight (late completions must not clobber newer state). Replay duplicate events/commands and semantically equivalent inputs in alternate representations (e.g., non-UTC timezone offsets vs. `Z`, unnormalized paths) without double-transitioning or false conflicts.
   - **Context / Principal Isolation**: Switch active user, tenant, workspace, profile, or permission level mid-session and verify zero cached state or draft leakage.

5. **Zero-Bypass External Seam & Production Assembly**
   - Instantiate components through the **real production constructor/wiring path** with realistic defaults (including `nil`/unset optional dependencies, empty caches, and default flags) rather than hand-crafted test shortcuts.
   - Cross at least one **real external serialization or I/O boundary** matching the project's actual interface (e.g., raw CLI `argv`/`stdin`/`stdout` bytes, on-disk file format/SQLite, IPC/RPC wire bytes, AST/DSL parser text, or local loopback transport) — avoid reducing boundary contract tests to in-memory object passing.
   - Feed boundary-hostile inputs: language zero-values (e.g., zero timestamps, uninitialized enums), omitted vs. `null` vs. zero vs. empty collection, escaped/non-ASCII UTF-8 keys and identifiers, canonical float/int representations (`1` vs `1.0`), path-traversal/reserved characters (`../`, spaces, delimiters), oversized error/output payloads (exposing hidden buffer truncations), and error-type loss across serialized boundaries.

## 3. Universal Test Hygiene

- **Determinism (Zero Wall-Clock Oracles)**: Never use `time.Sleep` for synchronization AND never use wall-clock `time.Since` thresholds (e.g., `elapsed > 1s` to assert "did not stall/wait" or `avg < 5ms` to assert latency) in unit tests — under parallel `-race` load, wall-clock oracles both flake falsely and miss fast bugs. Prove non-blocking/skip-wait/cancellation deterministically via **spy call counters** (e.g., assert `0` wait/RPC calls) and **`<-ctx.Done()` / channel handshakes**; put throughput/latency checks in `Benchmark*`. Pass fixed timestamps/seeds into pure domain logic and clean up temp resources on exit.
- **Speed & Pyramid Budget**: Keep `-race` suites fast. Prove algorithm/`O(1)`/bounded-read complexity and high-cardinality combinatorial matrices through **lightweight in-memory mocks/spies with explicit read/call counters** and in-process byte-level codecs/parsers (never seed hundreds/thousands of rows through full-stack disk DB/Actor fixtures or spawn `go build` subprocesses in `-race` unit tests). Reserve heavy infrastructure (loopback sockets/IPC, on-disk storage, compiled CLI subprocesses) for **1–2 small-dataset real-wiring seam tests per changed boundary**, and split or mark independent subtests `t.Parallel()`.
- **Verification**: Run the project's test runner with race detection enabled and caching disabled on changed modules, followed by the project's linter/static analyzer. Never delete, skip, or weaken existing assertions just to turn a build green.

## 4. Pre-Submit Gate

- **If Test-Author (`*_tests`)**: (1) Target modules compile and pass the test runner; (2) The `Adversarial` suite explicitly maps all 5 probes; (3) Every `PENDING_IMPL` skip sits *after* real setup/trigger (and after pre-fix failure reproduction); (4) Zero edits outside allowed paths.
- **If Implementation / Standalone (`*_impl`)**: (1) Zero `PENDING_IMPL` markers remain; (2) All planned parity rows and applicable 5-probe cases pass; (3) At least one real-wiring + real-boundary test passes; (4) Delivery summary records exact test names and `file:line` production entrypoints.
