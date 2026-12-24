---
name: "sofa-adversarial-testing"
description: "Adversarial self-testing discipline for sofa workers: red-first TDD, real-wiring & wire-contract seam tests, Go test hygiene (DO/DON'T), and a 5-axis adversarial counterexample matrix to defeat confirmation bias before QC."
compatibility: "Requires go on PATH."
metadata:
  source: "Authored for sofa self-hosting workers based on real QC rejection post-mortems"
---

# Adversarial Self-Testing for `sofa` Workers

Unit tests written *after* your implementation suffer from **confirmation bias**: they verify the happy path you just coded while leaving the exact seams QC attacks wide open. Before calling `sofa_complete_work`, switch hats and try to **break your own diff like a hostile QC reviewer**.

## Core Rules

1. **Red-First TDD, Real Failure Shapes & Wire-Level Seams.**
   - **Write failing tests FIRST** (especially for bug fixes and QC rework): reproduce the **exact real failure shape** — never substitute an easier, simplified input — confirm it fails before your edit, then turn it green.
   - **Test behavior through public APIs / real production entry points**, not mocked illusions. Inspect the real production constructor (`internal/cli/server_cmd.go`, `cmd/nib/*`, `internal/actor/run/*`) and mirror its actual defaults (including `nil` optional dependencies such as `EventSink == nil`, empty caches, or default flags).
   - **Validate actual serialized wire shapes across boundaries**: for REST/NDJSON/gRPC/actor contracts, assert the real serialized JSON/proto fields, types, nullability, enums, and error payloads — separate green client and server unit tests do not prove compatibility.
   - Use real in-process components (`httptest.NewServer`, `t.TempDir()` bare Git repos, `MemHarness` / real `TaskActor` + `RunActor`) for at least one end-to-end seam test per changed boundary.
   - Only add narrow same-package white-box tests for complex pure logic (redaction, state machines, address resolution) whose edge cases are impractical to exhaust through public APIs — never export internal functions just to test them.

2. **Write ONE consolidated `Test<Feature>_Adversarial` table-driven matrix before submitting.**
   Cover every axis that applies to your diff (skip an axis only if provably inapplicable):

   | Axis | Concrete Counterexamples to Try |
   |---|---|
   | **1. Config Overlap & Precedence** | Simultaneous `*_ref` + inline values (e.g. `api_key_ref` + inline `headers`); parent vs child module same-name resources; explicit address vs fallback alias; dynamic/deferred inputs missed by static plan scans. |
   | **2. Fail-Closed Misses & Nil Seams** | Missing/unmatched lookup key must fail closed (NEVER substitute another entry); `nil` callback / `nil` `EventSink` / unconfigured optional subsystem; forbidden/unauthorized scope (e.g. `redact_only` must scrub logs yet stay absent from runtime env). |
   | **3. Stale, Out-of-Order & Cross-Epoch Replay** | Stale `(Generation, Attempt, LeaseID)` or `ControlVersion`; duplicate terminal ACK / duplicate completion; `pause` + `resume` across epochs (`g2-a1/e2`); concurrent race under `go test -race`. |
   | **4. Encoding, Bounds & Redaction Extremes** | Empty / 1–3 byte short values vs oversized (>8 KiB stream window) values; multi-byte UTF-8 truncation; JSON string escaping (`json.Marshal` vs `SetEscapeHTML(false)`); schema preservation (scrubbing must NOT turn a valid JSON object into a string). |
   | **5. Backward Compatibility & Sibling Isolation** | Existing CLI flags, REST JSON field names/zero values, legacy fallback paths when `nib` client is absent; zero accidental edits outside the slice's allowed scope. |

