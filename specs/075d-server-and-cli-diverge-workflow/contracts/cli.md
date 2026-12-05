# Contract — `sofa diverge`

```
sofa diverge <run_id> <node_addr> [flags]
```

Creates a diverged run from one node, or prints the node's HCL for editing.

## Flags

| Flag | Type | Default | Meaning |
|---|---|---|---|
| `--print-hcl` | bool | `false` | print the node's effective HCL and exit `0` |
| `--hcl` | string | `""` | inline HCL override body (attributes or a full block) |
| `-f`, `--override-file` | string | `""` | read the override body from a file (`-` = stdin) |
| `--from-head` | bool | `false` | `base_mode=work_head`; resume from the node's last commit |
| `--replace` | bool | `false` | `override_mode=replace` (default `merge`) |
| `-n`, `--namespace` | string | `""` | target namespace (defaults to the source run's) |
| `-e`, `--env` | stringArray | empty | `KEY=VALUE` new-run env entry, repeatable |
| `--secret-env` | stringArray | empty | `KEY[=ENV_VAR]`; the value is read from the process environment. `KEY` reads the variable named `KEY`; `KEY=ENV_VAR` reads `ENV_VAR` and sends it as `KEY` |
| client flags | — | — | `--server`, `--token`, `--timeout` … via `clientFlags` |

Validation: exactly one of `--hcl` / `-f` unless `--print-hcl`; `--hcl` and `-f` together is a
usage error.

`--secret-env` failure modes, in decreasing order of severity:

| Input | Result |
|---|---|
| `API_TOKEN=SOFA_API_TOKEN` | sends `secrets["API_TOKEN"]` from `$SOFA_API_TOKEN` |
| `API_TOKEN` | sends `secrets["API_TOKEN"]` from `$API_TOKEN` |
| `=SOFA_API_TOKEN` | `ExitUsage`, message names `--secret-env` (empty destination key) |
| `API_TOKEN=` | `ExitUsage`, message names `--secret-env` (empty source variable) |
| `API_TOKEN=NOT_SET` | `ExitFailure`, message names `API_TOKEN` **and** `NOT_SET` |

A resolved secret value is never written to stdout, stderr or the request log, and an unset variable
never degrades to an empty secret.

## Behaviour

### `--print-hcl`

```
GET /api/v1/runs/<run>/nodes/<node>/hcl
```

Writes `hcl` to stdout verbatim, ensuring exactly one trailing newline, and exits `0`. **No** other
output (no run-id banner, no confirmation) so the result can be redirected to a file and fed back
via `-f`.

Round-trip:

```console
$ sofa diverge run-1 worker.impl --print-hcl > impl.sofa.hcl
$ $EDITOR impl.sofa.hcl
$ sofa diverge run-1 worker.impl -f impl.sofa.hcl --from-head
run-2 (namespace=default status=PENDING)
```

### create

```
POST /api/v1/runs/<run>/nodes/<node>/diverge
{"namespace":"...","base_mode":"base|work_head","override_mode":"merge|replace",
 "inline_hcl":"...","override_file":"...","envs":{...},"secrets":{...}}
```

- `--env` entries are parsed with `parseKeyValuePairs(..., "--env")`.
- `--secret-env KEY` resolves `KEY` through `lookupEnvFunc(opts)`; an unset variable aborts before
  the request is sent.
- `override_file` is sent as the *file path* so the server records it in the audit trail.

Output on success:

```
run-2 (namespace=default status=PENDING)
```

### Errors

| Status | CLI output |
|---|---|
| `404` | `error: run not found` (exit `1`) |
| `403` | `error: <hostSandboxRejection>` (exit `1`) |
| `409` | `error: <message>` (exit `1`) |
| `422` with `diagnostics` | `error: <message>` then one `  line:column node_addr: summary (detail)` line per diagnostic (exit `1`) |
| `422` with `missing_keys` | `error: missing required environment keys: A, B` (exit `1`) |
| flag misuse | `usageError(...)` (exit `2`) |

Diagnostics are rendered 1-based; a diagnostic without a position renders as `  <node_addr>:
<summary>`.

## Client methods (`internal/cli/client.go`)

```go
func (c *apiClient) getNodeHCL(ctx context.Context, runID, nodeAddr string) (*nodeHCLResponse, error)
func (c *apiClient) divergeRun(ctx context.Context, runID, nodeAddr string, req divergeRunRequest) (*divergeRunResponse, error)
```

Both go through `doJSON`; `divergeRun` therefore inherits `APIError` with `StatusCode`, `Message`,
`MissingKeys` and the raw `Diagnostics` payload used for the readable rendering above.
