# Contract: `exec`-driven harness opener

**Package**: `internal/harness/runtime`

## Public surface

```go
// ExecRunnerSpec describes how to launch a harness plugin inside an already running
// container instead of a per-session container.
type ExecRunnerSpec struct {
	RuntimeBin      string
	HostOS          string
	ContainerName   string
	Entrypoint      string
	WorkingDir      string
	PluginSocketDir string
	HostPluginPort  int
}

// NewExecContainerRunnerFunc adapts ExecRunnerSpec to plugin.RunnerFunc.
func NewExecContainerRunnerFunc(spec ExecRunnerSpec) plugin.RunnerFunc

// ExecClientConfig builds the go-plugin client config for an exec-launched plugin.
// It is derived from baseClientConfig so AutoMTLS, SkipHostEnv, Logger, SyncStderr and
// StartTimeout stay identical to NewContainerOpener.
func ExecClientConfig(spec ExecRunnerSpec, opts OpenerOptions) *plugin.ClientConfig

// NewExecContainerOpener is the Opener used by container-mode Work/QC sessions.
var NewExecContainerOpener = func(spec ExecRunnerSpec, opts OpenerOptions) (Opener, error)
```

## Rendered argv

```
<runtimeBin> exec -i [-w <WorkingDir>] [-e PLUGIN_PROTOCOL_VERSIONS=1] [-e PLUGIN_UNIX_SOCKET_DIR=<dir>] [-e PLUGIN_MIN_PORT=<n>] [-e PLUGIN_MAX_PORT=<n>] <ContainerName> <Entrypoint> [handshake args]
```

- Env vars are the `go-plugin` handshake set plus the plugin-unix-socket set, filtered and
  rewritten by `buildContainerHandshakeEnv(cmd.Env, HostOS)` — identical to
  `ContainerRunner.Args()`.
- Linux: `PLUGIN_UNIX_SOCKET_DIR=/.sofa/plugin`.
- Windows/macOS: `PLUGIN_MIN_PORT=19500`, `PLUGIN_MAX_PORT=19500` and no socket dir.

## Address translation (`runner.AddrTranslator`)

| Host OS | plugin-reported (container) address | host address |
|---------|-------------------------------------|--------------|
| linux | `/.sofa/plugin/<sock>` (unix) | `<PluginSocketDir>/<sock>` |
| darwin / windows | `127.0.0.1:19500` (tcp) | `127.0.0.1:<HostPluginPort>` |

Both directions are implemented (`PluginToHost`, `HostToPlugin`) and a malformed address is
returned unchanged.

## Lifecycle

- `Start` spawns `<runtime> exec ...` as a local child process with piped stdout/stderr; no
  container is created, renamed or removed.
- `Kill` only terminates the local `exec` child process. The shared node container is owned
  by the worker runner and is **never** removed by the runner.
- `ID()` returns the container name; `Name()` returns `"exec-container"`.
