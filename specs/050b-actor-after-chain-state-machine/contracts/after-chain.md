# 050b — Contracts

All types live in `internal/actor/run` unless stated otherwise. No `internal/server` wiring in this
slice.

## 1. `WorkerActionDispatcher` (RunActor → worker daemon)

```go
// internal/actor/run/types.go
type WorkerActionDispatcher interface {
    ExecuteAction(ctx context.Context, appID string, req daemon.ExecuteActionRequest) (daemon.ExecuteActionResponse, error)
}

// Dapr-backed adapter (mirrors daprMergeWorkerDispatcher).
func NewDaprWorkerActionDispatcher(clientProvider func() daprclient.Client) WorkerActionDispatcher
```

Wire contract: Dapr service invocation `POST /v1.0/invoke/<appID>/method/execute_action`, body
`json(daemon.ExecuteActionRequest)`, response `json(daemon.ExecuteActionResponse)` — the route
already registered by `internal/worker/daemon` (`"execute_action"`).

Injected through `RunOptions.ActionDispatcher`. When nil, after-step dispatch is treated as a
transport failure (the step fails; the run fails) instead of silently dropping work.

## 2. `OnAfterStepResult` (worker/driver → RunActor)

```go
// Request (fencing token = RunID + HostNodeAddr + Epoch + StepIndex).
type AfterStepResultNotification struct {
    RunID         string  `json:"run_id"`
    HostNodeAddr  string  `json:"host_node_addr"`
    Epoch         uint64  `json:"epoch,omitempty"`
    StepIndex     int     `json:"step_index"`
    Succeeded     bool    `json:"succeeded"`
    Output        *WireValue `json:"output,omitempty"`
    UpdatedURL    string  `json:"updated_url,omitempty"`
    UpdatedBranch string  `json:"updated_branch,omitempty"`
    UpdatedSHA    string  `json:"updated_sha,omitempty"`
    ErrorMessage  string  `json:"error_message,omitempty"`
}

type OnAfterStepResultResp struct {
    Accepted     bool      `json:"accepted"`
    Duplicate    bool      `json:"duplicate,omitempty"`
    IgnoredStale bool      `json:"ignored_stale,omitempty"`
    RunStatus    RunStatus `json:"run_status"`
    ErrorCode    string    `json:"error_code,omitempty"`
    ErrorMessage string    `json:"error_message,omitempty"`
}

// RunActor RPC.
func (a *RunActor) OnAfterStepResult(ctx context.Context, notice *AfterStepResultNotification) (*OnAfterStepResultResp, error)
```

Semantics:

| Condition | Result |
|-----------|--------|
| run missing / `DELETED` / terminal | `IgnoredStale: true`, no mutation |
| `HostNodeAddr` not in `st.Nodes` | `ErrorCode = NOT_FOUND` |
| `notice.Epoch > 0 && rec.CurrentEpoch > notice.Epoch` | `IgnoredStale: true`, no mutation |
| `StepIndex` out of range | `Duplicate: true`, no mutation |
| step status != `RUNNING`/`QUEUED_SLOT` | `Duplicate: true`, no mutation |
| success | step `SUCCEEDED`, `Output`/`Updated*` stored, mirror, `Reconcile` |
| failure | step `FAILED` + message, host `FAILED`, run `FAILED`, mirror, no reconcile |
| all steps `SUCCEEDED` | apply last non-empty `(UpdatedBranch, UpdatedSHA)`, host `SUCCEEDED`, mirror, `Reconcile` |

`RunClientStub.OnAfterStepResult` exposes the same signature for Dapr clients (parity hook for
`050c`; deliberately not registered in `internal/server`).

## 3. `NodeController.RecordAfterSteps` (RunActor → NodeActor read model)

