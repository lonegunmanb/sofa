# Slice 238 Tasks

- [x] T001 Read slice 238 blueprint and stage 14 design/iron rules.
- [x] T002 Create `nib/session/turn_gate_adapter.go` wrapping `TurnGateActor`, `TurnGateEffects`, `BuiltinTools`/host tool manifest, `ReadOnlyExecMode`, `FlushHook`, and barrier policy mapping.
- [x] T003 Refactor `nib/session/gates.go`: add `BuiltinTools`, `ReadOnlyExecMode`, `FlushHook`; remove hand-written in-flight ledger maps; route `PreToolUse`/`PostToolUse`/stream/host tools through adapter.
- [x] T004 Annotate `nib/session/protocol_tools.go` host tools with generic `RequiresNonHostDrain` metadata.
- [x] T005 Add transitional legacy v1 default tool table and v2 strict manifest enforcement (unregistered deny under read-only).
- [x] T006 Add tests in `issues92_94_gates_test.go` (v2 unknown tool deny, dual-observer HOOK→PERM WRITE flip block, graded ReadOnlyExecMode, non-barrier vs barrier host tools).
- [x] T007 Update `issue74_reconcile_test.go` and `issue82_orphaned_tool_output_test.go` for orphan reclaim via Flush + MODEL_STEP_STARTED while concurrent tools remain blocked.
- [x] T008 Run `gofmt`, `go test ./nib/session/...`, `-race`, reverse-dependency tests, `golangci-lint`, `hookspurity`, `nibboundary`.
- [x] T009 Write `/.sofa/artifacts/summary.md` with Production Wiring and Rerun & Compat Tests.
