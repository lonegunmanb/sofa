# Issue 97: Codex in-flight lifecycle and handoff gates

## Goal

Eliminate stale non-host reservations and notification ordering races without
timeouts or watchdog-based cleanup, and make post-checkpoint handoff denial
deterministic.

## Requirements

1. Codex notifications carry a monotonically increasing stdout-order sequence.
   When a main-thread reasoning or agent-message item starts, approved tool
   calls from an earlier sequence that never started are released exactly once.
   Only shell, apply-patch, web-search, and `mcp__*` families qualify.
2. A host-tool invocation drains already-buffered Codex notifications before
   waiting for pending PostToolUse acknowledgements, without deadlocking the
   notification loop.
3. Item-started and output-delta lifecycle binding is race-free. Retroactive
   unmatched-start binding is exact or uniquely family-based, settled aliases
   cannot fall through, and command-execution family aliases match the hook
   bridge.
4. Once the handoff checkpoint is persisted, every non-exempt pre-tool and
   host-tool call is denied with the ready denial reason. Handoff completion
   rejection includes deterministic active host and non-host diagnostics.
5. Existing event-fallback behavior and turn-end cleanup remain unchanged.

## Acceptance

The eight named acceptance tests requested by Issue 97 pass under the Codex
race-enabled package test suite and the repository Go quality gate passes.
