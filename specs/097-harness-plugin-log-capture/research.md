# Research: Harness Plugin Log Capture

All line numbers are **pre-change** (before this slice).

## R1. Where the diagnostics are dropped today

### `internal/harness/runtime/client.go`

```
 29  type OpenerOptions struct {
 30      Logger       hclog.Logger
 31      StartTimeout time.Duration
 32      RuntimeBin   string
 33  }
```

```
 97  func baseClientConfig(opts OpenerOptions) *plugin.ClientConfig {
 98      logger := opts.Logger
 99      if logger == nil {
100          logger = hclog.NewNullLogger()      // ← every plugin log line is discarded
101      }
102      startTimeout := opts.StartTimeout
103      if startTimeout <= 0 {
104          startTimeout = 1 * time.Minute
105      }
106      return &plugin.ClientConfig{
...
114          Logger:           logger,
115          StartTimeout:     startTimeout,     // ← no SyncStderr / Stderr at all
116      }
117  }
```

There is **no** `SyncStderr` field in `OpenerOptions` and **no** assignment of
`ClientConfig.Stderr`/`ClientConfig.SyncStderr`, so the subprocess's `os.Stderr` is written to
`io.Discard` and the parsed lines are logged into a null logger.

### `internal/worker/runner/host_launcher.go`

```
 86  opener, err := harnessruntime.NewHostSubprocessOpener(
 87      prepared.HostPath,
 88      req.MountLayout.HostWorkspaceDir,
 89      l.baseEnv(),
 90      harnessruntime.OpenerOptions{StartTimeout: timeout},   // ← no Logger, no stderr writer
 91  )
```

### `internal/worker/runner/types.go`

```
104  type SessionLaunchRequest struct {
105      Phase        string
...
115      StartTimeout time.Duration
...
119  }
...
217  opener, err := harnessruntime.NewContainerOpener(layout, harnessruntime.OpenerOptions{
218      RuntimeBin:   req.Sandbox.Runtime,
219      StartTimeout: timeout,                                  // ← no Logger, no stderr writer
220  })
```

`SessionLaunchRequest` has no logger/stderr field, so `runWorkAttempt`/`runQCRound` could not pass
one even if they wanted to.

## R2. go-plugin v1.8.0 semantics (module source, `github.com/hashicorp/go-plugin@v1.8.0`)

`ClientConfig` distinguishes three stderr sinks (`client.go:189-206`):

```go
	// If non-nil, then the stderr of the client will be written to here
	// (as well as the log). This is the original os.Stderr of the subprocess.
	// This isn't the output of synced stderr.
	Stderr io.Writer

	// SyncStdout, SyncStderr can be set to override the
	// respective os.Std* values in the plugin. Care should be taken to
	// avoid races here. If these are nil, then this will be set to
	// io.Discard.
	SyncStdout io.Writer
	SyncStderr io.Writer
```

and `NewClient` defaults both to `io.Discard` (`client.go:405-411`):

```go
	if config.Stderr == nil {
		config.Stderr = io.Discard
	}

	if config.SyncStdout == nil {
		config.SyncStdout = io.Discard
	}
	if config.SyncStderr == nil {
		config.SyncStderr = io.Discard
	}
```

`SyncStderr` is consumed by the **gRPC stdio client**, not by the process pipe
(`grpc_client.go:78-80`):

```go
	// Start the stdio client
	stdioClient, err := newGRPCStdioClient(doneCtx, c.logger.Named("stdio"), conn)
	if err != nil {
		return nil, err
	}
	go stdioClient.Run(c.config.SyncStdout, c.config.SyncStderr)
```

i.e. `SyncStderr` only receives stdio that the *plugin server* chose to sync
(`plugin.ServeConfig.SyncStdout/SyncStderr`). A crashing plugin that dies before the handshake, or
one that never enables synced stdio, never writes there.

The raw subprocess stderr is handled by `Client.logStderr` (`client.go`, goroutine started in
`Start()`), which for **every** line:

1. writes the raw bytes plus `\n` to `c.config.Stderr`, then
2. parses hclog JSON / `[ERROR]` / `panic: ` prefixes and logs to `c.config.Logger`.

**Consequence (design decision).** Wiring only `cfg.SyncStderr` would leave the most important
case — a plugin that dies or hangs during/after handshake without synced stdio — still silent.
`baseClientConfig` therefore sets **both** `cfg.SyncStderr` and `cfg.Stderr` to the caller's writer
when it is non-nil. Because a plugin that enables synced stdio redirects its own `os.Stderr` into the
gRPC stream, the two sinks do not double-record the same bytes in practice; and when the plugin does
not sync stdio, `Stderr` still captures everything. The blueprint's requirement
(`cfg.SyncStderr = opts.SyncStderr`) is satisfied verbatim; `cfg.Stderr` is an additive, evidence-
driven refinement recorded here rather than an assumption.

