# Data Model — 049d `WorkerDaemon.ExecuteAction`

All types live in `package daemon` (`internal/worker/daemon/daemon.go`), exported for
`package daemon_test`. None of them import `internal/actor/run`.

## 1. `ActionNodeAddress`

| Field | JSON | Type | Notes |
| --- | --- | --- | --- |
| `Type` | `type` | `string` | `git_push` \| `github_pr` \| `tool` |
| `Name` | `name` | `string` | HCL block label |
| `Key` | `key` | `string` | optional `for_each` instance key |

Renders as `action.<type>.<name>` or `action.<type>.<name>["<key>"]`.

## 2. `ActionWireValue`

| Field | JSON | Type | Meaning |
| --- | --- | --- | --- |
| `TypeJSON` | `type_json` | `json.RawMessage` | `ctyjson.MarshalType(t)` |
| `ValueJSON` | `value_json` | `json.RawMessage` | `ctyjson.Marshal(v, t)` |
| `Unknown` | `unknown` | `bool` | value is unknown / absent |

Encode rules (`encodeActionWireValue`):

1. `v == cty.NilVal` → `ActionWireValue{Unknown: true}` (no type, no value).
2. Otherwise `v = v.UnmarkDeep()`; `TypeJSON = ctyjson.MarshalType(v.Type())`,
   `ValueJSON = ctyjson.Marshal(v, v.Type())`. Marked values are never serialized with marks.

Decode rules (`decodeActionWireValue`):

| `TypeJSON` | `Unknown` | Result |
| --- | --- | --- |
| empty | `true` | `cty.DynamicVal` (the "no value" sentinel) |
| empty | `false` | `cty.NilVal` |
| present | `true` or empty value | `cty.UnknownVal(t)` |
| present | value present | `ctyjson.Unmarshal(ValueJSON, t)` |

`ctyjson.UnmarshalType` / `Unmarshal` failures are returned wrapped by the caller
(`daemon: execute_action decode config|caller: %w`).

## 3. `ActionRetry`

| Field | JSON | Type |
| --- | --- | --- |
| `LifecycleRetries` | `lifecycle_retries` | `*int` |
| `ModelCallRetries` | `model_call_retries` | `*int` |
| `Interval` | `interval` | `*time.Duration` (nanoseconds over JSON) |
| `MaxInterval` | `max_interval` | `*time.Duration` |
| `ErrorMessageRegex` | `error_message_regex` | `[]string` |

`toRetryOverride` copies every pointer verbatim and `slices.Clone`s the regex slice into
`provider.RetryOverride`. `HasRetry` distinguishes "absent" from "present but empty".

## 4. `SourceCredential`

| Field | JSON | Type |
| --- | --- | --- |
| `TokenRef` | `token_ref` | `*string` (env **name**) |
| `SSHKeyRef` | `ssh_key_ref` | `*string` (file path / env name) |

Keyed by the `into` source address (e.g. `source.repo`). Only refs cross the wire.

## 5. `ExecuteActionRequest`

| Field | JSON | Type | Purpose |
| --- | --- | --- | --- |
| `ProcessID` | `process_id` | `string` | ownership assertion (optional) |
| `RunID` | `run_id` | `string` | required |
| `HostNodeAddr` | `host_node_addr` | `string` | echoed; 050 token |
| `Epoch` | `epoch` | `uint64` | echoed; 050 token |
| `StepIndex` | `step_index` | `int` | echoed; 050 token |
| `Action` | `action` | `ActionNodeAddress` | required type/name |
| `Config` | `config` | `ActionWireValue` | evaluated HCL object |
| `Caller` | `caller` | `*ActionWireValue` | optional evaluated caller |
| `EnvRefs` | `env_refs` | `map[string]string` | dst name → env **name** |
| `TimeoutNanos` | `timeout_nanoseconds` | `*int64` | optional timeout |
| `Retry` | `retry` | `ActionRetry` | optional override |
| `HasRetry` | `has_retry` | `bool` | presence flag |
| `ToolID` | `tool_id` | `string` | action "tool" binding |
| `Tool` | `tool` | `plan.ToolSpec` | resolved tool spec |
| `SandboxAddress` | `sandbox_address` | `string` | binding target |
| `Sandbox` | `sandbox` | `sandboxspec.SandboxConfig` | resolved sandbox |
| `SourceCredentials` | `source_credentials` | `map[string]SourceCredential` | `github_pr` refs |
| `BundleDir` | `bundle_dir` | `string` | tool staging |
| `ImportsDir` | `imports_dir` | `string` | tool staging |
| `WorkspaceDir` | `workspace_dir` | `string` | host tool cwd / container mount |
| `SkillDirs` | `skill_dirs` | `[]string` | tool env |

