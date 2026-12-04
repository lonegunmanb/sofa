# Feature Specification: Server `/api/v1/vars`, `/api/v1/runs/{run_id}/vars`, and `POST /api/v1/runs/{run_id}/fork`

**Feature Directory**: `specs/075-server-vars-and-run-fork-endpoints/`

**Blueprint**: `docs/stage6/075-server-vars-and-run-fork-endpoints.md`

**Status**: Implemented (Stage 6)

## 1. Scope

Expose the tiered `Input Variables` store landed in slice `074` over the authenticated control-plane
REST API, render the merged form view of one Run's declared variables, and let an operator fork a Run
with new variable values (`改参重跑`) by re-compiling the immutable `.sofaplan` bundle server-side.

In scope:

- `GET /api/v1/vars` — list one scope (`global` / `namespace` / `run`) with write-only redaction.
- `PUT /api/v1/vars` — batch upsert into one scope.
- `DELETE /api/v1/vars/{name}` — delete one variable from one scope.
- `GET /api/v1/runs/{run_id}/vars` — schema spine + snapshot + stored tiers merged for the UI, with a
  bounded immutable-archive cache keyed by `PlanSHA256` (fallback `PlanBlobKey`).
- `POST /api/v1/runs/{run_id}/fork` — optional persistence, override merge, offline recompile, host
  sandbox gate, preflight, blob upload, and a brand-new Run.
- Sensitive **plan variable** values flow into the slice `068` worker redactor as a new
  `SecretValues` seam so a sandbox that prints an HCL `sensitive = true` input is scrubbed.

Out of scope: `sofa/base` anti-GC branch anchors (`075b`), Terraform-style HCL overrides / `self.*`
(`075c`), `sofa diverge` (`075d`), the Web UI drawer (`079`), and any change to
`internal/plan`, `internal/planner`, `internal/actor/config`, CLI or docs.

## 2. Operator Stories

1. **Manage tiered input variables over REST** — As an operator I can list, upsert and delete input
   variables in the `namespace` scope (the default) or explicitly in `global` / `run` scope, and an
   unauthenticated caller is rejected.
2. **Protect credentials with zero hints** — As a security owner I can store a `sensitive = true`
   variable and no API response ever reveals its value, length, prefix, mask or default.
3. **See the effective form for a run** — As an operator opening a finished/failed Run I get every
   declared variable with its UI kind, type expression, default availability, whether it is set, which
   tier supplied it, and the non-sensitive current value.
4. **Fork with changed parameters** — As an operator I can change one or more variables and start a
   new Run that re-validates HCL `type`/`validation` blocks through the same `golden` planner, keeps
   every other original snapshot parameter (including sensitive ones), and never inherits the old
   Run's run-scoped container env/secrets.
5. **Redact sensitive inputs in logs** — As a security owner I can rely on the worker redactor to
   replace a sensitive plan variable value with `[redacted]` in streaming logs, archived JSONL and
   metadata, even though it is not a container env/secret.

## 3. Frozen Invariants

- **INV-1 Auth + CSRF**: all five endpoints live inside the `authed` chi group, therefore
  `bearerAuthMiddleware` and `originAntiCSRFMiddleware` apply. Missing/invalid bearer token → `401`.
- **INV-2 Zero-clue redaction**: when a variable is sensitive for any reason (`schema.Sensitive`,
  `spec.IsSensitive(plan snapshot value)`, or name in `ResolveVarsForPlan.SensitiveNames`), every
  response sets `sensitive = true` and `value = nil`. No mask, placeholder, length, prefix/suffix,
  byte count or default may be emitted. `is_set` still reports stored-or-known-non-null.
- **INV-3 Never leak via errors**: a fork/compile failure returns `422 {error}` whose text is scrubbed
  with the known sensitive leaves; variable values are never echoed.
- **INV-4 Server never reads the vars store directly**: the server calls `Backend.ListVars` /
  `UpsertVars` / `DeleteVar` / `ResolveVarsForPlan`, all of which delegate to `ConfigActor`.
- **INV-5 Immutable archive cache**: one in-memory entry per `PlanSHA256` (fallback `PlanBlobKey`),
  hard cap `128` (FIFO eviction), holding only `[]planner.VariableSchema` + the compiled
  `Plan.Context()["var"]` snapshot. No file handles and no temp paths survive a request; the temp
  extract dir is always removed. The mutex is never held across blob I/O.
- **INV-6 Single download on repeat**: N sequential `GET /runs/{id}/vars` for the same immutable plan
  perform exactly one `BlobStore.Get(planBlobKey)`.
