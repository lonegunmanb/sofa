# Contract: Worker-Side Host Sandbox Execution Gate

**Surface**: `WorkerDaemon` Dapr service invocation handlers
**Policy input**: `daemon.Options.DevMode`, `daemon.Options.AllowHostSandbox` (new)

## Predicate

```go
func (d *WorkerDaemon) hostSandboxAllowed() bool {
    return d.opts.DevMode || d.opts.AllowHostSandbox
}
```

Every host-sandbox gate MUST use this predicate. A second, independent `AllowHost` boolean
is passed to the tool handler; it MUST use the same predicate, otherwise the early
rejection is bypassed and the tool runtime rejects later with a misleading `--dev`-only
message.

## Gate matrix

| Handler | Sandbox source | Gate | On rejection |
| --- | --- | --- | --- |
| `start_node` | every entry of `req.Sandboxes` (full plan catalog) | `rejectHostSandboxes` | invocation error |
| `run_merge_candidate` | single-entry map `{MergeNodeAddr: req.Sandbox}` | `rejectHostSandboxes` | invocation error |
| `execute_action` | `req.Sandbox` when `req.Action.Type == "tool"` | inline | `ExecuteActionResponse{}, error` |
| `execute_action` tool handler | `req.Sandbox` | `ToolHandlerOptions.AllowHost` | handler error |
| `poll_trap` (`type = "probe"`) | `req.Sandbox` | inline | `PollTrapResponse{}, error` |
| `poll_trap` probe handler | `req.Sandbox` | `ToolHandlerOptions.AllowHost` | handler error |

Non-host sandboxes (`runtime = "container"`) are never affected by this gate.

## Behaviour matrix (asserted by `internal/worker/daemon/daemon_test.go`)

| `DevMode` | `AllowHostSandbox` | Host sandbox dispatch | Container sandbox dispatch |
| --- | --- | --- | --- |
| `false` | `false` | **rejected** (all six gates) | permitted (unchanged) |
| `false` | `true` | **permitted** | permitted |
| `true` | `false` | **permitted** (unchanged pre-slice behaviour) | permitted |
| `true` | `true` | permitted | permitted |

## Rejection messages

Messages remain descriptive; they must reference the new flag so an operator knows the
remedy is a worker restart with `--allow-host-sandbox`:

```
daemon: sandbox %q uses runtime "host", which requires "sofa server --dev" or "sofa worker --allow-host-sandbox"
daemon: action %s: sandbox %q uses runtime "host", which requires "sofa server --dev" or "sofa worker --allow-host-sandbox"
daemon: trap %q with sandbox %q uses runtime "host", which requires "sofa server --dev" or "sofa worker --allow-host-sandbox"
```

Message text is not part of a machine-readable contract and is not asserted verbatim;
tests assert only reject-vs-permit.

## Capability advertisement coupling

The same `Options.AllowHostSandbox` value MUST be forwarded to
`registry.RegisterProcessReq.AllowHostSandbox` in **both** `Start` and
`selfFenceAndRotate`. If the two disagree, a worker could advertise host capability while
refusing host work (or vice versa), which violates INV-2/INV-3.

## CLI mapping (`sofa worker`)

| Input | `sysinfo.Probe` `AllowHostSandbox` | `daemon.Options.AllowHostSandbox` | `attributes["runtime"]` |
| --- | --- | --- | --- |
| no flag | `false` | `false` | `container` |
| `--allow-host-sandbox` | `true` | `true` | `container,host` |

`SOFA_ALLOW_HOST_SANDBOX` is intentionally **not** consulted by `sofa worker`
(`research.md` R5).