`Config` absent/empty ⇒ `cty.EmptyObjectVal`; `Caller` absent ⇒ `cty.NilVal`.

## 6. `ExecuteActionResponse`

| Field | JSON | Source |
| --- | --- | --- |
| `ProcessID` | `process_id` | active daemon process id |
| `RunID` | `run_id` | echo |
| `HostNodeAddr` | `host_node_addr` | echo |
| `Epoch` | `epoch` | echo |
| `StepIndex` | `step_index` | echo |
| `Accepted` | `accepted` | `true` on success |
| `Output` | `output` | `encodeActionWireValue(result.Output)` |
| `Attempts` | `attempts` | `result.Attempts` |
| `DurationNanos` | `duration_nanoseconds` | `result.Duration.Nanoseconds()` |
| `UpdatedURL` | `updated_url` | output `url` → `pr_url` |
| `UpdatedBranch` | `updated_branch` | output `ref` → `head_branch` |
| `UpdatedSHA` | `updated_sha` | output `commit_sha` → `head_sha` |

## 7. Resolver mapping (request → handler closures)

| Handler option | Closure source |
| --- | --- |
| `Binding(addr)` | `addr == want` → `{ToolID: req.ToolID, SandboxAddress: req.SandboxAddress}`, else `false` |
| `Tools(id)` | `id` equals trimmed `req.Tool.ID` → `req.Tool`, else `false` |
| `Sandboxes(address)` | `address == req.SandboxAddress` → `req.Sandbox`, else `false` |
| `ResolveSourceCred(address)` | `req.SourceCredentials[address]` → `(TokenRef, SSHKeyRef, true)`, else `(nil,nil,false)` |
| `Compiler` | `nil` (external/go tool staging is owned by 049c callers) |
| `HostEngine` | `d.actionHostEngine()` (`*sandboxruntime.HostEngine`) |
| `Container` | `d.actionContainerRunner()` (`*OneShotContainerRunner` by default) |
| `LookupEnv` | `d.actionLookupEnv()` (`Options.ActionLookupEnv` or `os.LookupEnv`) |
| `AllowHost` | `d.opts.DevMode` |

`ExecutorOptions`: `Handlers`, `LookupEnv`, `Git: d.opts.GitAdapter`.

## 8. Output → `Updated*` derivation

Only when `Output` is known, non-null, and of object type:

```
UpdatedURL    = url       ?? pr_url     ?? ""
UpdatedBranch = ref       ?? head_branch ?? ""
UpdatedSHA    = commit_sha ?? head_sha  ?? ""
```

Attributes that are absent, null, unknown, or non-string yield `""`. `github_pr` therefore yields
`UpdatedURL=pr_url`, `UpdatedBranch=head_branch`, `UpdatedSHA=head_sha`; `git_push` yields
`url`, `ref`, `commit_sha`.

## 9. `OneShotContainerRunner`

| Symbol | Type |
| --- | --- |
| `ActionContainerExecFunc` | `func(ctx, runtimeBin string, args, env []string, stdin []byte) (stdout, stderr string, exitCode int, err error)` |
| `OneShotContainerRunner.Exec` | `ActionContainerExecFunc` (nil ⇒ default `exec.CommandContext` path) |

`RunOnce` maps `ContainerRunRequest` → `SessionMountLayout`:

| Request field | Layout field |
| --- | --- |
| `Sandbox` | `Sandbox` |
| `Command[0]` / `Command[1:]` | `Entrypoint` / `Args` |
| `WorkingDir` | `WorkingDir` |
| `HostWorkspaceDir` | `HostWorkspaceDir` (read-write) |
| `BundleDir` / `ImportsDir` / `ToolsDir` | same (read-only) |
| `Env` | sorted `KEY=VALUE` slice → `Env` |
| `runtime.GOOS` | `HostOS` |
| `"sofa-action-" + uuid[:12]` | `ContainerName` |
