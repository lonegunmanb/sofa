# Feature Specification — Slice 048d: actor three-segment references and host-sandbox preflight

**Feature directory**: `specs/048d-actor-three-segment-refs-and-preflight/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §3.1 (three-segment addressing), §4 (tests)
**Predecessor**: `specs/048a-action-spec-registry-and-decoding/` (`action.<type>.<name>`, `sandbox` reference on `action "tool"`, error catalogue)
**Follow-ups**: 048b (tool IO validation / sandbox defaults), 048c (`applyeval` addressing), 048e/048f (`after`), 049 (runtime), 048g (`docs/hcl-contract.md`)

## 1. Summary

Stage 5 introduces two-label blocks addressed by three segments (`action.<type>.<name>`, with
`trap.<type>.<name>` reserved for Stage 8). Slice 048a already plans these nodes. This slice
teaches the **actor-side reference extractors** to recognise the three-segment form and proves
that `sofa server` Preflight / `runtime == "host"` handling covers a `sandbox` that is only
referenced by an `action "tool"` node.

It is a single-purpose slice:

- the expression-ref extractor (used by merge candidate streaming) must stop collapsing
  `action.github_pr.upsert_pr` to `action.github_pr`;
- the plan-ref extractor (used by Preflight required host keys) must surface an action node's
  own `env_refs`, plus the resources it reaches through `tool_id` and `sandbox`;
- the host-sandbox run guard must reject a plan whose only `host` sandbox is reached from an
  action, in the root plan and inside a nested module.

## 2. User stories

### US1 — Expression block references keep the type label

**As** the run actor **I want** a traversal such as `action.github_pr.upsert_pr.url` to resolve
to the block address `action.github_pr.upsert_pr` **so that** merge candidate ordering and
dependency previews match the plan's node addresses.

**Acceptance**
- `action.<type>.<name><rest>` extracts `action.<type>.<name>`; a trailing index
  (`action.tool.list_files["k"].result`) is ignored, not rejected.
- `trap.<type>.<name>` is extracted by the same rule even though no `trap` block exists yet.
- Every other root keeps the existing two-segment behaviour byte-for-byte
  (`source.repo.url` → `source.repo`, `sandbox.dev` → `sandbox.dev`).
- First-appearance ordering, `seen` de-duplication and in-place `local.*` expansion are
  preserved.

### US2 — Plan references include everything an action reaches

**As** `sofa server` Preflight **I want** the required host environment keys of a plan to
include the keys an action needs **so that** a run is rejected before dispatch when a secret is
missing.

**Acceptance**
- An action node's own `env_refs` values are surfaced by `ExtractNodeEnvRefs` and
  `ExtractPlanEnvRefs`.
- The `go_tool` / `external_tool` resolved from `tool_id` is followed; an `external_tool`'s
  `env_refs` are surfaced and a `go_tool`'s (absent) refs contribute nothing.
- The `sandbox` reference object's `address` is resolved; sandboxes expose no env refs today, so
  following it is side-effect free but must not error or drop the action's own refs.
- `referencedBlockAddress` produces `action.<type>.<name>` / `trap.<type>.<name>` for the whole
  traversal grammar while existing kinds are unchanged.
- Minimal plans that only wire `NodeSpec.Dependencies` keep working through the same fallback
  used by `collectWorkerRefs`.

### US3 — The host-sandbox guard covers action-referenced sandboxes

**As** an operator **I want** `sofa server` to reject a non-dev run whose `host` sandbox is only
referenced through an `action "tool"` **so that** the single-node host-execution invariant
cannot be bypassed by moving the reference into an action.

**Acceptance**
- A root-plan `sandbox "dev" { runtime = "host" }` reached by
  `action "tool" "list" { tool = go_tool.x.id sandbox = sandbox.dev }` returns the existing 422
  `sandbox runtime "host" is only allowed in single-node "sofa server --dev" mode` outside dev
  mode, with zero `StartRun` calls.
- The same holds when the sandbox and action live in a nested `module` (recursion covered).
- The guard is a pure scan of every `sandbox` node today, so this slice is expected to be
  test-only; `handlers.go` changes only if a test fails for a genuine production reason.

## 3. Reference grammar (frozen)

```
blockRef := root "." attr ( "." attr )?          # two or three segments
root ∈ {action, trap}  =>  requires exactly two attribute segments after root
root ∉ {action, trap}  =>  keeps the historical single attribute segment
```

- Three-segment roots **require** `traversal[1]` and `traversal[2]` to both be
  `hcl.TraverseAttr`. A traversal shorter than three segments for these roots is ignored by
  the extractor (it cannot denote a block).
- Steps after the name segment (indices such as `["k"]`, or output attributes) are ignored when
  forming the block address.
- The rule is duplicated between `internal/actor/run` and `internal/actor/config` (two
  packages) deliberately; no new shared package is introduced.

## 4. Error / behaviour catalogue

No new user-facing diagnostics. The change is additive to reference extraction:

| # | Condition | Behaviour |
|---|-----------|-----------|
| R1 | `action.<type>.<name>.<attr>` in an expression | block ref `action.<type>.<name>` |
| R2 | `action.<type>.<name>["k"].<attr>` | block ref `action.<type>.<name>` (index ignored) |
| R3 | `trap.<type>.<name>` | block ref `trap.<type>.<name>` |
| R4 | `action.<type>` (two segments) | ignored by the extractor |
| R5 | `source.repo.url` | `source.repo` (unchanged) |
| R6 | action with `env_refs` | values surfaced as required host keys |
| R7 | action with `tool_id` → external tool | external tool `env_refs` surfaced |
| R8 | action with `sandbox` ref | sandbox resolved, no env refs added |

## 5. Out of scope

- `after = [...]` static validation and `trap` block decoding/schema → 048e/048f, 051
- worker / merge / dynamic_worker reference changes
- `docs/hcl-contract.md` → 048g
- planner / applyeval three-segment evaluation → 048a / 048c
- `internal/action/spec`, `internal/planner`, `internal/applyeval`, `internal/plan`

## 6. Success criteria

1. `internal/actor/run` expression extraction returns `action.<type>.<name>` for three-segment
   roots, unchanged for all others.
2. `internal/actor/config` plan extraction follows `tool_id` and `sandbox` and surfaces action
   `env_refs`.
3. `sofa server` rejects non-dev runs whose host sandbox is only reached via an action, in root
   and nested modules.
4. `gofmt -l .` prints nothing; `go vet ./...` and `go test ./... -count=1` are green.