# Plan: Anonymous non-host reservation leak (Issue #54)

**Feature Directory**: `specs/fix-issue54-inflight-nonhost-leak/`

## Approach

1. **Go Red tests** (`internal/session/issue54_inflight_test.go`): reproduce the mismatch leak and the
   nil-quota panic, then assert real `sofa_complete_work` / `sofa_qc_submit_verdict` handlers are no
   longer blocked after the anonymous call completes.
2. **Go Green** (`internal/session/gates.go`): make `correlationKey` return empty when `ToolCallID`
   is empty, ignoring `HookCallID`; guard the anonymous `PostToolUse` quota probe with
   `g.quota != nil`.
3. **Python Red tests** (`plugins/sofa-harness-claude/tests/test_sdk_backend.py`): assert read-only
   `PreToolUse` denies before the host callback, and that `_allow_after_pre_hook` reports a failed
   post-tool use for an already registered call.
4. **Python Green** (`sdk_backend.py`): track host-registered tool calls per tool name, release the
   matching reservation from `_allow_after_pre_hook` when it denies, and forget entries when normal
   post hooks report completion.
5. **Verification**: `gofmt`, targeted Go tests, `go vet ./...`, `go test ./... -count=1`, the quality
   script, `py_compile`, and pytest when the environment provides it.

## Constitution Check

- **I. Spec-First Delivery**: this spec/plan/tasks set precedes production changes. PASS.
- **II. Strict TDD**: Red tests are written and observed failing before the fixes. PASS.
- **III. Pure Core & Real-Dependency Boundaries**: the gate fix stays inside the pure session core;
  the plugin fix stays inside the plugin boundary. PASS.
- **IV. Runtime Enforcement Over Prompt Trust**: counters are corrected in runtime code, not prompts.
  PASS.
- **V. Parity & Traceability**: both Work and QC handoff paths are covered. PASS.
- **VI. Research-First & Surgical Sizing**: root causes were inspected in the gate and plugin code;
  the change is limited to two modules plus tests. PASS.

## Complexity Tracking

No constitutional exceptions are required.
