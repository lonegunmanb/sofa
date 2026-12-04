# Implementation Plan: `merge` block `strategy` options

**Branch**: `main` | **Date**: 2026-12-04 | **Spec**: `specs/060f-merge-strategy-option/spec.md`

## Summary

Extend `merge.strategy` from `"rebase"`-only to `"rebase" | "merge" | "squash"`, validate the
value at Plan time, propagate it end-to-end, and implement the three Git integrations inside
`internal/git` behind a new `Adapter.IntegrateCandidate` capability. `RebaseCandidate` stays as
a thin `"rebase"` wrapper so existing callers and tests remain green.

## Technical Context

**Language/Version**: Go (repository `go.mod`)

**Primary Dependencies**: `hashicorp/hcl/v2`, `github.com/lonegunmanb/golden`, host `git` CLI;
no new dependency

**Storage**: Existing `.sofaplan` node config (`merge.strategy` already exported) and existing
MergeActor Durable Actor state (new optional ticket field)

**Testing**: Tier 1 unit tests (`go test ./...`) plus Tier 2 integration tests against a real
local bare repository (`//go:build integration`)

**Target Platform**: Host and distributed Dapr Actor parity through the existing interfaces

## Constitution Check

- **I. Spec-First**: spec, plan, research, data model, contracts, quickstart, and TDD tasks
  produced before production code. ✅
- **II. TDD**: failing tests precede each implementation step (schema → git adapter → runner →
  daemon → actor → run actor → docs). ✅
- **III. Pure core & real boundaries**: strategy normalization lives in a pure `internal/git`
  type; Git integration is verified against a real bare repo, not CLI mocks. ✅
- **IV. Runtime enforcement**: conflicts and gatekeepers are decided by exit codes/SHAs; no
  prompt-based gate is introduced. ✅
- **V. Parity & traceability**: the same normalized strategy reaches host and Dapr paths; the
  ticket persists it for audit. ✅
- **VI. Research-first & surgical sizing**: single attribute, single propagation chain, no
  re-implementation of `golden` decoding (`workerspec.OptionalKnownString`). ✅

## Project Structure

```
internal/merge/spec/schema.go            # value whitelist + error text
internal/planner/export.go               # unchanged export (test only)
internal/applyeval/eval.go               # unchanged normalization (test only)
internal/git/adapter.go                  # MergeStrategy + IntegrateCandidate
internal/git/cli.go                      # rebase/merge/squash implementations
internal/actor/merge/{types.go,actor.go} # ticket + dispatch propagation
internal/actor/run/run_actor.go          # enqueue propagation
internal/worker/daemon/daemon.go         # dispatch payload
internal/worker/runner/{types.go,merge_primitive.go}
docs/hcl-contract.md
```

## Phase Plan

1. **Schema** — whitelist three values; exact Plan-time error.
2. **Git boundary** — `MergeStrategy`/`NormalizeMergeStrategy` + `IntegrateCandidate`; Tier 2
   integration tests for all strategies and conflicts.
3. **Runner + daemon** — request field, normalization, dispatch, unchanged gatekeeper/push.
4. **Actors** — ticket field, dispatch propagation, Run actor enqueue propagation.
5. **Coverage + docs** — applyeval/planner assertions and `docs/hcl-contract.md`.

## Complexity Tracking

No architectural exceptions; no complexity budget consumed.
