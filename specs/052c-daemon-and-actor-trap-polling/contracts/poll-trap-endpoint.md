# Contract — `poll_trap` daemon endpoint

Package `internal/worker/daemon`. Route name: `poll_trap` (POST, Dapr service invocation).

## Go types

```go
type PollTrapRequest struct {
	ProcessID   string `json:"process_id,omitempty"`
	RunID       string `json:"run_id"`
	HostNodeAddr string `json:"host_node_addr,omitempty"`
	Epoch       uint64 `json:"epoch,omitempty"`
	StepIndex   int    `json:"step_index"`

	Address  string `json:"address"`
	TrapType string `json:"trap_type"`
	TrapName string `json:"trap_name"`

	// probe
	ToolID         string               `json:"tool_id,omitempty"`
	Tool           plan.ToolSpec        `json:"tool,omitempty"`
	SandboxAddress string               `json:"sandbox_address,omitempty"`
	Sandbox        sandboxspec.SandboxConfig `json:"sandbox,omitempty"`
	SandboxRef     ActionWireValue      `json:"sandbox_ref"`
	Input          ActionWireValue      `json:"input"`
	EnvRefs        map[string]string    `json:"env_refs,omitempty"`

	// github_pr
	Source         ActionWireValue `json:"source"`
	PRNumber       ActionWireValue `json:"pr_number"`
	ChecksFailFast bool            `json:"checks_fail_fast,omitempty"`

	// shared
	PassOn            []string               `json:"pass_on,omitempty"`
	Reworks           []trapspec.ReworkConfig `json:"reworks,omitempty"`
	TimeoutNanos      *int64                 `json:"timeout_nanos,omitempty"`
	PollIntervalNanos *int64                 `json:"poll_interval_nanos,omitempty"`
	ExpectedHeadSHA   string                 `json:"expected_head_sha,omitempty"`
	Caller            *ActionWireValue       `json:"caller,omitempty"`

	BundleDir    string   `json:"bundle_dir,omitempty"`
	ImportsDir   string   `json:"imports_dir,omitempty"`
	WorkspaceDir string   `json:"workspace_dir,omitempty"`
	SkillDirs    []string `json:"skill_dirs,omitempty"`

	NowNanos *int64 `json:"now_nanos,omitempty"`
}

type PollTrapResponse struct {
	ProcessID    string `json:"process_id"`
	RunID        string `json:"run_id"`
	HostNodeAddr string `json:"host_node_addr,omitempty"`
	Epoch        uint64 `json:"epoch,omitempty"`
	StepIndex    int    `json:"step_index"`

	Accepted bool            `json:"accepted"`
	State    string          `json:"state"`
	Output   ActionWireValue `json:"output"`

	Summary      string            `json:"summary,omitempty"`
	ReworkName   string            `json:"rework_name,omitempty"`
	ReworkOn     string            `json:"rework_on,omitempty"`
	LastObserved string            `json:"last_observed,omitempty"`
	Details      map[string]string `json:"details,omitempty"`

	UpdatedURL    string `json:"updated_url,omitempty"`
	UpdatedBranch string `json:"updated_branch,omitempty"`
	UpdatedSHA    string `json:"updated_sha,omitempty"`

	ExpectedHeadSHA   string `json:"expected_head_sha,omitempty"`
	ArmedAtUnixNano   int64  `json:"armed_at_unix_nano,omitempty"`
	PolledAtUnixNano  int64  `json:"polled_at_unix_nano,omitempty"`
}
```

`SourceCredential` entries travel in the same map shape used by `ExecuteAction`
(`SourceCredential{TokenRef, SSHKeyRef}`).

The wire keys are frozen: `timeout_nanos`, `poll_interval_nanos`, and `step_index` (which is
**always** serialized, including `0`, because the actor fences replies on it). A literal-JSON
test in `daemon_test.go` asserts these keys instead of round-tripping the Go structs, so the
actor and the daemon cannot drift apart silently.

## Entry point

```go
func (d *WorkerDaemon) PollTrap(ctx context.Context, req PollTrapRequest) (PollTrapResponse, error)
```

Registered as `"poll_trap"` in `RegisterHandlers` via a single `d.pollTrapHandler` adapter that
JSON-decodes into `PollTrapRequest` and JSON-encodes `PollTrapResponse`.

## Validation order (deterministic, before any I/O)

1. `req.RunID == ""` → `daemon: poll_trap requires run_id`
2. `req.ProcessID != d.processID` → reuse `ExecuteAction` ownership wording:
   `daemon: poll_trap process_id mismatch: expected %q, active %q`
3. `req.Address == ""` or `req.TrapName == ""` → `daemon: poll_trap requires address and trap_name`
4. `req.TrapType` not in `{probe, github_pr}` →
   `daemon: unsupported trap type %q for poll_trap`
