# `nib` — domain-agnostic distributed DAG substrate

`nib` is the reusable substrate extracted from `sofa`: a distributed, human-in-the-loop task and
DAG work-plane built on Dapr Actors, a zero-credential blob plane, and a domain-agnostic worker. It
carries **no software-factory or research domain model**. Products such as `sofa` and `r42` keep
their own HCL blocks, schemas, planners and node executors and share `nib` for everything else.

- **Current monorepo import path:** `github.com/lonegunmanb/sofa/nib/...`
- **Standalone extraction path:** `github.com/lonegunmanb/nib/...` (the `nib/` tree is already
  self-contained; `go run ./scripts/verify-nib-standalone.go` proves it can be cut out as one module)

## Dependency firewall

`nib/...` (including every `nib/..._test` package) must never import `github.com/lonegunmanb/sofa/internal/...`,
`.../cmd/...` or `.../tools/...`. The rule is enforced by `cmd/nibboundary` from
`scripts/check-go-quality.go` and locally by:

```bash
go run ./cmd/nibboundary ./nib/...
go list -deps ./nib/examples/checkpoint_failover | grep 'sofa/internal' # must print nothing
```

`[NIB002]` additionally forbids HCL/DAG libraries inside `nib/`, and `[NIB003]` locks the physical
standalone boundary: `nib/**` may import only `github.com/lonegunmanb/sofa/nib/...` from the sofa
module (never `sofa/internal`, `sofa/cmd`, `sofa/tools`, or `sofa/pkg`). The AgentHarness wire
contract lives in `nib/proto/nib/harness/v2/harness.proto` (`nib.harness.v2`), mirrored by the
TypeScript SDK copy in `nib/sdk/typescript/proto/nib/harness/v2/harness.proto`; both use
`option go_package = "github.com/lonegunmanb/nib/sdk/go/harnessv2;harnessv2"`. Independent
thin-forwarder SDKs live in `nib/sdk/{go,python,typescript}` (`nib/sdk/go` has its own `go.mod`) and
the black-box verifier in `nib/harness/verify`. The executor plugin wire contract lives in
`nib/proto/nib/executor/v1/executor.proto` (`nib.executor.v1`, generated Go package
`nib/pkg/nibexecutor/v1`).

## Layer map

`nib` is layered L0 → L3. Dependencies point downward only.

| Layer | Packages | Responsibility |
| :--- | :--- | :--- |
| **L0 foundation** | `brand`, `model`, `protocol`, `redact`, `blob` (+ `presigned`, `s3`), `checkpoint`, `daprhost`, `pgstore`, `pgmigrate`, `actor/relay`, `actorrt`, `actorspec`, `specgen`, `sched`, `sysinfo`, `devicehealth`, `spec`, `grpcutf8`, `internal/jsoncodec` | Product prefixes, zero-dependency task/plugin/run models, cross-actor handoff protocol, secret scrubbing, content-verified local/S3/presigned blob storage, checkpoint envelopes, Dapr host management (including `state.postgresql` v2 rendering/validation), PostgreSQL pool/DSN-redaction/Schema binding, advisory-lock versioned migration engine and read-only `VerifySchema` gate, model-driven actor runtime and codegen frontend, multidimensional/GPU/taint scheduler, hardware probing, shared spec primitives, protobuf UTF-8 sanitization |
| **L1 execution & tools** | `artifact`, `sandbox/spec`, `sandbox/runtime`, `harness` (+ `installer`, `runtime`, `spec`, `verify`), `provider`, `mcp`, `tool/gotool`, `tool/runtime`, `llmproxy`, `turnrt`, `plugin/installer`, `pkg/nibexecutor/v1`, `contracts/*` | Artifact specs/pins, multi-runtime sandboxes (Podman/Docker/nerdctl/katacontainer/gvisor, dual-root mounts, RSA-4096 sidecar mTLS, Git adapter seam), AgentHarness runtime/installers/verifier, model-provider retry policy, MCP config model, Go-tool compilation/caching and out-of-band tool IPC, per-attempt LLM proxy, controlled state-machine runtime, versioned plugin trust/cache, generated executor gRPC types, and formal actor/TurnGate/WorkerState specs |
| **L2 cluster & session** | `actor/registry` (+ `domain`), `actor/task` (+ `domain`), `actor/depgate` (+ `domain`, `runtime`), `actor/gen/{registry,task}`, `session` (+ `gen/turngate`), `worker`, `worker/executor` (+ `container`, `grpccontrol`, `process`), `worker/gen/workerstate`, `worker/daemon`, `worker/secrets`, `client` | Generated `ProcessRegistryActor` and `TaskActor` with their pure domains, dependency gate, session gate/diary/watchdog/redaction, standalone `TaskWorker`, unified `TaskExecutor` SPI, generated `TaskWorker` state machine, log archival and secret resolution, typed Go HTTP/WebSocket client |
| **L3 control plane & entrypoints** | `server`, `webui`, `web`, `cmd/nib`, `examples/checkpoint_failover` | Standalone HTTP/WebSocket work-plane server and actor host assembly, embedded Vue 3 UI, the `nib server` / `nib worker` / `nib wait` / `nib harness verify` CLI, and the real three-process checkpoint/failover example |

