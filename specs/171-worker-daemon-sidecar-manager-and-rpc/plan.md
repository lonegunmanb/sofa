# Implementation Plan: `171-worker-daemon-sidecar-manager-and-rpc`

**Branch**: `171-worker-daemon-sidecar-manager-and-rpc`

**Spec**: [spec.md](./spec.md)

**Blueprint**: `docs/stage11/171-worker-daemon-sidecar-manager-and-rpc.md`

## Technical Context

- **Language/Version**: Go 1.27 (module `github.com/lonegunmanb/sofa`)
- **Primary deps**: `internal/worker/runner` (slice 170 `LiveSessionRegistry`,
  `LiveSessionRecord`, `SidecarExecutor`, `NodeExecutionRequest.LiveSessions`),
  `internal/harness/runtime` (`Session`, `Event`, `EventKind`, `TurnSummary`),
  `internal/redact` (`Redactor.Scrub`, `Redactor.ScrubStreamChunk`), `dapr/go-sdk`
  (`common.ServiceInvocationHandler`, `daprclient.Client`), `github.com/google/uuid`.
- **Storage**: none — the sidecar history lives in worker memory for the lifetime of the node slot.
- **Testing**: Tier 1 only. The sidecar opener is an injected interface and the Dapr service/client
  boundaries are faked, so no container runtime, plugin process, or network is required.
- **Constraints**: no `internal/actor/**`, `internal/server/**`, `internal/cli/**`,
  `internal/mcpserver/**`, `web/**`, `plugins/**`, `NodeContainerSpec`, or `wontonsched` change; no
  write to `nodeLogPipeline`, the BlobStore main log, or `daemon.EventsTopic`.

## Constitution Check

- **`golden` untouched** — no HCL/planning code is involved.
- **Pure boundaries** — `SidecarManager` is a plain Go type that depends only on the injected
  `PubSubPublisher` and `SidecarOpener`; it never imports a container CLI or Dapr transport beyond
  the existing abstractions.
- **Runtime safety invariants** — read-only isolation is inherited from slice 170 (mounts and tool
  gates), never from a prompt; every sidecar turn is bounded by a hard timeout.
- **Zero main-pipeline pollution** — the manager publishes exclusively to `SidecarEventsTopic`
  through the daemon's existing `PubSubPublisher`; it has no reference to `nodeLogPipeline`.
- **Red → Green → Refactor** — the failing test file was written first and observed failing
  (undefined symbols) before any production code was added.

## Phase 0 - Research / Evidence

- `internal/worker/daemon/daemon.go:runNodeTask` builds the per-task `*redact.Redactor` from
  `SecretKeys`/`ResolvedEnv`/`Auth`/`ModelProviders`/`SecretValues` and owns the task context
  (`handleStartNodeInvocation` creates `taskCtx, cancel := context.WithCancel(...)`), which is the
  natural node-lifetime bound for a sidecar slot.
- `nodeTaskKey(runID, nodeAddr, epoch)` already defines the canonical slot identity in the daemon;
  the manager mirrors that triple.
- `RunnerNodeExecutor.ExecuteNode` forwards `runner.NodeExecutionRequest` verbatim, so
  `NodeExecutionRequest.LiveSessions` reaches `WorkerRunner.Run` with no adapter change.
- `harnessruntime.Session.RunTurn(ctx, prompt, onEvent)` returns `(TurnSummary, error)` and honours
  context cancellation; `TurnSummary.FinalContent` is the final assistant text.
- `EventKind` streaming kinds are `EventAssistantMessageDelta`, `EventAssistantReasoningDelta`,
  `EventToolExecutionStart`, `EventToolExecutionComplete`.
- `Redactor.ScrubStreamChunk(raw []byte, maxHoldback int) (string, []byte)` returns the scrubbed
  prefix plus the raw tail that must be prepended to the next chunk; `MaxPatternLen()-1` bounds the
  effective holdback. `redact.Placeholder` is `"[redacted]"`.
- `daprclient.Client.InvokeMethodWithContent(ctx, appID, method, verb, *DataContent)` is the exact
  call shape already used by `internal/actor/run/types.go` for `execute_action` / `poll_trap`.
- `abort_node` deletes the task from `d.nodeTasks` and cancels its context; `selfFenceAndRotate`
  drains every task cancel; `Stop` cancels the loop plus every task — the four mandated cleanup
  paths.

## Phase 1 - Design

### 1. `sidecar_types.go`

```go
const SidecarEventsTopic = "sofa.node.sidecar"

const (
    SidecarEventTurnStarted      = "sidecar.turn_started"
    SidecarEventDelta            = "sidecar.delta"
    SidecarEventReasoningDelta   = "sidecar.reasoning_delta"
    SidecarEventToolStart        = "sidecar.tool_start"
    SidecarEventToolComplete     = "sidecar.tool_complete"
    SidecarEventTurnCompleted    = "sidecar.turn_completed"
    SidecarEventTurnFailed       = "sidecar.turn_failed"
    SidecarEventSessionClosed    = "sidecar.session_closed"
)

const (
    SidecarErrorInvalidArgument = "INVALID_ARGUMENT"
    SidecarErrorNodeNotRunning  = "NODE_NOT_RUNNING"
    SidecarErrorSessionNotFound = "SESSION_NOT_FOUND"
    SidecarErrorUnsupported     = "UNSUPPORTED_CAPABILITY"
    SidecarErrorBusy            = "SIDECAR_BUSY"
    SidecarErrorInternal        = "INTERNAL" // unclassified fallback, never a bare transport error
)
```