5. probe: missing `ToolID`/`Tool`/`SandboxAddress` → `daemon: poll_trap probe requires tool and sandbox`;
   and if `!d.opts.DevMode && req.Sandbox.Runtime == sandboxspec.HostRuntime` →
   `daemon: trap %q with sandbox %q is only allowed in single-node "sofa server --dev" mode`
6. github_pr: `PRNumber` decode is empty/`Unknown`/non-positive →
   `daemon: poll_trap github_pr requires a positive pr_number`

## Behavior

- Builds `trapspec.TrapConfig` **only** from the request (never from HCL): `Address`, `Type`,
  `Name`, `Tool`, `Sandbox` (decoded `SandboxRef`), `EnvRefs`, `PassOn`, `Reworks`, `Input`,
  `Source`, `PRNumber`, `ChecksFailFast`, `Timeout`/`PollInterval` from the `*Nanos` pointers.
- Builds
  `runtime.NewDispatcher(runtime.NewProbeHandler(...), runtime.NewGitHubPRHandler(...))`
  and calls `Poll` **exactly once** with
  `runtime.PollRequest{Address, TrapType, TrapName, Config, Caller, ArmedAt, Now, LookupEnv}`.
- `Now` = `time.Unix(0, *NowNanos)` when provided (tests), else `time.Now()`.
- Probe execution uses `runtime.NewActionToolProbeRunner` with
  `AllowHost: d.opts.DevMode`, `HostEngine: d.actionHostEngine()`,
  `Container: d.actionContainerRunner()`, `LookupEnv: d.actionLookupEnv()` and the request's
  bundle/imports/workspace/skill dirs. Exactly one tool invocation per `Invoke`.
- GitHub options: `APIBase: d.opts.ActionGitHubAPIBase`,
  `HTTPClient: d.opts.ActionHTTPClient`, `LookupEnv: d.actionLookupEnv()`,
  `ResolveSourceCred` from `req.SourceCredentials`.
- **One poll per call.** No retries, no sleeps, no timers, no state persistence.
- **Zero slots.** `PollTrap` never mutates `d.activeTask`/`d.activeTasks` and never calls the
  slot registry.

## Response

- `State` = raw `runtime.PollState` string (`WAITING`/`PASS`/`REWORK`/`PR_CLOSED`).
- `Output` = `encodeActionWireValue(redacted outcome.Output)`; `cty.NilVal` encodes as
  `{unknown:true}`. Only string leaves that carry a resolved env value are replaced (see
  `## Redaction surface`), so `outcome`/`summary` stay byte-identical whenever the tool did not
  echo its own environment.
- `Details` keys are untouched; only values carrying a resolved env value are replaced.
- `ExpectedHeadSHA` echoed from the request; `ArmedAtUnixNano` echoed;
  `PolledAtUnixNano = now.UnixNano()`.
- `Accepted: true` on success.

## Errors

Every validation or poll failure returns `(PollTrapResponse{}, err)` — the daemon never
fabricates `WAITING`, so the actor treats errors as retryable transport and keeps the step
`ARMED` until its own timeout fires.

## Redaction surface

Resolved `env_refs` values must never cross the endpoint. `internal/trap/runtime` (052a/052b) is
frozen and already redacts the diagnostics and error strings it authors, so the daemon must not
re-implement or bypass that policy; it applies the same `[REDACTED]` convention to every string
it serializes:

| Surface | Treatment |
|---------|-----------|
| `Summary`, `LastObserved`, `ReworkName`, `ReworkOn`, `UpdatedURL`, `UpdatedBranch`, `UpdatedSHA` | resolved values replaced |
| `Details` | values replaced, keys untouched |
| `Output` typed leaves (string values) | resolved values replaced |
| returned `error` strings | resolved values replaced; the error keeps its `errors.Is`/`Unwrap` chain via `pollTrapRedactedError` |

Resolved values are the non-empty results of `d.actionLookupEnv()` for the request's `env_refs`
the daemon already needs in order to deliver them to the probe, so no additional secret access
happens. Values shorter than `pollTrapRedactMinLength` (3 bytes) are left alone to avoid
mangling legitimate payloads, mirroring the tool-action convention.

The daemon test asserts this on a **successful** WAITING response, a **successful** PASS
response, and a runtime-error response — not only on pre-poll validation failures.

## Security

- Env values and tokens are never echoed: probe handler errors are already redacted by `052b`,
  and the daemon applies the redaction surface above to everything it serializes.
- Host sandbox is rejected outside `--dev` in the daemon as defense in depth (the actor also
  refuses to build such a request).
- No HCL/cty expression evaluation happens in the daemon.