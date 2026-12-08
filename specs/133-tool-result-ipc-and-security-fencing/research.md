# Research: Slice 133 — Tool Out-of-Band Result IPC

## R1 — Why `os.Root` instead of `filepath.Join` + `os.Open`

`os.OpenRoot` returns a handle whose every relative operation is resolved *inside* the root with
`openat`-style semantics, so a `result.json` that is a symlink out of the directory cannot escape even
if the tool wins a race between our `Lstat` and our `Open`. The alternatives are all worse:

- `filepath.Join` + `os.Open` follows symlinks (`/workspace` escape);
- `filepath.EvalSymlinks` is TOCTOU-prone;
- a `Chroot` is unavailable to a non-root worker.

Verified available on the pinned toolchain (`go 1.27.3`): `Root.Mkdir`, `Root.Chmod`, `Root.Lstat`,
`Root.OpenRoot`, `Root.OpenFile`, `Root.Open`, `Root.RemoveAll`, `Root.Close`, and `Root.OpenFile`
accepts `O_NOFOLLOW|O_NONBLOCK`.

**Consequence**: `ipc_unix.go` uses `O_NOFOLLOW|O_NONBLOCK`; `ipc_windows.go` uses plain
`os.O_RDONLY` (Windows has no `openat`) and relies on the `PROTECTED_DACL` for isolation.

## R2 — Why `Nlink == 1` matters in addition to `O_NOFOLLOW`

`O_NOFOLLOW` rejects a symlink at the final component but happily opens a **hard link** to a host
file the tool can also reach. A hard link has no `O_NOFOLLOW` defence, so the only portable test is
`uint64(stat.Nlink) != 1` → reject. FIFOs need `O_NONBLOCK` so a hostile `result.json` FIFO fails
immediately instead of blocking the worker forever.

## R3 — The `used` flag must be true for *every* result-path error

An early implementation set `used=false` whenever `ReadResult` returned an error, which let a tool
escape the fail-closed gate: print a valid legacy payload to `stdout`, and write an *invalid* file to
`SOFA_TOOL_RESULT_PATH`. The stdout payload then won. Only `fs.ErrNotExist` may report `used=false` —
that is the single legitimate "tool chose the legacy path" signal.

## R4 — `4 MiB + 1` sentinel

`CappedBuffer` truncates at `limit`. Allocating `DefaultMaxCapturedStdioBytes + 1` means a lazily
written buffer reports `Len() > DefaultMaxCapturedStdioBytes` exactly when the stream was truncated,
so:
- `Truncated()` is exact,
- the executor can render `stdout exceeds maximum captured size of %d bytes without
  SOFA_TOOL_RESULT_PATH` from a plain length comparison, and
- zero signature changes are needed on `ContainerExecResult`.

## R5 — Atomic payload publication

A tool may be killed mid-write. `CreateTemp` in the same directory + `Chmod 0o644` + encode + `Close`
+ `Rename` makes `result.json` appear complete or not at all, so the reader never parses a half-written
JSON document. `Chmod` is needed because `CreateTemp` opens `0o600`, which a different container UID
could not read.

## R6 — Why the action layer creates its *own* root

`action "tool"` runs outside a node's session mount layout, so it cannot reuse the worker's
`<execRoot>/tool-ipc`. Creating `os.MkdirTemp("", "sofa-action-tool-ipc-*")` guarantees invariant 1
(never inside `req.WorkDir`) without touching `ToolHandlerOptions` or the node container topology.
The inner `ipc` directory keeps the container mount (`0o711` traverse-only) separate from the `0o700`
outer directory, so a container UID cannot list or delete sibling call directories.

## R7 — `EnvRefs` must not be read

`tool_handler_test.go` freezes the contract that `req.EnvRefs` are never resolved by the action layer
(a ref could otherwise exfiltrate a host secret through a tool's env). The new reserved key is
therefore merged into the **already-cloned** `req.EnvVars` map and the executor-computed env is
discarded apart from that one key.

## R8 — Empty mount sources are fatal

`BuildRunArgs` validates that every mount has a non-empty `Source`. Adding tool-IPC volume mounts to
`nodeContainerRoleMounts` therefore required filtering empty sources, otherwise every existing test
that builds args without a tool-IPC directory would panic.

## R9 — Alternatives rejected

| Alternative | Why rejected |
|---|---|
| Named pipe / Unix socket for the payload | Needs a live reader; a tool that exits before the worker accepts still loses the payload, and Windows support diverges |
| Base64 in a trailer line on stdout | Still shares the byte stream with logs, so noise can break it and slice 134 cannot stream stdout safely |
| A temp file inside `/workspace` | Violates invariant 1 and dirties the Git work tree |
| `SOFA_TOOL_` prefix strip instead of rejection | Silently changes a workflow author's declared env; rejection is explicit and permanently typed |
