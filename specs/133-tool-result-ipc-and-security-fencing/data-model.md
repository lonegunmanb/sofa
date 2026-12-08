# Data Model: Slice 133 — Tool Out-of-Band Result IPC

## 1. Constants (`internal/tool/runtime/ipc.go`)

| Name | Value | Purpose |
|---|---|---|
| `ToolResultPathEnv` | `"SOFA_TOOL_RESULT_PATH"` | the single reserved env key a tool reads |
| `ReservedToolEnvPrefix` | `"SOFA_TOOL_"` | reserved namespace, matched case-insensitively |
| `DefaultMaxToolResultBytes` | `4 << 20` | one payload cap |
| `ContainerToolIPCDir` | `"/.sofa/tool-ipc"` | container mount root |
| `ContainerToolIPCMountPerm` | `0o711` | traverse-only outer mount for non-root UIDs |
| `HostToolIPCRootPerm` | `0o700` | host-mode outer root |
| `callDirPerm` | `0o700` | initial per-call dir before widening to `0o777` in container mode |
| `resultFileName` | `"result.json"` | fixed payload name inside a call dir |

`internal/sandbox/runtime/capped_buffer.go`:

| Name | Value |
|---|---|
| `DefaultMaxCapturedStdioBytes` | `4 << 20` |

## 2. `perCallResultChannel`

```go
type perCallResultChannel struct {
    // hostDir  — absolute host path of the call directory
    // containerDir — absolute container path of the call directory ("" in host mode)
    // maxResultBytes — payload cap
}
```

| Method | Contract |
|---|---|
| `HostDir() string` | absolute host directory; used for cleanup and for host-mode env injection |
| `TargetPath() string` | the value exported as `SOFA_TOOL_RESULT_PATH`: container path when `ContainerToolIPCDir` is set, else the host path |
| `ReadResult() (json.RawMessage, bool, error)` | `(payload, used, err)`; `used=false` **only** for `fs.ErrNotExist`; `err` non-nil for symlink/FIFO/hardlink/oversize/malformed |
| `Close() error` | `RemoveAll` the call directory |

Directory name: `call-` + 32 lowercase hex characters = **128 bits** of `crypto/rand` entropy.

### Permission matrix

| Mode | Outer root | Call dir | Rationale |
|---|---|---|---|
| container | `0o711` | `0o777` | a non-root container UID must traverse and create a file, but must not list siblings |
| host | `0o700` + Windows `PROTECTED_DACL` | `0o700` | only the worker user may traverse |

### Reader state machine

```
absent ──fs.ErrNotExist──▶ used=false, err=nil   (legacy stdout path applies)
   │
   ├── symlink (ELOOP) ────▶ used=true,  err
   ├── FIFO (no O_NOFOLLOW hit, Nlink!=1) ─▶ used=true, err
   ├── hard link (Nlink!=1) ▶ used=true,  err
   ├── > maxResultBytes ──▶ used=true,  err
   ├── empty/whitespace ──▶ used=true,  err
   └── valid JSON ────────▶ used=true,  payload, nil
```

## 3. `ExecutorOptions` additions

| Field | Type | Meaning |
|---|---|---|
| `HostToolIPCDir` | `string` | host root of the channel; empty disables it |
| `ContainerToolIPCDir` | `string` | container root; empty means host-mode target paths |
| `MaxToolResultBytes` | `int64` | zero keeps `DefaultMaxToolResultBytes` |
| `Redactor` | `*redact.Redactor` | node-level secret redactor; merged with per-call `EnvRefs` secrets (used by 134) |

## 4. Mount layout additions

| Struct | Field | Value source |
|---|---|---|
| `sandboxruntime.SessionMountLayout` | `ToolIPCDir` | `<execRoot>/tool-ipc/{work,qc}` |
| `sandboxruntime.NodeContainerSpec` | `WorkToolIPCDir`, `QCToolIPCDir` | the same two host paths |
| `actionruntime.ContainerRunRequest` | `ToolIPCDir` | `os.MkdirTemp("", "sofa-action-tool-ipc-*")/ipc` |

Container-side paths: `NodeWorkToolIPCDir = "/.sofa/tool-ipc/work"`,
`NodeQCToolIPCDir = "/.sofa/tool-ipc/qc"` (invariant 2 — a work tool can never read a QC tool's
result, and vice versa).

## 5. Error catalogue (frozen strings)

| Situation | Rendered message |
|---|---|
| reserved env key declared | `tool environment key %q is reserved by sofa runtime` |
| malformed payload | `<kind>_tool <id> invalid out-of-band result: <cause>` |
| stdout over cap, no channel | `<kind>_tool <id> stdout exceeds maximum captured size of <n> bytes without SOFA_TOOL_RESULT_PATH` |

`probeToolOutputViolationMarkers` includes both tails, so a probe tool hitting either the malformed or
the truncated branch is classified as an output-contract violation (`ErrProbeOutput`) rather than an
invocation failure.
