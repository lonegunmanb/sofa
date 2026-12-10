# Spec — Slice 166: REST / MCP / CLI remove pause `mode`, add `grace_seconds` / `immediate`

Binding blueprint: `docs/stage10/166-api-mcp-cli-remove-pause-mode-add-grace.md`
Parent design: `docs/stage10/cooperative-pause-design.md` (D1, D12, §7)
Prerequisites: slices `163`–`165` (`PauseRunReq{Reason, GraceSeconds, Immediate}` and
`ResumeRunResp.Queued` already exist).

## 1. Goal

Replace the legacy `mode` pause surface with two explicit entries everywhere:

- **Pause**: cooperative, optional positive `grace_seconds`; omitted means no forced termination.
- **Pause Immediate**: `immediate=true`, mutually exclusive with `grace_seconds`.

The change covers REST, MCP, CLI, foreground `sofa apply` Ctrl+C, queued-resume visibility, and the
contract documentation. Legacy `mode` callers must receive an explicit error; no compatibility shim
is retained.

## 2. Functional requirements

- **FR-1 REST**: `POST /api/v1/runs/{run_id}/pause` accepts optional
  `{"reason","grace_seconds","immediate"}` plus query `grace_seconds` / `immediate`; query wins over
  body. A present `mode` query or body field is rejected with
  `pause mode is no longer supported; use grace_seconds or immediate`. Grace must be positive;
  `immediate=true` with grace is
  `immediate and grace_seconds are mutually exclusive`. Malformed query values use
  `invalid grace_seconds %q` / `invalid immediate %q`. Unknown JSON fields use
  `invalid json body: <decoder error>`.
- **FR-2 Resume response**: REST, MCP, and CLI expose `ResumeRunResp.Queued`; CLI prints
  `Resume queued: run %s is still pausing and will resume automatically once paused` after the
  normal resume line when queued.
- **FR-3 MCP**: `RunLifecycleQuery` replaces `Mode` with `GraceSeconds *int` and `Immediate bool`;
  `RunLifecycleResult` gains `Queued bool` (`json:"queued,omitempty"`). `sofa_pause_run` uses a
  dedicated `pauseRunIn` (no `NoWait`, no `mode`) and publishes the exact blueprint description.
  Zero/negative grace, and immediate+grace, are invalid params. Legacy `mode` is rejected by the
  SDK schema (`IsError:true`, Go error nil).
- **FR-4 CLI**: `sofa pause <run_id>` removes `--mode` and its query parameter, adds
  `--grace <duration>` and `--immediate`, sends `{}` when neither is set, floors sub-second grace,
  and reports non-positive or floored-to-zero grace as a usage error without sending a request.
- **FR-5 Foreground Ctrl+C**: `sofa apply` sends an ordinary pause (`{}`, no query) and exits `130`
  without waiting for the run to settle; the success notice states that active sessions must hand
  in their work.
- **FR-6 Documentation**: `docs/architecture-contract.md`, `README.md`, and `readme-en.md`
  describe only Pause / Pause Immediate and queued resume.

## 3. Forbidden areas

- No `mode` compatibility or silent conversion.
- No production edits under `internal/actor/**`, `web/**`, `CachingBackend` logic,
  `contracts/actors/**`, `internal/actor/gen/{merge,registry}/**`, `verification/tla/**`, or
  `wontonsched/**`.
- No test deletion or weakening.

## 4. Acceptance

- New Tier 1 tests pin every REST / MCP / CLI case in blueprint §3.7.
- Existing lifecycle, apply-interrupt, cache, and UI-demo tests are migrated to the new contract.
- `go run ./scripts/check-go-quality.go` passes.
- The residual-`mode` scan (excluding stage/spec history) is empty, and the forbidden-area diff
  audit is empty.
