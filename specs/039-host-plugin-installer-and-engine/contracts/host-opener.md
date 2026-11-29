# Contract: Host environment sanitizer and subprocess opener (`internal/harness/runtime`)

## `SanitizeHostBaseEnv(environ []string) []string`

Pure, order-preserving.

- Drops (case-insensitive key match): `APP_API_TOKEN`, `SOFA_API_TOKEN`, `SOFA_HARNESS_PLUGIN`, any key with
  prefix `PLUGIN_`, `GIT_DIR`, `GIT_WORK_TREE`, `GIT_INDEX_FILE`, `GIT_TERMINAL_PROMPT`.
- Never drops: `PATH`, `SYSTEMROOT`, `USERPROFILE`, `HOME`.
- Preserves malformed entries that contain no `=`.
- `nil` → empty non-nil slice.
- Values containing `=` are preserved verbatim (only the key up to the first `=` is compared).

Canonical implementation lives in `internal/sandbox/runtime` (exported there as
`sandboxruntime.SanitizeHostBaseEnv`) because `internal/sandbox/runtime` must not import
`internal/harness/runtime`; the harness-runtime function is a delegating wrapper so both packages share one
strip list.

## `NewHostSubprocessOpener(binPath, workDir string, baseEnv []string, opts OpenerOptions) (*GRPCClientOpener, error)`

- Empty `binPath` → error.
- Launches `exec.Command(binPath)` (no args).
- `cmd.Dir = workDir` when `workDir != ""`.
- `cmd.Env = SanitizeHostBaseEnv(baseEnv)`; `baseEnv == nil` → `SanitizeHostBaseEnv(os.Environ())`.
- Uses `baseClientConfig(opts)`: harness handshake, `SkipHostEnv: true`, `AutoMTLS: true`, `opts.StartTimeout`
  honored.
- Waits for the plugin ping, dispenses `harnessv1.AgentHarnessClient`, and returns the existing
  `*GRPCClientOpener`; `Capabilities(ctx)` works unchanged.

## Guarantees

- The plugin child process MUST NOT observe any stripped variable.
- The plugin child process MUST observe the inherited `PATH` (and other non-stripped host variables).
- No new exported type is introduced.