`nib/examples/checkpoint_failover` is the canonical standalone reference; see
[`examples/checkpoint_failover`](./examples/checkpoint_failover).

## AgentHarness plugins and TurnGate (Stage 14)

Stage 14 (`docs/stage14/README.md`, slices `232`–`252`) moves harness timing authority into `nib`
and locks the standalone boundary:

- **Protocol & SDKs:** `nib/proto/nib/harness/v2/harness.proto` is the single `nib.harness.v2`
  truth; plugins depend only on `nib/sdk/go` (standalone `go.mod`), the `nib-harness-sdk` Python
  wheel, or `@nib/harness-sdk` TypeScript package. Community guide and three iron laws:
  [`docs/harness-plugin-contract.md`](../docs/harness-plugin-contract.md).
- **Verified TurnGate:** pure Go spec `nib/contracts/turngate/turn_gate_spec.go` generates the
  in-memory state machine (`nib/session/gen/turngate`) and `TurnGate.tla`/`TurnGate.cfg` under
  `verification/tla/generated/`, machine-checked by TLC and cached in
  `verification/tla/generated/proofs.lock.json`. Regression coverage lives in
  `nib/session/turn_gate_regression_test.go` and runs with `-tags with_tla`; never pass `--force`
  for routine verification.
- **Plugin acceptance:** `nib/harness/verify` provides phase-1 static audit and phase-2 mock-LLM
  chaos verification (`go run ./nib/cmd/nib harness verify <plugin>`), unified in
  `nib/harness/verify/all_plugins_verify_test.go`.
- **Boundary gates:** `go run ./cmd/nibboundary ./nib/...` enforces `[NIB001]`–`[NIB003]`;
  `go run ./cmd/hookspurity ./internal/... ./nib/...` enforces pure domain packages.

## SPI seams you implement

A product supplies its domain; `nib` supplies orchestration. The seams below are the whole contract.

