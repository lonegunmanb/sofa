# Feature Specification: Claude Harness 2.1.x Tool Safety, Context Discovery, and Sub-Agent Isolation

**Feature Directory**: `specs/fix-issue92-claude-plugin/`

**Created**: 2026-12-17

**Status**: Implemented

**Input**: GitHub Issue #92 Parts A & C for `plugins/sofa-harness-claude`.

## User Scenarios & Testing

### User Story 1 - Claude Code 2.1.x tools are classified and gated correctly (Priority: P1)

As a QC read-only session operator, I need new Claude Code 2.1.x tools to be known to the plugin and denied when they can mutate workspace state, so read-only QC sessions cannot escape through worktrees, notebooks, PowerShell, scheduling, or workflow tools.

**Independent Test**: Open a read-only session and verify the 2.1.x mutating tools are rejected locally, PowerShell is classified as EXEC with a command preview, and only static read tools are categorized as READ.

**Acceptance Scenarios**:

1. **Given** a read-only session, **When** Claude requests `PowerShell`, `NotebookWrite`, `EnterWorktree`, `ExitWorktree`, `Workflow`, `CronCreate`, `CronDelete`, `ScheduleWakeup`, or `Monitor`, **Then** `_blocks_read_only` is true and `_on_pre_tool_use` denies locally without calling the host gate.
2. **Given** a `PowerShell` tool call, **When** it is classified, **Then** it maps to `TOOL_CATEGORY_EXEC` with `tool_input["command"]` as the truncated command preview.
3. **Given** an allow-list, **When** `select_tools()` runs, **Then** Claude Code 2.1.x built-ins are selectable while an explicit empty allow-list remains empty.
4. **Given** `WebFetch` and `WebSearch`, **When** classified, **Then** they are `TOOL_CATEGORY_READ`; polling tools (`BashOutput`, `TaskOutput`, `CronList`, `ListAgents`) are not classified as read tools.

### User Story 2 - Context limits are discovered from the connected CLI (Priority: P1)

As the host context-pressure controller, I need the plugin to discover the CLI's real context window and auto-compact threshold after connecting, while preserving explicit HCL limits and keeping host handoff ahead of CLI compaction.

**Independent Test**: Connect a session with no HCL context window, probe `get_context_usage()`, and verify context pressure becomes known; then configure an HCL compact limit and verify the effective limit is the minimum of the configured and CLI-reported thresholds.

**Acceptance Scenarios**:

1. **Given** no HCL context window is configured and `get_context_usage()` returns positive `rawMaxTokens`/`maxTokens` and `autoCompactThreshold`, **When** the first turn connects, **Then** the session caches the probe and reports a known `ContextPressure` using the discovered values.
2. **Given** HCL `auto_compact_token_limit` is configured and the CLI reports a smaller positive `autoCompactThreshold`, **When** the first turn connects, **Then** `effective_auto_compact_limit` becomes `min(configured_limit, autoCompactThreshold)`.
3. **Given** `get_context_usage()` times out after 5 seconds, raises, or returns non-positive values, **When** the first turn runs, **Then** the probe is ignored silently, the turn still executes, and the probe is not retried every turn.
4. **Given** `resolve_claude_compact_limits()`, **When** called directly, **Then** its pure-function precedence contract and environment injection remain unchanged.

### User Story 3 - Sub-agent read-only tools do not consume parent budgets (Priority: P1)

As the host tool-quota and checkpoint controller, I need read-only sub-agent tool calls to be handled locally so they cannot drain the parent's read bucket, deadlock on checkpoint state, or steal a parent `Read` reservation during fallback reconciliation.

**Independent Test**: Invoke pre/post/failure hooks with an `agent_id` for `Read`, and stream a sub-agent `Read` tool use/result; verify no host pre/post callbacks run and no `TOOL_EXECUTION_COMPLETE` event is emitted for the skipped sub-agent read.

**Acceptance Scenarios**:

1. **Given** a sub-agent (`agent_id` non-empty) calls a `READ_TOOL_NAMES` tool, **When** `_on_pre_tool_use` runs, **Then** it allows locally without calling `callbacks.pre_tool_use`.
2. **Given** a sub-agent read call reaches `_on_post_tool_use` or `_on_post_tool_use_failure`, **Then** `callbacks.post_tool_use` is not called and no complete event is emitted.
3. **Given** the event consumer receives a sub-agent (`parent_tool_use_id is not None`) read tool use and result, **Then** no `TOOL_EXECUTION_COMPLETE` is emitted for that call while parent read completes still emit normally.
4. **Given** a read-only session, **When** a sub-agent requests a mutating tool, **Then** read-only denial still applies; in normal sessions sub-agent WRITE/EXEC/UNSPECIFIED calls still route through host gates.

## Requirements

### Functional Requirements

- **FR-001**: `PowerShell` MUST classify as `TOOL_CATEGORY_EXEC`, extracting `tool_input["command"]` and bounding it to `COMMAND_PREVIEW_MAX_CHARS`.
- **FR-002**: `READ_ONLY_DENIED_TOOLS` and `_blocks_read_only` MUST deny `PowerShell`, `NotebookWrite`, `EnterWorktree`, `ExitWorktree`, `Workflow`, `CronCreate`, `CronDelete`, `ScheduleWakeup`, and `Monitor`.
- **FR-003**: `BUILTIN_TOOL_NAMES` MUST include Claude Code 2.1.x built-in tools while preserving `select_tools()` intersection semantics.
- **FR-004**: `READ_TOOL_NAMES` MUST include only static read tools, adding `WebFetch` and `WebSearch` and excluding polling/live tools.
- **FR-005**: `resolve_claude_compact_limits()` MUST remain a pure function with unchanged behavior.
- **FR-006**: After the first-turn client connection, the session MUST probe `get_context_usage()` with a 5-second timeout, silently ignore failures/non-positive values, and cache the outcome.
- **FR-007**: When no HCL context window is configured, discovered `rawMaxTokens`/`maxTokens` and `autoCompactThreshold` MUST populate `reported_window_tokens` and `effective_auto_compact_limit`.
- **FR-008**: When HCL `auto_compact_token_limit` is configured and a positive CLI `autoCompactThreshold` is discovered, `effective_auto_compact_limit` MUST be `min(configured_limit, autoCompactThreshold)`.
- **FR-009**: Sub-agent (`agent_id`) calls to `READ_TOOL_NAMES` MUST bypass host pre/post callbacks, while sub-agent mutating/exec/unspecified calls remain host-gated and read-only denials remain enforced.
- **FR-010**: The event consumer MUST NOT emit `TOOL_EXECUTION_COMPLETE` for skipped sub-agent read-only calls (`parent_tool_use_id is not None`).

## Success Criteria

- **SC-001**: All existing and new `plugins/sofa-harness-claude` unit tests pass with `uv run pytest -q`.
- **SC-002**: Read-only QC tests prove every new mutating 2.1.x tool is locally denied and never reaches the host pre-tool gate.
- **SC-003**: Context discovery tests prove unconfigured discovery, configured-threshold minimization, timeout/exception fallback, and single-probe caching.
- **SC-004**: Sub-agent tests prove zero host read-bucket/post callbacks and zero completion events for skipped sub-agent reads while other calls stay gated.

## Assumptions

- The shared `nib/session` changes for Issue #92 are already present upstream and out of scope here.
- Only `plugins/sofa-harness-claude/**` and `specs/fix-issue92-claude-plugin/**` may be modified.