DTOs: `SidecarEvent`, `SidecarTurnRecord`, `SidecarAskRequest/Response`,
`SidecarGetRequest/Response` (+`SidecarSessionStatus`), `SidecarResetRequest/Response`. Every
response embeds `ErrorCode`/`Error` (`omitempty`).

Business failures use one unexported wrapper `*sidecarBusinessError{code, err}` with
`Unwrap()`, so callers can use `errors.Is(err, ErrSidecarBusy)` **and** `SidecarErrorCode(err)`.

### 2. `sidecar_manager.go`

```go
type SidecarSession interface {
    ID() string
    RunTurn(ctx context.Context, prompt string, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error)
    Close(ctx context.Context) error
}

type SidecarOpener interface {
    Open(ctx context.Context, rec runner.LiveSessionRecord) (SidecarSession, error)
}
```

State machine per slot:

```go
type sidecarSlot struct {
type sidecarSlot struct {
    runID, nodeAddr string
    epoch           int64
    ctx             context.Context                 // node execution context
    sessions        *runner.LiveSessionRegistry
    redactor        *redact.Redactor
    opMu            chan struct{}                   // one-slot lifecycle lock (bounded acquire)
    mu              sync.Mutex                      // state
    removed         bool                            // slot was unregistered and torn down
    idleSeq         uint64                          // fences stale idle timers
    claim           *sidecarClaim                   // non-nil ⇔ busy (handshake or turn in flight)
    session         SidecarSession                  // the single attached sidecar
    role, sourceID  string                          // role/source session of `session`
    turns           []SidecarTurnRecord
    idle            *time.Timer
}
```

- **Claim before handshake**: `Ask` acquires `opMu`, decides (reuse / preempt / fork), then under
  `mu` claims `busy` + a cancellable turn context, and only then releases `opMu` to perform the
  container start + `OpenSession`. A competing same-role ask therefore sees `claim != nil` and
  returns `SIDECAR_BUSY` immediately, while a reset/role-switch cancels `claim.cancel()` without
  waiting for the handshake.
- **One-step preemption** is `detach` (under `mu`) → `cancel` → bounded `wait(done)` → `Close` →
  publish `sidecar.session_closed` → clear `turns`; it runs under `opMu`, so two concurrent
  preemptions serialize and never open two containers.
- **Claim ownership**: a claim's goroutine is the only closer of its own `done` channel; it closes a
  freshly opened session itself when its claim is no longer current (preempted/closed mid-handshake)
  and never closes a session the preemptor already detached.
- **Turns** run in a background goroutine under `context.WithTimeout(claim.ctx, turnTimeout)`; the
  stream callback keeps one `pending []byte` tail per delta channel and uses
  `ScrubStreamChunk`, flushing the residue with `Scrub` at turn end.
- **Idle reclaim** starts when the claim is released and the session is still current; the timer
  re-acquires `opMu` and only closes when the session is still the same instance and no claim exists.
- `CleanupNode`/`CleanupAll` detach the slot from the map first (so the owner is unique), mark it
  removed, then tear down; a failed bounded `opMu` acquire falls back to an unguarded detach so
  cleanup is never skipped.
- Two concurrent resetting asks: `opMu` serialises them, the preemptor waits (bounded) for the
  cancelled claim to unwind before it forks, so only one handshake is ever in flight; the preempted
  ask receives a typed `SIDECAR_BUSY` rejection.

### 3. `sidecar_client.go`

`InvokeSidecarAsk/Get/Reset(ctx, client, appID, req)` marshal the request, call
`InvokeMethodWithContent(..., "POST", ...)`, return transport errors untouched, decode the payload,
and surface `error_code` as `*SidecarRPCError`.

### 4. `daemon.go` wiring

- `Options.SidecarManager`; `New` builds the default manager from `PubSub`/`PubSubName`.
- `RegisterHandlers` adds `sidecar_ask` / `sidecar_get` / `sidecar_reset`; each handler maps a
  business error into the JSON envelope and returns `nil` as the Go error.
- `runNodeTask` creates `runner.NewLiveSessionRegistry()`, registers the slot with the task context
  and the task redactor, defers `CleanupNode`, and sets `execReq.LiveSessions`.
- `handleAbortNodeInvocation`, `selfFenceAndRotate`, and `Stop` call the cleanup paths.

## Phase 2 - Verification

1. `gofmt -l` on the touched packages.
2. `go vet ./internal/worker/... ./internal/redact/...`
3. `go test ./internal/worker/... -count=1`
4. `go test ./... -count=1`
5. `go run ./scripts/check-go-quality.go`
