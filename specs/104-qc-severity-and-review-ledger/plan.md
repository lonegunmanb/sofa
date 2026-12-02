# Implementation Plan — QC Severity and Review Ledger

**Input**: `specs/104-qc-severity-and-review-ledger/spec.md`
**Blueprint**: `docs/stage5/feature-qc-severity-and-review-ledger.md`

## 1. Technical Context

- **Language/runtime**: Go, module `github.com/lonegunmanb/sofa`
- **Domain**: pure QC ledger state, prompt composition, HCL decoding, deferred evaluation
- **Configuration**: `internal/worker/spec`, `internal/applyeval`, `internal/planner`
- **Persistence**: existing JSON `QCLedgerSnapshot` and `.sofaplan` archive codecs
- **Testing**: deterministic Tier 1 unit tests only; no new external dependencies

## 2. Constitution Check

| Principle | Gate | Evidence |
| --- | --- | --- |
| I — Spec-First | Active spec and plan precede production code | this directory |
| II — TDD | Every behavior has a failing test task before implementation | `tasks.md` |
| III — Pure core | Ledger and decoding remain deterministic and side-effect isolated | no process/network additions |
| IV — Runtime enforcement | Verdict and recovery gating live in host-owned ledger state | no prompt-trust gate |
| V — Traceability | New issue fields and negotiation entries persist across epochs | snapshot compatibility tests |
| VI — Golden reuse | Existing `WorkerBlock` and `golden` meta handling remain authoritative | no custom meta filtering |

Post-design re-check: **PASS**.

## 3. Design Decisions

1. Extend `QCLedger` rather than introduce a second ledger.
2. Normalize omitted input severity to `blocker` before IDs are allocated.
3. Validate the complete issue batch and complete restore snapshot before mutating state.
4. Return deep copies of issues so negotiation-history slices cannot be mutated by callers.
5. Compose recovery context only when `OpenBlockerIssuesSnapshot()` is non-empty; keep
   `initialPrompt` untouched otherwise.
6. Add `max_qc_negotiation_rounds` to the existing `qc` allowed-attribute map. Object-form
   `dynamic_worker.qc` already flows through the real `WorkerBlock` decoder and needs no
   parallel schema implementation.
7. Encode the field unconditionally in planner output and default it in apply evaluation
   when absent, preserving old archives.
8. Do not implement negotiation tools, state transitions, or tool locking.

## 4. Package Change Map

- `internal/session/qc_ledger.go`: severity, round, negotiation history, verdict rules,
  deterministic prompt history, snapshot normalization.
- `internal/session/protocol_tools.go`: severity schema and blocker-aware tool copy.
- `internal/worker/runner/worker_runner.go`: current-round update and recovered-blocker
  prompt injection.
- `internal/worker/spec/qc.go`: new constant, config field, allowed attribute, validation.
- `internal/worker/spec/deferred.go`: deferred QC default serialization.
- `internal/planner/export.go`: encode field in the `.sofaplan` worker QC object.
- `internal/applyeval/eval.go`: decode/default/validate field for restored plans.
- `docs/hcl-contract.md`: public schema and severity semantics.

`object_decode.go` and `object_source.go` are verified but expected to remain unchanged:
the object-form QC member is intentionally decoded through the same generated block and
real `WorkerBlock` path, which now accepts the new attribute.

## 5. TDD Sequence

1. Add failing ledger/severity/protocol tests.
2. Add failing HCL, object-form dynamic worker, planner, apply, and legacy archive tests.
3. Add failing recovery-injection tests.
4. Implement ledger and protocol behavior.
5. Implement schema and serialization behavior.
6. Implement recovery prompt injection and round tracking.
7. Refactor duplication and run formatting/vet/tests.

## 6. Complexity Tracking

| Risk | Mitigation |
| --- | --- |
| Partial batch mutation | Validate all inputs before allocating IDs |
| Aliased snapshot history | Deep-copy issue slices on read/write |
| Prompt changes without blockers | Store recovery text separately and append only under blocker condition |
| Object-form schema drift | Exercise the existing synthesized `WorkerBlock` path in tests |
| Old archive rejection | Apply-time decoder treats absent or null as default `10` |

## 7. Rollout

The change is additive and backward compatible. Existing issues default to blockers.
Existing archives omit the new field and load with a value of `10`. The next negotiation
slice may consume the ledger helpers but no runtime negotiation behavior is introduced here.
