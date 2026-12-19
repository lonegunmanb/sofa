# Slice 239 — Tasks (TDD)

- [x] T1 (red) Add `#97` Incident A repro in `nib/session/context_handoff_test.go`: orphan `apply_patch` (no STREAM_START, no PostToolUse) + `MODEL_STEP_STARTED` + single `sofa_checkpoint` -> Flush reclaim -> immediate preempt/rotation.
- [x] T2 (red) Add advisory preservation test in `nib/session/gates_read_budget_test.go` for `!SupportsPostToolContext && EffectiveInline()`.
- [x] T3 (red) Add dual-channel single-charge & PERMISSION escalation rollback test in `nib/session/gates_read_budget_test.go`.
- [x] T4 (red) Add QC `ReadOnlyExecAllow` go test allow / WRITE & unknown deny test in `nib/session/issues92_94_budget_test.go`.
- [x] T5 (red) Add runner five-phase capability/flush/event wiring test in `nib/session/preempt_turn_test.go`.
- [x] T6 (green) Implement single-settlement/escalation rollback, advisory preservation, post-checkpoint deny text & immediate preempt in `nib/session/gates_read_budget.go` (+ minimal supporting edits).
- [x] T7 (green) Implement five-phase session binding (`BuiltinTools`, `HostToolNamespace`, `FlushHook`, `ReadOnlyExecAllow`) and real-time event forwarding in `nib/session/runner.go`.
- [x] T8 Run targeted tests, `-race` suites, nibboundary, hookspurity and `scripts/check-go-quality.go`; fix regressions.
- [x] T9 Tick tasks, write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
- [x] T10 (QC-001 rework, red -> green) Add missing-ID cross-channel PERMISSION escalation rollback + ambiguity fail-closed + allowed escalation merge tests in `nib/session/gates_read_budget_test.go`; implement `escalationExistingSlotLocked`, `preToolExistingSlot` fallback, and `addPreToolSlot` merge preserving original category.
- [x] T11 (QC-002 rework, red -> green) Add work/QC/Arbitrator production-wired anonymous stream-completion-before-PostToolUse + reverse/duplicate/native-ID control tests in `nib/session/gates_read_budget_test.go`; implement `completedSubjectSlotLocked` fallback in `completeTool` so settlement happens exactly once.