```go
// internal/actor/run/types.go (interface addition)
RecordAfterSteps(ctx context.Context, runID, canonicalNodeAddr string, req *node.RecordAfterStepsReq) (*node.RecordAfterStepsResp, error)

// internal/actor/node/types.go
type AfterStepRecord struct {
    Index         int             `json:"index"`
    Address       string          `json:"address"`
    Kind          string          `json:"kind"`
    Status        NodeStatus      `json:"status"`
    Output        json.RawMessage `json:"output,omitempty"`
    UpdatedURL    string          `json:"updated_url,omitempty"`
    UpdatedBranch string          `json:"updated_branch,omitempty"`
    UpdatedSHA    string          `json:"updated_sha,omitempty"`
    ErrorMessage  string          `json:"error_message,omitempty"`
}

type RecordAfterStepsReq struct {
    AfterSteps []AfterStepRecord `json:"after_steps"`
}

type RecordAfterStepsResp struct {
    Recorded int        `json:"recorded"`
    Status   NodeStatus `json:"status"`
}
```

Guarantees:

- whole-slice replace, idempotent, persisted in `node_actor_v1` under `after_steps`;
- no epoch/status state machine; the RunActor is authoritative;
- `NodeActor.GetState` returns a deep copy of the slice;
- `daprNodeController.RecordAfterSteps` invokes the actor method through `node.ClientStub`.

## 4. Pure helpers (`internal/actor/run/after_chain.go`)

```go
func seedAfterChainLocked(st *persistedRunState, loaded *plan.LoadedArchive, rec *nodeStateRecord) (bool, error)
func callerForHost(rec *nodeStateRecord, node plan.NodeSpec, instance string) applyeval.CallerState
func predecessorOutputs(rec *nodeStateRecord, upto int) ([]applyeval.AfterStepOutput, error)
func buildAfterStepRequest(ctx context.Context, st *persistedRunState, loaded *plan.LoadedArchive,
    currentPlan *plan.Plan, parentPlans []*plan.Plan, modulePrefix string, rec *nodeStateRecord,
    node plan.NodeSpec, instance string, step AfterStepRecord,
    hclCtx *hcl.EvalContext) (daemon.ExecuteActionRequest, error)
func selectHealthyWorker(procs []registry.ProcessRecord) (registry.ProcessRecord, bool)
func hasIncompleteAfterChain(rec *nodeStateRecord) bool
func allAfterStepsSucceeded(rec *nodeStateRecord) bool
func hasInFlightAfterStep(rec *nodeStateRecord) bool
```

These take no Dapr client and perform no RPC, so Tier-1 tests exercise them through the actor.

## 5. Request construction contract (`execute_action`)

| Field | Source |
|-------|--------|
| `RunID` | `st.RunID` |
| `HostNodeAddr` | host canonical address (`dynamic_worker.x[key]` for instances) |
| `Epoch` | `rec.CurrentEpoch` |
| `StepIndex` | `step.Index` |
| `Action` | parsed from `step.Address` (`action.<type>.<name>[<key>]`) |
| `Config` | `applyeval.EvalAfterStepConfig(hclCtx, currentPlan, spec, caller, predecessors)` |
| `Caller` | `applyeval.CallerValue(callerForHost(...))` |
| `EnvRefs`,`TimeoutNanos`,`HasRetry`,`Retry` | action plan node `config`: `env_refs`, `timeout_nanoseconds`, `has_retry`, `retry` |
| `ToolID`,`Tool` | `config.tool_id`, `plan.Tools()[tool_id]` (only for `type == "tool"`) |
| `SandboxAddress`,`Sandbox` | action plan node `sandbox` value (`decodeSandboxFromPlanConfig`) |
| `SourceCredentials` | `st.Sources` + `findSourceCredentialRefs` for `github_pr` |
| `BundleDir` | `bundleDirForPlan(loaded, currentPlan)` |
| `ImportsDir`,`WorkspaceDir`,`SkillDirs` | intentionally empty (documented follow-up, `research.md` R7) |
