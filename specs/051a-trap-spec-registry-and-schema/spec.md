# Feature Specification — Slice 051a: `trap` spec registry and flat schema

**Feature**: `specs/051a-trap-spec-registry-and-schema/`
**Blueprint authority**: `docs/stage5/051-trap-schema-and-human-timer-traps.md` §1, §2, §3.1, §4;
`docs/stage5/052-trap-polling-probe-and-github-pr.md` §3.2–§3.3 (schema/defaults/enums only);
`docs/stage5/053-remove-legacy-human-approval-and-webui-trap-cards.md` (human card semantics).
**Status**: schema/decoding third of parent slice `051`. Runtime (AfterChain, Dapr reminders,
rework counters, applyeval trap steps), planner registration/defaults/ancestry validation and
REST/WebUI work belong to `051b`/`051c`/`051d`.

## 1. User scenarios

### US-1 — Plan a human decision gate
An operator writes `trap "human" "review"` with a `prompt`, one or more `option` blocks and a
`pass_on` list. At plan time the block validates its declarative surface, snapshots every option
(`id`, `label`, `require_feedback`) and the parsed `pass_on` list, and publishes an addressable
`trap.human.review` object whose `outcome`/`feedback` stay unknown until a human answers.

### US-2 — Plan a timer gate
An operator writes `trap "timer" "bake" { duration = "10m" }`. The block parses and validates the
positive Go duration and publishes `trap.timer.bake` with an unknown `completed_at`. `pass_on`,
`option`, `rework`, `prompt` and `artifacts` are rejected for timers.

### US-3 — Plan a polling probe (schema pre-registration)
An operator writes `trap "probe" "ci"` with a tool id, optional sandbox/input/env refs, a required
`pass_on` and an optional `rework`. `poll_interval` defaults to `1m`. Tool registry resolution and
execution are deliberately deferred to `051b`/`052`; this slice only freezes the declarative
surface and the published `trap.probe.ci` shape.

### US-4 — Plan a GitHub PR gate (schema pre-registration)
An operator writes `trap "github_pr" "merge"` referencing a `source` block and a positive integer
`pr_number` (or a plan-unknown number produced by an action). `pass_on` is restricted to
`merged`/`approved`/`checks_passed`; `rework.on` to `changes_requested`/`checks_failed`;
`checks_fail_fast` defaults to `false`.

### US-5 — Rework routing is declarable without runtime
`rework "<name>"` declares `on`, an optional `target` and `max_reworks` (default `5`). `target`
accepts `caller` (implicit or explicit) and `worker.<name>` / `worker.<name>[<key>]` written either
as quoted strings or as traversals. Any other target is rejected. Ancestry validation is a
planner concern (`ValidateWorkerFallbackTargets`) and is out of scope here.

### US-6 — Plan export and display keep trap nodes
A planned trap node kind `trap` is accepted by `internal/plan`, survives `Marshal`/`Unmarshal`, and
its display view strips internal `*_expr` attributes while keeping user-visible attributes.

## 2. Functional requirements

- **FR-1** Package `internal/trap/spec` registers exactly four address-length-3 block types under
  `BlockType() == "trap"`: `human`, `timer`, `probe`, `github_pr`, in that order, idempotently.
- **FR-2** Every trap block implements `golden.Valuable` (`Values()`) and must **never** implement
  `Value() cty.Value`, so golden publishes `trap.<type>.<name>` instead of `trap.<name>`.
- **FR-3** The flat declarative surface is enforced with per-type attribute/nested-block
  allowlists; golden meta attributes (`for_each`, `depends_on`) and meta blocks (`precondition`,
  `dynamic`) are always allowed and never re-implemented.
- **FR-4** `config {}` and `enabled` are forbidden for all four types.
- **FR-5** `human` requires `prompt` and at least one `option`; `pass_on` is required, non-empty and
  every entry (plus every `rework.on` entry) must be a declared option id.
- **FR-6** `timer` requires `duration` and forbids `pass_on`, `option` and `rework`.
- **FR-7** `probe` requires `tool` and `pass_on`; `poll_interval` defaults to `1m`; `pass_on` has no
  enum; `sandbox` must reference a `sandbox` block; `env_refs` keys/values must be valid env names.
- **FR-8** `github_pr` requires `source` and `pr_number`; enforces its `pass_on`/`rework.on` enums;
  `checks_fail_fast` defaults to `false`; a plan-unknown number is tolerated.
- **FR-9** `rework` names are unique per trap; `on` is a required non-empty string list disjoint
  from `pass_on`; `target` normalizes to `caller`; `max_reworks` is a positive integer defaulting
  to `5`.
- **FR-10** All durations are positive Go durations parsed with `time.ParseDuration`.
- **FR-11** `TrapConfig` is a defensive snapshot: `Clone()` deep-copies slices/maps/duration
  pointers and `TrapConfig()` returns a clone.
- **FR-12** `TrapConfig.Value()` publishes exactly `address, kind, type, name` plus the per-type
  runtime-only unknown fields; `*_expr` fields are never published.
- **FR-13** `internal/plan` accepts node kind `trap` and strips `prompt_expr`, `bind_sha_expr`,
  `artifacts_expr`, `input_expr`, `source_expr`, `pr_number_expr` from display only.
- **FR-14** A `dynamic`-expanded `option` / `rework` block may identify itself with an `id` /
  `name` argument because golden expansion drops nested block labels; declaring both a label and the
  argument is rejected.
- **FR-15** No dependency is added; no file outside `internal/trap/spec`, `internal/plan` and this
  spec directory is modified.

## 3. Key entities

- `TrapConfig` — decoded plan-time snapshot of one trap block.
- `ReworkConfig` — decoded `rework` nested block.
- `TrapOption` — decoded `option` nested block.
- Published trap value — the `cty` object under `trap.<type>.<name>`.

## 4. Out of scope

AfterChain `ARMED`/`WAITING_HUMAN`, Dapr reminders, rework counters, applyeval trap steps,
planner `trapspec.Register()`, sandbox default derivation (`0/1/>=2`), `ValidateWorkerFallbackTargets`
ancestry checks, REST/WebUI cards.

## 5. Acceptance

1. Every scenario above is covered by a unit test in `internal/trap/spec/schema_test.go`.
2. Every frozen diagnostic in `contracts/trap-block.md` is asserted with `require.ErrorContains`.
3. `internal/plan` accepts `trap` and round-trips/display-strips it.
4. `gofmt -l .`, `go vet ./...` and `go test ./... -count=1` pass.
