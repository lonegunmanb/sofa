# Tasks — Slice 216a

- [x] T001 Rewrite `tests/chaos/compose.yaml` to the standalone `nib server` + `nib worker --executor-plugin /usr/local/bin/sofa-executor` + `sofa server --nib-endpoint http://cp-node:8080` topology while keeping the 3-subnet Toxiproxy isolation, VersityGW, Consul, Redis, placement, read-only `nvidia-smi` stub, and fast-clock env passthrough.
- [x] T002 Update `tests/chaos/compose_topology_test.go` to pin `nib server`/`nib worker`/`sofa-cp --nib-endpoint`/executor-plugin facts and include `sofa-cp` in subnet and distinct-port assertions.
- [x] T003 Replace the skipped step 05 in `tests/chaos/network_selfcheck_test.go` with a real stale-checkpoint rejection assertion against the new nib work plane.
- [x] T004 Remove `t.Skip` from `TestPendingStaleAttemptLateWriteIsolation`, `TestPendingClosedClaimsThreePathClose`, and `TestPendingOutOfOrderClaimRelease`; drop them from `pendingScenarioMatrix`; update `TestPendingScenarioMatrixIsFullyBound` to the remaining 2 entries.
- [x] T005 Update `tests/chaos/README.md` for the new topology and activated matrix.
- [x] T006 Negative/adversarial coverage:
  - [x] T006a Isolation negative: `TestComposeMultiSubnetPhysicalIsolation` still asserts no non-toxiproxy service joins `w1_net`/`w2_net` and `network_mode` is absent; `TestWorkersUseReadOnlyGPUFaultStubWithoutNestedCLI` asserts workers never reference docker/podman.
  - [x] T006b Stale/replay negative: `TestNetworkBlackholeSelfCheck/05_stale_checkpoint_rejected` and activated `TestPendingStaleAttemptLateWriteIsolation` assert stale `(Generation, Attempt, LeaseID)` checkpoint/terminal are rejected and cannot advance `CheckpointSeq`; `TestPendingOutOfOrderClaimRelease` asserts a delayed claim after close never resurrects a lease.
  - [x] T006c Backward-compat: topology test preserves existing `SOFA_CHAOS_CP_API`/`CP_DAPR_HTTP` published ports and all five `NIB_*` fast-clock env vars; `TestPendingScenarioMatrixIsFullyBound` pins the remaining two pending entries.
- [x] T007 Verify `go test ./tests/chaos -count=1`, chaos-tagged compile (`go test -tags=chaos -c -o /tmp/chaos216a.test ./tests/chaos`), and `go run scripts/check-go-quality.go`.
