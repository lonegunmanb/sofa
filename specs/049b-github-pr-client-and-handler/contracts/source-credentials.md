# Contract — `into` source credentials

## 1. Why a resolver is required

Published `source` values only carry `address`, `kind`, `name`, `url`, `branch`, `commit_sha`.
`token_ref` / `ssh_key_ref` are stored solely in the plan node config
(`internal/planner/export.go::encodeSourceConfig`) and slice 049a's sealed `Request` has no
plan-node surface. The handler therefore receives credentials through a callback:

```go
ResolveSourceCred func(address string) (tokenRef *string, sshKeyRef *string, ok bool)
```

- `address` is `into.address` (e.g. `source.repo`).
- `ok == false` means "no credentials configured for this source"; the handler treats it the same
  as nil refs.
- Returned strings are environment-variable **names**, never secret values.

## 2. Precedence

| Priority | Source | Git `TokenRef` | REST token |
| --- | --- | --- | --- |
| 1 | `req.EnvVars["GITHUB_TOKEN"]` | `"GITHUB_TOKEN"` | the materialised value |
| 2 | `ResolveSourceCred(into.address).tokenRef` | the returned ref | value resolved via `req.EnvVars` then `req.LookupEnv` |
| 3 | SSH key only / nothing | — | `Permanent` actionable error |

`sshKeyRef` is passed to `git.AuthConfig.SSHKeyRef` even when an HTTP token also exists, but
`git.CLIAdapter` rejects both refs simultaneously — hosts that supply both must ensure the token
path is used for HTTP and the SSH path only for hosts that need it.

## 3. Obligations for slice 049d

1. Build the resolver from the run's plan node inventory (the same source of truth as
   `encodeSourceConfig`) and pass it as `GitHubPRHandlerOptions.ResolveSourceCred`.
2. Populate `GitHubPRHandlerOptions.RunID` with the attempt's run ID so the artifact reader can
   compute `runs/<runID>/artifacts/<id>.zip`.
3. Populate `BlobStore` with the run's blob store and `RegisterProtected` with the control-plane
   branch-protection callback.
4. Register the handler in `BuiltinHandlers`/daemon dispatch without changing this contract.

## 4. Failure semantics

Credential failures are configuration errors: they are wrapped in `Permanent`, never retried, and
never echo a secret value.