- **INV-7 Fork isolation**: the new Run is preflighted with `Namespace = targetNS` and the **new**
  `RunID` only; no old run-scoped env/secret is copied or consulted. Run-scoped variables are never
  persisted by `persist_scope`.
- **INV-8 Fork fidelity**: the merge base is `ResolveVarsForPlan{Namespace: targetNS}` **without** the
  old `RunID`; every variable present in the original `Plan.Context()["var"]` but absent from that
  base and not overridden is restored from the snapshot (including sensitive ones). Request `vars`
  and `new_custom` win last.
- **INV-9 Golden owns validation**: the fork recompile only calls
  `LoadDirectoryContext` → `planner.NewSofaConfig` → `Init` → `RunPlan` → `ExportPlan` → `SaveArchive`.
  No variable type conversion, defaulting, `validation` evaluation or `for_each` expansion is
  re-implemented.
- **INV-10 Host sandbox parity**: fork applies the same `!DevMode && planHasHostSandbox` gate and the
  same message as `handleCreateRun` (`422`).
- **INV-11 Blob key parity**: upload uses `runs/<new_run_id>/plan/plan.sofaplan`; on `StartRun`
  failure the uploaded blob is deleted.
- **INV-12 Redaction handoff**: `node.StartOrResumeReq`/`DispatchSpec` carry `SensitiveVarValues`;
  `RunActor.prepareWorkerDispatchLocked` fills them from the loaded plan; the daemon appends them to
  `buildRequestRedactor`'s value list (never to `ResolvedEnv`) and uses the same redactor for the log
  pipeline and persisted metadata scrubbing.

## 4. Acceptance Scenarios

1. `PUT /vars` writes `parallelism=6` and `work_api_key="sk-live-xxx"` (sensitive) into `namespace`
   `default`; `GET /vars` returns both, with `work_api_key` having no `value` key; `DELETE
   /vars/parallelism` returns `{deleted:true}` and a second delete returns `{deleted:false}`.
2. Requests without the bearer token return `401`; `scope=bogus` returns `400`; writing a
   non-sensitive value over an existing sensitive name returns `409`.
3. `GET /runs/run-1/vars` returns the declared schema spine, `source_scope = plan_snapshot` for the
   snapshot values, `hcl_default` for default-only variables, and `unset` for a required variable with
   no value; a sensitive variable returns `sensitive=true`, no `value`, `is_set=true`.
4. Three sequential `GET /runs/run-1/vars` on a counting blob store perform exactly one `Get`; the
   129th distinct plan key evicts the oldest entry and the map never exceeds 128 entries.
5. `POST /runs/run-1/fork` with `parallelism: 0` (violating
   `validation { condition = var.parallelism >= 1 }`) returns `422` containing the validation
   message and starts no Run.
6. `POST /runs/run-1/fork` with `parallelism: 4`, `enable_opt: true`, `persist_scope: "namespace"`
   returns `201` with a new `run_id`; the exported plan contains `module.opt["1"]`; the original
   `api_key` snapshot value is still effective; no old run-scoped container secret reaches the new
   Run; and `parallelism`/`enable_opt` are persisted in the namespace scope.
7. Forking a plan whose exported nodes declare `sandbox { runtime = "host" }` outside `--dev` returns
   `422` with the `handleCreateRun` message.
8. A fork whose recompiled plan requires a container env/secret that exists only in the old
   run-scoped store fails preflight with `422` (old run secret must not satisfy the new Run).
9. `RunActor.prepareWorkerDispatchLocked` extracts marked sensitive string leaves; the daemon's
   redactor replaces the value with `[redacted]` in log text and persisted metadata, and the value is
   absent from `ResolvedEnv`.

## 5. Failure Cases

- `Backend` or `BlobStore` nil → `503`.
- Unknown run for `/runs/{run_id}/vars` and `/fork` → `404`.
- Malformed JSON body → `400`.
- Empty `entries` on `PUT /vars` → `400`.
- Missing `run_id` for `scope=run` → `400`.
- Blob download/extract/scan failure → `500` (with a scrubbed message when the failure is a compile
  diagnostic → `422`).
- `StartRun` rejection → blob deleted, `400` with the RunActor message (mirrors `handleCreateRun`).

## 6. Quality Gates

`gofmt -l .` clean, `go vet ./...`, `go test ./... -count=1`, and targeted
`go test ./internal/server/... ./internal/actor/run/... ./internal/actor/node/... ./internal/worker/daemon/... -count=1`.