| Seam | Package | What a product provides |
| :--- | :--- | :--- |
| `brand.Config` | `nib/brand` | `AppName`, `PubSubName`, `EventTopicPrefix`, `EnvVarPrefix`, `PlanExtension`, `ToolPrefix`, `ContainerRootDir`. Zero values default to `brand.DefaultNib()`; `sofa` injects `brand.DefaultSofa()`, and `r42` defines its own brand without forking `nib/brand`. |
| `model.TaskSpec` / `OwnerRef` | `nib/model` | Pure-Go task description submitted to `nib server`: owner namespace, executor name, optional pinned `ExecutorRef` / `HostHelperRefs` (`PluginRef`) modeled and validated by the contract (`ExecutorRef.Source` is forwarded as `ExecutorSource` for registry matching; runtime resolution and activation are deferred to Stage 18 Track B), resources, payload, inputs, secret refs, dependencies and run metadata. |
| `executor.TaskExecutor` | `nib/worker/executor` | `Execute(ctx, AssignedTask, Runtime) (Outcome, error)`; optional `InteractiveExecutor` for side-channel streams. `Runtime` exposes checkpoints, artifacts, events, decisions, secrets, sandbox and host helpers. External executors speak `nib.executor.v1` (`nib/pkg/nibexecutor/v1`) and are launched with `--executor-plugin`. |
| `daprhost.NewActorStateManager` / `daprhost.Options` | `nib/daprhost` | Bind each actor to a managed Dapr client, or launch an embedded `daprd` + `scheduler`. Pass `nil` to select `actorrt.MemHarness` in tests. |
| `registry.Options` / `ProcessRegistryActor` | `nib/actor/gen/registry`, `nib/actor/registry` | Slot scheduling (wontonsched dimensions/GPU/taints), liveness and drain, durable outbox, and dynamic executor-source matching (`AllowedExecutorSources` / `ExecutorSource`). |
| `task` DTOs / `TaskActor` | `nib/actor/task`, `nib/actor/gen/task` | Task submission, checkpoints, decisions/interjections, pause/resume/cancel, terminal receipts, artifact pins and dependency transitions. |
| `worker.Options` / `TaskWorker` | `nib/worker` | Standalone worker runtime: lease/heartbeat, executor registry, sandbox policy, secret resolution, host-helper dispatch, blob/checkpoint/artifact wiring and graceful shutdown. |
| `sandboxruntime.GitAdapter` | `nib/sandbox/runtime` | The host Git boundary. A non-Git product may return opaque commit tokens and implement `AnchorBranchAtCommit` as a no-op; `sofa` supplies the real Git adapter through its host helper/executor plugin. |
| `artifact.Service` / `blob.Store` / `checkpoint` | `nib/artifact`, `nib/blob`, `nib/checkpoint` | Artifact packing/pinning, content-verified blob storage (local, S3, presigned) and two-phase checkpoint envelopes. |
| `server` client seams | `nib/server` | `TaskClient`, `TaskDepsClient`, `DepGateClient`, `RegistryClient`, `WorkerInvoker` and `WorkerInteractInvoker`; the server assembles `TaskActor`/`ProcessRegistryActor` and serves REST/WS plus `nib/webui`. |
| `client.Client` | `nib/client` | Typed Go HTTP/WebSocket SDK for `nib server` (submit/query/wait tasks, decisions, events and WS watches). |
| `harness/runtime` | `nib/harness/runtime` | Host-side AgentHarness session bridge, `hashicorp/go-plugin` AutoMTLS gRPC client, container/exec/host runners and per-attempt LLM proxy. |
| `plugin/installer` | `nib/plugin/installer` | Library seam for versioned plugin trust policy, normalized source path-segment allowlist, SHA-256 cache and verified extraction for pinned `model.PluginRef` releases (not yet wired into the static `nib worker` CLI). |

## Shared `nib` cluster (`sofa` + `r42`)

The intended production shape is one shared, product-neutral `nib` cluster: start `nib server` and
one or more `nib worker` processes first, then let each upper control plane (`sofa`, `r42`, ...)
register work onto the same pool. `nib` owns scheduling, retries, checkpoints, artifacts, events,
decisions and the WebUI; the control planes own their HCL schemas, planners, domain models and
executor plugins.

### 1. Start one cluster (shared discovery, scheduler and blob plane)

A `nib server` and a `nib worker` form one cluster only when they share the same Dapr discovery
state: the same external Dapr scheduler (`--external-scheduler`) and the same name-resolution
SQLite database (`--name-resolution-db`). The server and worker must also share the blob store
(`--blob-dir`) when they run on the same host, because each process has its own `--state-dir`.
The dual-mode integration test (`tests/integration/sofa_dual_mode_test.go`) is the canonical
reference for this one-host topology: it starts one shared scheduler with
`daprhost.NewManager(daprhost.Options{AppID: "dual-mode-scheduler", AppPort: 0, ...})`, passes
`SchedulerAddress()` to both processes, and points both at the same name-resolution DB and blob
directory. For a multi-host deployment, use an external Dapr control plane and shared storage;
`--redis-host` adds shared Pub/Sub but does not replace the shared scheduler/discovery DB.

Shared setup (run once). Start ONE shared Dapr scheduler separately (for example via
`nib/daprhost` as in the dual-mode test, or your external Dapr control plane), then use the same
three exported environment variables in both server and worker shells:

