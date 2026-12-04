# Data Model: Distributed Dapr Environment Propagation

## `distributedServerConfig` (internal/cli/server_cmd.go)

| Field          | Type            | Notes                                                             |
|----------------|-----------------|-------------------------------------------------------------------|
| `PublicAddr`   | `string`        | unchanged                                                         |
| `InternalAddr` | `string`        | unchanged                                                         |
| `APIToken`     | `string`        | sofa REST/WS token, unchanged                                     |
| `AppAPIToken`  | `string`        | Dapr internal callback token, unchanged                           |
| `DaprGRPCPort` | `string`        | resolved `--dapr-grpc-port` > `DAPR_GRPC_PORT` > `""`             |
| `DaprAPIToken` | `string`        | **new**: resolved `DAPR_API_TOKEN` via `Options.LookupEnv` > `""` |
| `StateDir`     | `string`        | unchanged                                                         |
| `PluginDir`    | `string`        | unchanged                                                         |
| `RuntimeBin`   | `string`        | unchanged                                                         |
| `StallTimeout` | `time.Duration` | unchanged                                                         |
| `BlobFlags`    | `blobStoreFlags`| unchanged                                                         |

## Environment override value object

```
daprProcessEnvOverrides(grpcPort, apiToken string) map[string]string
```

- Returns an empty map when both inputs are blank.
- Includes `"DAPR_GRPC_PORT": strings.TrimSpace(grpcPort)` only when non-blank.
- Includes `"DAPR_API_TOKEN": strings.TrimSpace(apiToken)` only when non-blank.
- Never emits keys with empty values.

## `setProcessEnv` restore contract

```
setProcessEnv(overrides map[string]string) func()
```

| Aspect          | Contract                                                                                       |
|-----------------|------------------------------------------------------------------------------------------------|
| Capture         | For each key, record `os.LookupEnv` presence **and** value before mutation.                     |
| Apply           | `os.Setenv(key, value)` for every key in `overrides`.                                          |
| Restore         | Returned closure re-`Setenv`s captured values and `Unsetenv`s keys that were originally absent. |
| Idempotency     | The closure may be called once; it does not mutate the captured map.                           |
| Scope           | Process-wide; callers MUST `defer` the closure immediately after the call.                      |
| Empty overrides | `setProcessEnv(nil)` / `setProcessEnv(map[string]string{})` is a no-op returning a no-op.       |

## Lifecycle (distributed server)

```
resolve cfg (flag > Options.LookupEnv)
  -> open BlobStore
  -> restore := setProcessEnv(daprProcessEnvOverrides(cfg.DaprGRPCPort, cfg.DaprAPIToken))
  -> defer restore()
  -> connectExternalDaprClient(cfg.DaprGRPCPort)
  -> server.New / srv.StartInternal (actor activation now sees the env)
  -> srv.StartPublic -> <-ctx.Done()
  -> restore() on return
```

The worker follows the identical shape around `connectExternalDaprClient`, skipping a blank
resolved port (which means "SDK default") and a blank token.
