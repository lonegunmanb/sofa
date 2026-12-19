# Slice 235 — TurnGate Pure Domain Classification & Subject Matching

## Goal

Create the lock-free, pure functional domain package `nib/session/gen/turngate/domain`
protected by `cmd/hookspurity` (`HP001`-`HP005`) with zero `"sofa_*"` tool-name
hardcoding. It provides the deterministic policy/state primitives consumed by the
generated TurnGate machine and the later `nib/session` cutover:

- Strict category merge (`WRITE > EXEC > UNSPECIFIED > READ > META`), manifest
  lookup for builtins/host tools/MCP whitelist, graded `ReadOnlyExecMode`
  (`ReadOnlyExecAllow`, `ReadOnlyExecDeny`, `ReadOnlyExecPureReadOnly`),
  subagent bucket rules, and generic host-tool barrier policy.
- Three-tier cross-channel correlation:
  - Tier-1 `tool_call_id` short-circuit before any argument parsing.
  - Tier-2 `(EffectiveCategory, CanonicalToolFamily, PrimarySubjectKey)` matching
    with `string`/`[]string` shell unwrapping, patch/path normalization relative
    to `workDir`, `web_search`/MCP subjects, `ModifiedArgumentsJson` dual binding,
    and unique same-family fallback only for empty-subject `STREAM_START`.
  - Tier-3 no cross-argument slot stealing; unmatched completion frames are ignored.
- Four-condition orphan reclamation after `FlushAck`:
  `Approved && ExpectsStreamStart && !StreamStarted && ApprovedStep < ModelStepSeq`.
- Dual-channel escalation denial rolls back pre-deducted read-only quota.
- Bounded `META` draft exemption, single-consumption `pendingAdvisoryContext`,
  preservation when `!SupportsPostToolContext`, and generic post-checkpoint
  `HANDOFF_DRAINING` guidance.

## Non-Goals / Forbidden Scope

- Do not modify `nib/session/gates.go` (cutover is slice 238).
- No `sync`, goroutines, channels, wall clock, randomness, I/O, `context`, `os`,
  `reflect`, `net`, or `time.Now` in the domain package.
- No package-level mutable variables.
- No `"sofa_*"` literal names; host-tool barrier decisions are driven solely by
  `HostToolSpec.RequiresNonHostDrain`.

## Acceptance

- `go test -race -count=1 ./nib/session/gen/turngate/domain/...` passes.
- `go run ./cmd/hookspurity ./nib/session/gen/turngate/domain/...` reports zero alerts.
- `golangci-lint run ./nib/session/gen/turngate/domain/...` passes (`funlen <= 80`,
  `gocognit <= 30`).
- `go run ./cmd/nibboundary ./nib/...` passes.