```bash
# Build the CLI once (or use `go run ./nib/cmd/nib ...`).
go build -o /tmp/nib ./nib/cmd/nib

# Override NIB_SCHEDULER_ADDR if the shared scheduler is not on the default example port.
export NIB_SCHEDULER_ADDR="${NIB_SCHEDULER_ADDR:-127.0.0.1:50001}"
export NIB_NR_DB="$PWD/.nib-cluster/nameresolution.db"
export NIB_BLOB_DIR="$PWD/.nib-cluster/blobs"

mkdir -p "$PWD/.nib-cluster"
cat > "$PWD/.nib-cluster/principals.json" <<'JSON'
[
  {"id": "sofa-controller", "token": "sofa-nib-token", "role": "controller", "namespaces": ["sofa"]},
  {"id": "r42-controller",  "token": "r42-nib-token",  "role": "controller", "namespaces": ["r42"]},
  {"id": "cluster-reader",  "token": "reader-token",   "role": "readonly",   "namespaces": ["*"]}
]
JSON
```

Shell A — shared control plane (leave running). Export the same `NIB_SCHEDULER_ADDR`, `NIB_NR_DB`
and `NIB_BLOB_DIR` in this shell:

```bash
/tmp/nib server \
  --listen 127.0.0.1:8080 \
  --state-dir "$PWD/.nib-cluster/server" \
  --app-id nib-server \
  --auth-principals-file "$PWD/.nib-cluster/principals.json" \
  --external-scheduler "$NIB_SCHEDULER_ADDR" \
  --name-resolution-db "$NIB_NR_DB" \
  --blob-dir "$NIB_BLOB_DIR"
```

Shell B — domain-agnostic worker (start after Shell A is listening). Export the same
`NIB_SCHEDULER_ADDR`, `NIB_NR_DB` and `NIB_BLOB_DIR`, and use a distinct `--state-dir`:

```bash
/tmp/nib worker \
  --id worker-1 \
  --app-id nib-worker-1 \
  --state-dir "$PWD/.nib-cluster/worker-1" \
  --external-scheduler "$NIB_SCHEDULER_ADDR" \
  --name-resolution-db "$NIB_NR_DB" \
  --blob-dir "$NIB_BLOB_DIR" \
  --allow-host-sandbox \
  --executor-plugin /path/to/sofa-executor \
  --executor-plugin /path/to/r42-executor \
  --host-helper-plugin git-credential=/path/to/sofa-executor \
  --host-helper-legacy-git-scope \
  --secret-allowed-namespaces sofa,r42
```

- `--executor-plugin` is repeatable/comma-separated (env `NIB_WORKER_EXECUTOR_PLUGINS`) and
  launches each configured local `nib.executor.v1` binary at worker startup. Each plugin performs
  the handshake and advertises the exact executor names it serves; the worker registers those
  names and dispatches a task by its `TaskSpec.Executor` name. One process is launched per
  configured binary per worker; the CLI does not create a separate process per tenant namespace.
- `--host-helper-plugin <name>=<binary>` is repeatable/comma-separated (env
  `NIB_WORKER_HOST_HELPER_PLUGINS`) and registers static trusted host helpers. The helper name
  must match `^[a-z0-9][a-z0-9-]{0,63}$`; a task requests it through its host-helper secret refs,
  and the host invokes `<binary> host-helper <name>` without allowing arbitrary arguments.
- `--host-helper-legacy-git-scope` is only for existing `sofa` `TokenRef` / `SSHKeyRef` Git
  credential refs that still use the legacy `git_cred_helper` secret scope. New helpers use the
  default `host_helper` scope.
- `--secret-allowed-namespaces sofa,r42` authorizes host secret resolution for those
  `Owner.Namespace` values; `--secret-shared-sources` opts specific host secret sources into
  cross-namespace sharing.
- `--allow-host-sandbox` advertises host-mode sandbox capability. It is required when tasks use
  `sandbox.runtime = "host"` (the `sofa` dual-mode workflow does); omit it for clusters that only
  run container sandboxes.
- `--server-url` / `--server-token` are optional distributed blob-presigning settings; they are
  not how a worker joins the cluster. A worker joins through the shared Dapr scheduler and
  name-resolution DB. For multi-host deployments, also configure shared Pub/Sub with
  `--redis-host` (and optional `--redis-password`, `--redis-tls`) on both server and workers, or
  use an external Dapr control plane. `--dev` permits tokenless loopback only.

