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

## Pre-Submit 60-Second Self-QC Checklist

Before calling `sofa_complete_work`, verify all four:
- [ ] Every row in `plan.md`'s `## Old-Path Parity Table` has both a production caller and a test asserting it.
- [ ] At least one test exercises the **exact production constructor/wiring path** with realistic defaults (no hand-crafted shortcut bypassing production assembly) and checks serialized wire payloads across boundaries.
- [ ] Every applicable row of the 5-axis adversarial matrix above has a red-then-green regression case reproducing the real failure shape.
- [ ] `summary.md` lists exact `TestXxx` names under `## Rerun & Compat Tests` and exact `file:line` callers under `## Production Wiring`.
