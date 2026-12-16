# Implementation Plan: Slice 205

## Constitution Check

- **Pure `nib` boundary**: `nib/**` and `cmd/nib` import only stdlib,
  third-party transport/cloud SDKs, and `nib/**`. No `sofa/internal`,
  `golden`, `hcl/v2`, `go-cty`, or Git packages. PASS.
- **No test backdoors**: production behavior is driven by real interfaces and
  injected fakes exist only in `_test.go`. PASS.
- **Quality gates**: every production function is designed below 80 lines and
  cognitive complexity 30. No complexity `//nolint`. PASS.
- **Generated artifacts**: `nib/actor/gen/task` and TLA artifacts are
  regenerated with `sofa-spec-gen`/`verify-tla.sh`, never hand edited. PASS.
- **Single-slice isolation**: no `ProcessExecutor`, scheduler algorithm changes,
  or `nib/worker/daemon` changes. PASS.

## Architecture

1. **TaskActor protocol extension**
   - Add lease binding (`BindLease`) and `OnWorkerDead` RPCs to the generated
     TaskActor contract, plus `RequeueAfterRelease` control/domain state.
   - Add `GetTaskResp` fields needed by dispatchers/workers (`Spec`, lease
     identity, checkpoint pointers, pending decision and answer, control version).
   - Regenerate `nib/actor/gen/task`.
2. **`nib/worker/executor`**
   - Freeze `TaskExecutor`, `Runtime`, `AssignedTask`, `Outcome`, checkpoint
     contract, capability interfaces, and `BuiltinExecutor`. Registration
     rejects typed-nil interface values before adding them to the advertised
     capability set.
3. **`nib/worker`**
   - Implement `TaskWorker`, `Options`, Dapr/registry adapters, task runtime,
     HTTP control handlers with optional `MuxWithAppToken` Dapr-token auth,
     heartbeat/self-fence loop, blob-first monotonic checkpoint writer, and
     terminal settlement. Retain a bounded, process-fence-scoped completed
     assignment ledger keyed by lease identity and task/generation/attempt
     fallback so retried `start_task` calls after completion return the
     duplicate result without invoking the executor again.
4. **`nib/client`**
   - Define shared API DTOs and the typed HTTP/WS client.
5. **`nib/server`**
   - Implement consumer interfaces/adapters, auth + origin middleware, WS hub,
     task/worker/decision/blob handlers, local HMAC presign, dispatcher/claim
     matcher, and Dapr actor host assembly. The dispatcher preserves the same
     `ClaimKey` and `IssuedAt` across pending-claim retries, rotates the key on
     a fresh claim, and releases the claim when bind or worker start fails.
6. **`cmd/nib`**
   - Cobra root with `server` and `worker` subcommands, flag/env resolution,
     Dapr manager/external-sidecar modes, blob store setup, and signal-aware
     shutdown. Build with an explicit output path (`go build -o /tmp/nib-bin
     ./cmd/nib`) or from `cmd/nib`, because the top-level `nib/` directory
     collides with Go's default output name from the repository root.

## Complexity Tracking

No violations.