### 2. Namespace authentication and isolation

`nib server --api-token` creates the legacy wildcard admin principal (`namespaces: ["*"]`). For a
shared cluster, use `--auth-principals-file` (env `NIB_AUTH_PRINCIPALS_FILE`) with JSON principals:

```json
[
  {"id": "sofa-controller", "token": "...", "role": "controller", "namespaces": ["sofa"]},
  {"id": "r42-controller",  "token": "...", "role": "controller", "namespaces": ["r42"]},
  {"id": "cluster-reader",  "token": "...", "role": "readonly",   "namespaces": ["*"]}
]
```

Roles are `admin`, `controller` and `readonly`. The `namespaces` allowlist is enforced against
`TaskSpec.Owner.Namespace` on REST/WebSocket operations, so `sofa` tokens can only submit and read
`sofa` tasks while `r42` tokens are confined to `r42` tasks. Workers join the shared control plane
through the shared Dapr scheduler/discovery state and resolve secrets only for namespaces allowed
by `--secret-allowed-namespaces`. The same namespace is also the unit for sandbox policies and
blob key enforcement.

### 3. How `sofa` and `r42` share one pool

1. **Start `nib` first:** `nib server` uses `brand.DefaultNib()` for any zero-value brand
   (`AppName: "nib"`, `PubSubName: "nib-pubsub"`, `EventTopicPrefix: "nib"`, `EnvVarPrefix:
   "NIB_VAR_"`, `PlanExtension: ".nibplan"`, `ToolPrefix: "nib_"`, `ContainerRootDir: "/.nib"`).
   `sofa` explicitly injects `brand.DefaultSofa()` at its own boundaries and `r42` injects its own
   `brand.Config`, so neither product renames the other's Dapr components, pubsub topics, env
   prefixes or container roots.
2. **Submit `model.TaskSpec`s:** both control planes submit to the same `nib server` (via
   `nib/client` or REST/WS), setting `Owner.Namespace` to `"sofa"` or `"r42"`, `Executor` to the
   product executor name, and optional `ExecutorRef` / `HostHelperRefs`. Product HCL,
   `.sofaplan`/`.r42plan` archives and DAG planning remain in the control planes; only the neutral
   task contract crosses the boundary.
3. **Join `sofa` with its own namespace-scoped `NIB_API_TOKEN`:** run `sofa server --nib-endpoint
   http://127.0.0.1:8080` with `NIB_API_TOKEN` set to the `sofa-controller` principal's token and
   point `--blob-dir` at the shared blob directory when `sofa` and `nib` are co-located:

   ```bash
   export NIB_API_TOKEN="sofa-nib-token"   # token for the sofa-controller principal above
   export SOFA_API_TOKEN="sofa-api-token"
   /tmp/sofa server --dev \
     --listen 127.0.0.1:8090 \
     --state-dir "$PWD/.sofa-state" \
     --blob-dir "$NIB_BLOB_DIR" \
     --api-token "$SOFA_API_TOKEN" \
     --nib-endpoint http://127.0.0.1:8080
   ```

   `sofa` does not launch a local worker in `--nib-endpoint` mode; its tasks run on the shared
   `nib worker` pool.
4. **Submit `r42` work with its own principal:** `r42` talks to the same `nib server` with the
   `r42-controller` token and sets `Owner.Namespace = "r42"`. Map `R42_NIB_TOKEN` to that
   principal's token before running the example:

   ```bash
   export R42_NIB_TOKEN="r42-nib-token"
   ```

   Then submit with `nib/client`:

   ```go
   c := client.New("http://127.0.0.1:8080", os.Getenv("R42_NIB_TOKEN"))
   resp, err := c.SubmitTask(ctx, model.TaskSpec{
       TaskID:     "r42-demo-1",
       Owner:      model.OwnerRef{Namespace: "r42", Kind: "r42.node", ID: "run-demo"},
       Executor:   "r42.demo.v1",
       Generation: 1,
       Payload:    json.RawMessage(`{}`),
   }, client.SubmitTaskOptions{})
   ```

   `nib/client` fills the submit window (`issued_at`/`submit_deadline`) automatically. The
   `r42-controller` principal cannot submit `sofa` tasks, and the `sofa-controller` principal
   cannot submit `r42` tasks.