Default `StartTimeout` (`NewClient`, `client.go`): `if config.StartTimeout == 0 { config.StartTimeout = 1 * time.Minute }`
— identical to the existing `baseClientConfig` default of `1 * time.Minute`, which this slice keeps.

## R3. hclog v1.6.3 behaviour (`logger.go:249-285`)

```go
type LoggerOptions struct {
	// Name of the subsystem to prefix logs with
	Name string
	// The threshold for the logger. Anything less severe is suppressed
	Level Level
	// Where to write the logs to. Defaults to os.Stderr if nil
	Output io.Writer
	// An optional Locker in case Output is shared. ...
	Mutex Locker
	...
	// Control whether or not to display the time at all.
	DisableTime bool
	...
}
```

`hclog.New(&hclog.LoggerOptions{Name: "plugin", Output: f, Level: hclog.Debug, DisableTime: false})`
is exactly the blueprint's prescription: `Debug` is required because go-plugin's `logStderr` emits
unstructured plugin lines at `Debug` (`l.Debug(string(line))`), so a higher threshold would discard
precisely the diagnostics this feature exists to keep. `DisableTime: false` keeps a timestamp per
line, which is what makes a 14-minute stall measurable after the fact. `os.File` methods are safe
for concurrent use, so the hclog writer and `StderrWriter()` may share one file without extra
locking; ordering within a line is preserved because each line is a single `File.Write`.

## R4. Why the log path must live outside `execRoot`

`internal/worker/runner/worker_runner.go:216-226, 266-268`:

```
216      baseTempRoot := strings.TrimSpace(req.TempRoot)
217      if baseTempRoot == "" {
218          baseTempRoot = os.TempDir()
219      }
220      execRoot := filepath.Join(
221          baseTempRoot,
222          sanitizePathSegment(req.RunID, "run"),
223          fmt.Sprintf("%s-e%d-%s", sanitizeNodeDirSegment(req.NodeAddr), req.Epoch, uuid.NewString()[:8]),
224      )
225      workspaceDir := filepath.Join(execRoot, "workspace")
...
266      defer func() {
267          _ = os.RemoveAll(execRoot)
268      }()
```

`execRoot` is removed on **every** return path, including the failure paths that follow a hang or a
crash — the exact moments the log is needed. Hangs are also frequently followed by a killed process,
so writing into `execRoot` would race the deletion. Placing logs in
`filepath.Join(baseTempRoot, "plugin-logs", <run>, <file>)` — a sibling of `execRoot` — makes them
survive `os.RemoveAll(execRoot)`, which is verified by
`TestPluginLogSinkPersistsAfterExecRootRemoval`.

`baseTempRoot` is resolved exactly as `Run` does it (trimmed `req.TempRoot`, else `os.TempDir()`), so
the sink lands in the same tree the operator already inspects (`.sofa-dev-state/worker-tmp/` under
`sofa server --dev`). Filenames reuse the existing `sanitizePathSegment`/`sanitizeNodeDirSegment`
helpers, keeping path traversal impossible and names stable across rounds.

## R5. Alternatives considered and rejected

| Alternative | Why rejected |
| --- | --- |
| Write logs inside `execRoot` | Deleted by `defer os.RemoveAll(execRoot)` on every path; useless post-mortem (R4). |
| Only set `ClientConfig.SyncStderr` | Misses plugins without synced stdio and every pre-handshake crash (R2). |
| Only set `ClientConfig.Stderr` | Unstructured bytes only; loses hclog levels/timestamps and the `Logger` seam the blueprint requires. |
| Forward **every** stderr line as `EventSessionWarning` | Event storm: a single Go traceback is thousands of lines; the blueprint caps at 50 per round with truncation/redaction. |
| A global/package-level logger or `log.Printf` | Breaks per-run/per-round attribution and test isolation; the repo has no global logger by design. |
| Log rotation / retention policy | Out of scope for a P0 observability fix; the files are small and live under the operator's temp root. |
| Reuse `hclog`'s own writer for the warning scan | hclog gives no hook on written lines; a dedicated line-splitting `io.Writer` is the minimal seam and is independently testable. |

## R6. Test-seam note (Principle VI)

`internal/harness/runtime/client_test.go` is in the external `runtime_test` package, and this slice
owns no new file in that package, so `baseClientConfig` (unexported) is unreachable from the test.
`client.go` therefore exposes a one-line, documented wrapper `NewClientConfig(opts OpenerOptions)`
that returns `baseClientConfig(opts)`. It adds no behaviour and keeps the assertion honest (the test
inspects the very configuration the production openers use).
