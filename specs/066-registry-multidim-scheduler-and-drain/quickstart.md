# Quickstart: 066 Registry Multi-Dimensional Scheduler and Drain

## Run the new scheduler tests

```bash
go test ./internal/actor/registry/... -count=1
go test ./internal/actor/registry/... -run 'TestScheduler|TestDeadRecords|TestRegistryCapacityWireNames' -count=1 -v
```

## Run the shared demand-mapper tests

```bash
go test ./internal/sandbox/spec/... -count=1
go test ./internal/sandbox/spec/... -run 'TestSchedulerDemandFor|TestDefaultSchedulerDemand' -count=1 -v
```

## Run the caller and CLI tests

```bash
go test ./internal/actor/node/... ./internal/actor/merge/... ./internal/cli/... -count=1
go test ./internal/actor/node/... -run TestStartOrResumePropagatesRunIDNodeAddrAndResourceDemand -count=1 -v
go test ./internal/actor/merge/... -run TestMergeClaimPropagatesRunIDNodeAddrAndResourceDemand -count=1 -v
go test ./internal/cli/... -run 'TestServerHelpExposesSchedulerAlgFlag|TestServerRejectsUnknownSchedulerAlg' -count=1 -v
```

## Run the QC-repair regression tests

```bash
go test ./internal/actor/registry/... -run 'TestSchedulerDrainFollowsOldestSatisfiableClaim|TestSchedulerDrainTargetPrefersHighestStaticAffinity|TestSchedulerSweepSuspectTransitionClearsDrain|TestSchedulerSameKeyRetryRebuildsReservationFromCurrentDemand|TestSchedulerRetryCadenceRenewsReservationInsideTTL|TestSchedulerPruneOnlySweepAndRestoreArePersisted|TestSchedulerBinPackKeepsCPUOnlyWorkloadsOffIdleGPUWorkers|TestSchedulerBinPackAndSpreadPickDifferentWorkers|TestSchedulerFunnelCountsFirstFailureOncePerWorker|TestSchedulerRetriedPendingClaimKeepsFIFOPosition' -count=1 -v
go test ./internal/actor/node/... -run 'TestNodeActor_PauseReleasesQueuedRegistryClaim|TestStartOrResumeForwardsGrantedDevicesToWorker|TestStartOrResumeChargesNestingOnlyDemandOnTopOfFloor' -count=1 -v
go test ./internal/actor/merge/... -run 'TestMergeCancelByRunReleasesQueuedTicketClaim|TestMergeDispatchForwardsGrantedDevicesToWorker|TestMergeClaimChargesNestingOnlyDemandOnTopOfFloor' -count=1 -v
```

## Run the round-3 QC-repair regression tests

```bash
go test ./internal/actor/merge/... -run 'TestMergeDispatchOwnershipHeldAcrossCancelledClaim|TestMergeIdleCancelledQueueReleasesRetainedClaim' -count=1 -v
go test ./internal/actor/node/... -run 'TestNodeActorIdleCancelledNodeReleasesRetainedClaim' -count=1 -v
go test ./internal/sandbox/runtime/... -run 'TestNormalizeAllocatedDevices|TestHostDeviceVisibility|TestApplyHostDeviceVisibility|TestBuildRunArgsRejectsInvalidDeviceAssignments|TestHostEngineRunGatekeepersPinAllocatedDeviceVisibility' -count=1 -v
go test ./internal/worker/runner/... -run TestHostHarnessEnvPinsAllocatedDevices -count=1 -v
```

The real-runtime CDI boundary case needs a container runtime and the integration image, and is
skipped otherwise:

```bash
go test -tags integration ./internal/sandbox/runtime/... -run TestPodmanIntegrationAssignedDeviceReachesRuntime -count=1 -v
go vet -tags integration ./internal/sandbox/... ./internal/worker/...   # keeps the build tag honest
```

## Full gates

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
```

## Try the flag

```bash
sofa server --help | grep scheduler-alg
sofa server --scheduler-alg spread --dev      # spread: prefer emptier workers
sofa server --scheduler-alg binpack --dev     # default: prefer fuller workers
sofa server --scheduler-alg bogus             # fails with the valid values listed
```

## Manual behaviour probe

1. Start a worker reporting 4 GPUs.
2. Claim two 1-GPU leases.
3. Claim one 4-GPU lease: `ClaimSlot` returns `pending: true` with a `device` rejection and
   `ListProcesses` shows an `active_drain` targeting the worker.
4. Claim a 1-GPU lease: it returns `pending: true` with `rejections.active_drain > 0`.
5. Release the two 1-GPU leases, re-claim the 4-GPU lease with the same `lease_key`: it is granted
   all four device IDs, and the worker dispatch payload carries them as `allocated_devices`.
6. Pause a queued node (`PauseNode`) or cancel a queued merge ticket (`CancelByRun`): the registry
   `pending_queue` no longer contains the cancelled claim and `active_drain` is released.
7. Make the registry release fail (or leave the actor idle right after a pause): the retained key is
   retired by the actor's own `node-claim-release-retry` / `merge-claim-release-retry` reminder
   within a couple of seconds, well before the 30 s pending TTL, with no other work arriving.
8. Inspect the host subprocess environment of a gatekeeper / host harness run: an assigned lease
   sees `CUDA_VISIBLE_DEVICES=<granted ids>` only, and CPU-only work sees an empty
   `CUDA_VISIBLE_DEVICES` plus `NVIDIA_VISIBLE_DEVICES=none`.