5. **Route by advertised executor name:** `ProcessRegistryActor` matches the task's `Executor`
   (and optional `ExecutorSource` against a worker's `AllowedExecutorSources`) against the
   executor names advertised by each worker's `--executor-plugin` handshakes. A `sofa` task lands
   only on a worker advertising the `sofa` executor; an `r42` task likewise. The current CLI
   launches the configured local plugin binaries and dispatches by advertised executor name.
6. **Use the neutral client surface:** both products can use `nib/client` (Go) or the REST/WS API
   for task submission, decisions, artifact downloads, event watches and worker projections.
   `nib server` embeds `nib/webui` for cluster-wide observation, filtered by namespace.

### 4. Versioned plugin selection: current contract vs. deferred wiring

The current `nib worker` CLI is the static launcher described above. It does **not** yet consume
`TaskSpec.ExecutorRef` or `TaskSpec.HostHelperRefs` to select, pin, download, verify, or launch a
versioned plugin binary, and it does not spawn one plugin process per `(tenant namespace, executor)`
identity. `nib/model.PluginRef` and `nib/plugin/installer` define the immutable cross-platform
`(source, version, os_arch -> sha256)` model, normalized source allowlist, and verified cache, and
`TaskSpec.ExecutorRef.Source` is forwarded as `ExecutorSource` for registry-side source matching.
The following remain deferred to Stage 18 Track B (`303a`–`305`) and must not be assumed by
operators today:

- runtime version resolution or pinned `ExecutorRef` binary selection by the worker;
- dynamic activation of `HostHelperRefs` (only static `--host-helper-plugin` registrations are
  invoked today);
- per-namespace plugin process pools and source-aware runtime wiring;
- cryptographic plugin signing (current trust is the source allowlist plus mandatory SHA-256).

Use `--executor-plugin` with local binaries and `--host-helper-plugin` with static helpers for
working commands today.

The static routing contract is directly testable: launch one worker with two local fixture
executors advertising distinct names (for example `sofa.demo.v1` and `r42.demo.v1`), then submit a
task from each namespace with the corresponding `TaskSpec.Executor`. The worker advertises both
names and dispatches each task to the matching fixture; existing coverage for multiple advertised
executors lives in `nib/cmd/nib/worker_cmd_schema_test.go` and `nib/worker/worker_test.go`.

## External Dapr + PostgreSQL

Local and managed deployments keep the embedded `daprhost` + SQLite/local-file defaults. For an
external Dapr sidecar with PostgreSQL, all `nib` persistence surfaces (Decisions, Artifact Pins,
Runs, Executor Schemas, Event Journal, and Dapr actor state through `state.postgresql` v2) live in
PostgreSQL and no local `actor-state.db`, `nameresolution.db`, `nib-decisions.json`,
`artifact-pins.json`, `nib-runs.json`, `nib-schemas.json` or `nib-events.jsonl` is created.

1. Run the one-shot migration job once per database/schema (never from the server process):

   ```bash
   export NIB_POSTGRES_DSN='postgres://nib_migrator:...@db:5432/sofa?sslmode=require'
   go run ./nib/cmd/nib db migrate --create-schema --postgres-schema=nib --json
   go run ./nib/cmd/nib db status --postgres-schema=nib --json
   ```

   `db migrate` acquires a per-schema advisory lock, initializes an empty schema to the built-in
   version, applies pending versions incrementally, and returns `action: "up_to_date"` on an
   idempotent re-run. `--dry-run` reports pending versions without DDL; `db status` is read-only.
   Both commands accept `--postgres-dsn` or `NIB_POSTGRES_DSN`, `--postgres-schema` or
   `NIB_POSTGRES_SCHEMA` (default `public`), `--connect-timeout`, and `--json`; password material is
   redacted from all diagnostics.
2. Start `nib server` against the external sidecar with PostgreSQL stores:

   ```bash
   export NIB_POSTGRES_DSN='postgres://nib_runtime:...@db:5432/sofa?sslmode=require'
   go run ./nib/cmd/nib server \
     --dapr-grpc-port=50001 \
     --store-backend=postgres \
     --postgres-schema=nib \
     --blob-dir=/var/lib/nib/blobs
   ```

   `--store-backend=postgres` selects PostgreSQL for all five stores (individual
   `--decision-store-backend`, `--pin-store-backend`, `--run-store-backend`,
   `--schema-store-backend`, and `--event-journal-backend` flags can override per store).
   On startup the server performs only a read-only `VerifySchema` check and fails fast with
   guidance to run `nib db migrate` when the schema is uninitialized, outdated, too new, corrupted,
   or checksum-mismatched; it never executes DDL. External Dapr mode uses native discovery, so it
   never generates `dapr-config.yaml` or `nameresolution.db`.
3. Deploy with the three-role least-privilege model (`nib_migrator` for the migration Job,
   `nib_runtime` with zero DDL for servers, and `dapr_state` restricted to Dapr's actor tables) and
   the `secretKeyRef` component template under
   [`../deploy/external-dapr-postgres`](../deploy/external-dapr-postgres). The same PostgreSQL
   configuration and startup gate apply to the distributed `sofa server --store-backend=postgres`
   control plane.
   The Kubernetes reference builds a combined image from
   `deploy/external-dapr-postgres/Dockerfile` that installs both `sofa` and `nib`; use `nib` for
   work-plane commands and `sofa` for control-plane commands rather than a sofa-only release image.

## Minimal assembly

`nib/examples/checkpoint_failover` is the canonical reference. It registers the pure-compute
`nib.demo.v1` built-in executor, submits through the independent Go client, and runs a real
three-process topology (`nib server` plus two `nib worker` processes) that survives a real
`SIGKILL` of the lease-holding worker, resumes from the last verified checkpoint on the second
worker, and preserves the terminal receipt and artifact across a server restart:

```text
nib/cmd/nib server + nib/cmd/nib worker (x2)
  -> nib/client submit + nib/model.TaskSpec
  -> nib/actor/gen/task TaskActor + nib/actor/gen/registry ProcessRegistryActor
  -> nib/worker TaskWorker + nib/worker/executor TaskExecutor (nib.demo.v1)
  -> nib/blob + nib/checkpoint + nib/artifact (presigned, SHA-256 verified)
  -> nib/server REST/WS + nib/webui
```

The end-to-end test runs the whole loop with **zero external services** beyond pinned Dapr
binaries:

```bash
go test ./nib/examples/checkpoint_failover/... -v -count=1
```

The CLI entrypoints are `nib server`, `nib worker`, `nib wait <task_id>`,
`nib db migrate|status` and `nib harness verify <plugin>` under `nib/cmd/nib` (for example,
`go run ./nib/cmd/nib harness verify /path/to/plugin`).

## Adopting `nib` from `r42` (or `sofa`)

1. Depend on `github.com/lonegunmanb/sofa` today (or `github.com/lonegunmanb/nib` after extraction).
2. Define your own `brand.Config` (for `r42`, e.g. `AppName: "r42"`, your plan suffix, env prefix,
   tool prefix and container root). Do not fork `nib/brand`; pass the value into every seam that
   accepts one. `sofa` passes `brand.DefaultSofa()`.
3. Keep HCL blocks and planning in the product. Convert planned work into `model.TaskSpec` values
   (owner namespace, executor, resources, payload, inputs, secret refs, dependencies, optional
   pinned plugin refs) and submit them to `nib server` with `nib/client` or the REST API.
4. Implement `executor.TaskExecutor` (and `InteractiveExecutor` when real-time interaction is
   needed) as your product executor, build it as a standalone `nib.executor.v1` plugin binary, and
   register it with `--executor-plugin`. Implement the host-helper subcommand for Git/credential
   access and register it with `--host-helper-plugin <name>=<binary>`. For non-Git products,
   implement `sandboxruntime.GitAdapter` with opaque commit tokens or a no-op anchor.
5. Use `nib/blob` + `nib/checkpoint` + `nib/artifact` for storage and verification, and
   `nib/worker.Options`/`nib/worker` when embedding the worker in-process.
6. Choose a deployment shape:
   - **single process / tests:** `actorrt.MemHarness`, local blob store, in-process `nib/server` and
     `nib/worker`;
   - **shared cluster:** `nib server` + one or more `nib worker` processes sharing a Dapr
     scheduler/discovery backend (the three-process `nib server` + two `nib worker`
     checkpoint/failover topology in `nib/examples/checkpoint_failover` is a real example),
     Redis pubsub for multi-host, namespace-scoped bearer principals, and product executor
     plugins.
7. Embed `nib/server` (and `nib/webui` if needed) for the control plane, mounting product-only
   routes through its extension hooks.

## Verification

```bash
gofmt -w nib/...
go test ./nib/... -count=1
go test ./nib/examples/checkpoint_failover/... -v -count=1
go run ./cmd/nibboundary ./nib/...
go run ./cmd/hookspurity ./internal/... ./nib/...
go test -race ./tests/arch/... -v -run TestStage17NibPurity
go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression
bash scripts/verify-tla.sh
go run ./scripts/verify-nib-standalone.go -skip-web
go run ./scripts/verify-nib-standalone.go
go run ./scripts/check-go-quality.go
```

`scripts/verify-nib-standalone.go` copies `nib/` into a temporary standalone module
`github.com/lonegunmanb/nib`, rewrites Go imports and `proto/nib/executor/v1/executor.proto`'s
`go_package`, asserts every standalone `.proto` file has zero `sofa/` import paths, builds
`./cmd/nib`, and runs every package with `-race` and zero skip filters. On success it prints the
one-click extraction release checklist.

## One-click extraction release checklist

`nib/` stays in the monorepo until the cutover; root `go.mod` remains
`module github.com/lonegunmanb/sofa`.

1. Run `go run ./scripts/verify-nib-standalone.go -keep-temp` (without `-skip-web`) until green.
   The gate prints the same checklist and proves the temporary standalone module builds offline
   with `GOPROXY=off`, `GOWORK=off`, and `GOTOOLCHAIN=local`. Because `-keep-temp` retains the
   temporary tree, the gate prints `kept temporary directory <baseDir> (standalone module
   <tmpDir>)`; use that emitted `<tmpDir>` path as the prepared standalone source tree. The
   retained temporary module is the prepared source tree: copy its prepared files rather than
   regenerating the rewrites by hand.
2. Prepare the standalone source tree `github.com/lonegunmanb/nib` from that retained `<tmpDir>`:
   - Copy the gate-prepared root `go.mod`/`go.sum` (module renamed to `github.com/lonegunmanb/nib`,
     sofa-only dependencies removed, `sdk/go` required and locally replaced) and the rewritten
     `nib/` files into the standalone root; keep `sdk/go/go.mod` as a nested module.
   - The gate has already applied the Go import rewrites (`github.com/lonegunmanb/sofa/nib/...` ->
     `github.com/lonegunmanb/nib/...`) and rewritten
     `proto/nib/executor/v1/executor.proto`'s `go_package` to
     `github.com/lonegunmanb/nib/pkg/nibexecutor/v1;nibexecutorv1`. If you must regenerate the
     tree manually, apply those same rewrites before tagging.
3. Publish the nested Go SDK tag FIRST:
   `git tag sdk/go/vX.Y.Z && git push origin sdk/go/vX.Y.Z`.
4. Pin the root module's SDK requirement to the published nested tag BEFORE tagging the root:
   `go mod edit -require=github.com/lonegunmanb/nib/sdk/go@vX.Y.Z` (or edit `go.mod` to
   `require github.com/lonegunmanb/nib/sdk/go vX.Y.Z`). A local
   `replace github.com/lonegunmanb/nib/sdk/go => ./sdk/go` may remain for local builds; downstream
   consumers ignore replace directives and resolve `sdk/go vX.Y.Z` from the module proxy.
5. Publish the root module tag SECOND:
   `git tag vX.Y.Z && git push origin vX.Y.Z`.
6. Optionally publish matching `nib-harness-sdk` (Python) and `@nib/harness-sdk` (npm) packages at
   the same `vX.Y.Z` version.
7. In `sofa` and `r42`: update `go.mod` to `require github.com/lonegunmanb/nib vX.Y.Z` (plus
   `github.com/lonegunmanb/nib/sdk/go vX.Y.Z` where needed) and rewrite
   `github.com/lonegunmanb/sofa/nib/...` imports to `github.com/lonegunmanb/nib/...`.
8. Re-run `go run ./scripts/verify-nib-standalone.go` and `go run ./scripts/check-go-quality.go`
   downstream before cutting the release.