3. **Go Test Hygiene (DO / DON'T).**
   - **DO**:
     - Write tests FIRST (TDD) and use descriptive scenario names (`Test<Area>_<Scenario>`).
     - Use table-driven tests for comprehensive positive + error + edge-case coverage.
     - Assert observable behavior and invariants — not merely "was called", HTTP 200, or fragile fixed counts/snapshots.
     - Mark test helpers with `t.Helper()` and release all servers/handles/temp resources with `t.Cleanup()`.
     - Use `t.Parallel()` for independent tests that do **not** call `t.Setenv` / `os.Chdir` or mutate shared package state.
   - **DON'T**:
     - Don't delete, weaken assertions in, or `t.Skip()` existing tests merely to get green.
     - Don't mock everything — prefer real in-process integration seams whenever possible.
     - Don't skip error paths or ignore flaky tests (fix root causes; never mask with retries).
     - Don't use `time.Sleep()` for synchronization (use channels, barriers, or `require.Eventually`).
     - Don't use `time.Now()` inside `**/domain` tests (violates `[HP004]` `hookspurity`); pass fixed `time.Date(...)` values.
     - Don't chase arbitrary repo-wide coverage percentages or re-run `scripts/check-go-quality.go` in a loop; verify changed packages with `go test -race -count=1 ./<changed_pkg>` + `golangci-lint run ./<changed_pkg>/...` (+ `go run ./cmd/nibboundary ./nib/...` if `nib/` was touched).

## Test-Author Case Design Checklist (4 Classic QA Methods)

When authoring tests up front (especially in `*_tests` Test-Author workers), systematically derive cases from these 4 methods to maximize first-round defect catch without bloating runtime:

1. **Boundary Value Analysis**:
   - **Output length bounds**: for CLI `stderr`, error detail payloads, or multi-row lists, include at least one multi-item payload **> 512 bytes** to catch hidden truncation caps (e.g. 256B sanitizers).
   - **Identifier bounds**: for opaque IDs/keys, test **leading/trailing whitespace** (`" id "` vs `"id"`), path-traversal dot segments (`../`), URL-reserved chars (`/`, `?`, `#`, `%`), empty/blank strings, and multi-byte UTF-8.
   - **Numeric & paging bounds**: test omitted vs `0` vs `-1` vs `limit` vs `limit+1` (e.g. `--max-hops`, `--limit`, `page_size+1`).
2. **Equivalence Partitioning (Complete + Non-Redundant)**:
   - Cover every distinct **principal × input-shape** equivalence class (e.g. direct commit vs review-approved commit; entity-only vs scalar-bearing arguments; omitted vs explicit `null` vs invalid enum).
   - Pick **1 minimal representative** per class — never seed thousands of duplicate rows in `-race` unit tests (keep bulk throughput checks in `Benchmark*`).
3. **Data-Flow Slicing (Cut at Persistence & Async Boundaries)**:
   - Slice tests at state-commit and async-projection handoffs (e.g. post-commit before projection settles, post-approval commit, and with an unrelated concurrent write interleaved during projection wait) instead of only testing monolithic happy paths.
4. **Exploratory 3-Layer Model (Focus on Feature Interactions)**:
   - After single-feature checks, explicitly include **3–5 high-risk feature-interaction pairs** (e.g. `pause × WAITING_HUMAN`, `move × search/catalog redaction`, `default visibility × PR approval`, `flag A × flag B`).
   - **Existing-Entrypoint & Upgrade/Rollback Impact Scan**: Whenever introducing a new lifecycle state (e.g. `Archived`, `Paused`, `PROMOTING`), retiring a feature, or changing persisted formats, enumerate ALL existing write/query entrypoints in the same package/layer and add explicit tests for (a) each existing entrypoint encountering the new state, and (b) persisted pre-upgrade records / outbox items / rollback compatibility.
   - Prefer `httptest.ResponseRecorder` for HTTP contract tests, reserve real TCP `httptest.NewServer` / SQLite for streaming/search/E2E seams, and never re-invoke exported `Test*` functions inside `t.Run` (use unexported helpers).
5. **Two-Worker Test-Author (`*_tests`) Execution & Blind-Spot Rules**:
   - **Never `t.Skip` on line 1**: Run the full fixture setup and production trigger FIRST so invalid fixtures or stale mocks fail immediately (and bug-fix tests prove reproduction of the old broken behavior); place `t.Skip("pending implementation in next worker")` ONLY immediately before the post-fix assertion(s).
   - **Production Seam Requirement**: Include at least **1 real-wiring test** that flows from the real public entrypoint through production glue/builders to the real exit boundary (avoid testing only isolated helpers).
   - **3 High-Yield Blind-Spot Checks**: Always cover (a) **principal/session switch isolation** (sign-out, principal change, permission downgrade never leaks cached drafts/state), (b) **in-flight async / cancel / duplicate-retry idempotency** (canceled request lease release, duplicate RPC retry, stale response arriving late), and (c) **real cross-boundary wire shapes** (Dapr RPC error-string transport losing Go `errors.Is` types, URL-encoded `:`/`/`, JSON `[]` vs `null`).
   - **Respect `*_impl`'s `writable_paths` Boundary**: Before asserting behavior that depends on an adjacent read-only package/layer outside the slice's `writable_paths`, verify that the read-only layer ALREADY implements the needed production hook; never author a blocking test that forces `*_impl` to edit read-only files.

## Pre-Submit 60-Second Self-QC Checklist

Before calling `sofa_complete_work`, verify all four:
- [ ] Every row in `plan.md`'s `## Old-Path Parity Table` has both a production caller and a test asserting it.
- [ ] At least one test exercises the **exact production constructor/wiring path** with realistic defaults (no hand-crafted shortcut bypassing production assembly) and checks serialized wire payloads across boundaries.
- [ ] Every applicable row of the 5-axis adversarial matrix above has a red-then-green regression case reproducing the real failure shape.
- [ ] `summary.md` lists exact `TestXxx` names under `## Rerun & Compat Tests` and exact `file:line` callers under `## Production Wiring`.
