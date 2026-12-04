# Contract: Dapr Process Environment Precedence & Restoration

## Keys

| Key              | Source (highest first)                                                    | Blank policy                        |
|------------------|---------------------------------------------------------------------------|-------------------------------------|
| `DAPR_GRPC_PORT` | `--dapr-grpc-port` flag > `Options.LookupEnv("DAPR_GRPC_PORT")` > `""`    | blank = not overridden             |
| `DAPR_API_TOKEN` | `Options.LookupEnv("DAPR_API_TOKEN")` > `""` (no dedicated CLI flag)      | blank = not overridden             |

`Options.LookupEnv` is consulted first and, when unset, falls back to the real process
environment (`lookupEnvFunc`). A value that resolves from the process environment is a no-op
override (set to the same value and restored to it).

## Guarantees

1. **Before client/server start**: every non-blank resolved value is present in
   `os.LookupEnv` before `connectExternalDaprClient` / `srv.StartInternal`, so
   `dapr.NewClient()` inside actor container activation observes it.
2. **Non-empty only**: a blank resolved value never produces `os.Setenv(key, "")`.
3. **Reversible**: on every return path (success, connection error, startup error, context
   cancellation) the pre-start presence and value are restored exactly:
   - key existed with value `v` -> `os.Setenv(key, v)`;
   - key was absent -> `os.Unsetenv(key)`.
4. **Concurrency containment**: the override window is bounded to a single daemon process
   invocation; the returned restore func is `defer`red immediately after `setProcessEnv`.
5. **Dev parity**: `sofa server --dev` already satisfies 1–3 and its behavior is unchanged.

## Non-goals

- No new HCL blocks or attributes.
- No change to `internal/server`, `internal/daprhost`, Actor packages, or presigned/secret
  handling.
- No CLI flag for `DAPR_API_TOKEN` (the token is a sidecar credential, supplied by env).
