# Probe Contract

`Probe(ctx, ProbeOptions) (HostInfo, error)` builds `HostInfo.Attributes`.

## Built-in keys

| Key | Value | Omission |
|-----|-------|----------|
| `os` | `runtime.GOOS` | never |
| `arch` | `runtime.GOARCH` | never |
| `hostname` | `os.Hostname()` | when empty or error |
| `cpu.model` | first CPU model string | when empty or error |
| `cpu.cores` | logical cores, decimal (`"16"`) | when `NumCPU() <= 0` |
| `memory.total` | total bytes, decimal (`"68719476736"`) | on reader error / zero |
| `runtime` | sorted comma set, e.g. `"docker,podman"` | when no runtime found |
| `meta.<key>` | operator value | absent when no `--meta` |

`TotalMilliCPU = int64(NumCPU()) * 1000`.

## Runtime set

Detected via `LookPath` over `{docker, nerdctl, podman}` (never executed), sorted, joined
with `,`. `host` is appended when `ProbeOptions.AllowHostSandbox` is true and the result
is re-sorted (e.g. `"docker,host,podman"`).

## Errors

- Memory reader failure ⇒ non-nil error; `memory.total` omitted; `TotalMemoryBytes = 0`;
  all other readable attributes retained. Never panics.
- Hostname / CPU-model failure ⇒ soft warning in `HostInfo.Warnings`; probe still
  succeeds.

## `ParseMeta`

`ParseMeta(pairs []string) (map[string]string, error)`:
- Each pair must contain `=`, split on the first only.
- Key must be non-empty and match `^[a-zA-Z0-9_.-]+$`.
- Empty values are allowed.
- Duplicate keys: last occurrence wins.
