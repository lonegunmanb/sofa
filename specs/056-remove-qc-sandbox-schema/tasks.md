# Tasks: 056-remove-qc-sandbox-schema

Legend: `T###` = task id. Every story lists RED test tasks before GREEN implementation tasks.

## Phase 1: Spec artifacts

- [x] T001 Create `specs/056-remove-qc-sandbox-schema/spec.md` (goal, non-goals, frozen contracts, stories)
- [x] T002 Create `plan.md` with Constitution Check I-VI and empty Complexity Tracking
- [x] T003 Create `research.md` with the verified touchpoint inventory
- [x] T004 Create `data-model.md` (QCConfig / EffectiveSessionSettings / exported qc object)
- [x] T005 Create `contracts/qc-block-contract.md`
- [x] T006 Create `quickstart.md` and `checklists/requirements.md`
- [x] T007 Create `tasks.md` (this file)

## Phase 2: Story 1 - QC schema rejects `sandbox` (RED first)

- [x] T010 RED `internal/worker/spec/worker_test.go`: `TestQCSandboxIsRejected` rejects `qc { sandbox = sandbox.go_env }`, `qc { sandbox = null }`, `qc { sandbox = harness.local }` with `unsupported argument "sandbox" in qc block`
- [x] T011 RED `internal/worker/spec/{dynamic_test.go,serialized_test.go}`: same rejection for `dynamic_worker` and `serialized_worker` `qc = { sandbox = ..., criteria = { a = "b" } }`
- [x] T012 RED `internal/worker/spec/worker_test.go`: positive case `qc { harness, model_provider, model, profile, criteria }` still decodes/plans (`TestQCSupportedDimensionsStillDecode`)
- [x] T013 Run `go test ./internal/worker/spec -run TestQC` and confirm the expected failures
- [x] T014 GREEN `internal/worker/spec/qc.go`: drop `"sandbox"` from `qcAllowedAttrs`, delete `QCConfig.Sandbox`, delete the `optionalBlockReference(... "sandbox" ...)` decode
- [x] T015 GREEN `internal/worker/spec/json_codec.go`: remove `Sandbox` from `QCConfig` Marshal/Unmarshal
- [x] T016 GREEN `internal/worker/spec/session_settings.go`: remove `SandboxOverridden`; `Sandbox` always inherits the worker sandbox
- [x] T017 Confirm T013 now passes

## Phase 3: Story 2 - Effective settings and plan export/apply round-trip (RED first)

- [x] T020 RED `internal/worker/spec/session_settings_test.go`: `EffectiveQCSettings` always returns the worker sandbox; remove `SandboxOverridden` expectations
- [x] T021 RED `internal/planner/export_test.go`: exported/restored `qc` object has no `sandbox` attribute; `profile`/`harness` survive (`TestExportPlanQCHasNoSandboxAttribute`)
- [x] T022 RED `internal/planner/export_test.go`: plan-time rejection test for `worker { qc { sandbox = ... } }` with the exact message (`TestExportPlanRejectsQCSandbox`)
- [x] T023 RED `internal/applyeval/eval_test.go`: decoded QC keeps harness/profile/model overrides and exposes no sandbox; deferred `qc` plan value without `sandbox` decodes cleanly (`TestQCLegacyPlanSandboxKeyIsIgnored` covers the legacy key being ignored)
- [x] T024 Run `go test ./internal/worker/spec ./internal/planner ./internal/applyeval` and confirm the expected failures
- [x] T025 GREEN `internal/planner/export.go`: delete the QC sandbox fallback and the `"sandbox"` key
- [x] T026 GREEN `internal/applyeval/eval.go`: stop decoding `sandbox` into `QCConfig`
- [x] T027 Confirm T024 now passes

## Phase 4: Story 3 - Runner binds QC/Gatekeeper to `worker.sandbox` (RED first)

- [x] T030 RED `internal/worker/runner/qc_settings_parity_test.go`: QC launch request sandbox and `effective.Sandbox` equal the worker sandbox (`sandbox.work`)
- [x] T031 RED `internal/actor/node/session_summary_test.go`: QC summary `Sandbox` is `sandbox.work`; drop the `QCConfig.Sandbox` literal
- [x] T032 RED `internal/worker/runner/host_qc_test.go`: replace `TestWorkerRunnerMixedPhasePlatformsAndLaunchers` with `TestWorkerRunnerWorkAndQCShareOnePlatform`; host-QC fixtures use a `host` worker sandbox
- [x] T033 RED compile-fix sweep: drop `Sandbox:` from every `workerspec.QCConfig{...}` fixture in `internal/worker/runner/*_test.go` (`host_qc_test.go`, `nesting_workspace_test.go`, `nesting_workspace_integration_test.go`, `qc_negotiation_test.go`, `runner_integration_test.go`, `runner_log_metadata_test.go`, `runner_test.go`)
- [x] T034 Run `go test ./internal/worker/runner ./internal/actor/node` and confirm the expected failures
- [x] T035 GREEN `internal/worker/runner/worker_runner.go`: `qcSandbox := workSandbox`, `qcIsHost := workIsHost`, collapse mixed-phase platform/launcher logic
- [x] T036 Confirm T034 now passes

## Phase 5: Story 4 - Docs and example alignment (RED first)

- [x] T040 RED `examples/examples_test.go`: replace `sandbox.qc_audit` and its `runtime = "host"` assertion with inheritance from `sandbox.go_dev`
- [x] T041 RED `internal/planner/self_host_example_test.go`: remove `sandbox.qc_audit` from the frozen node list
- [x] T042 Run `go test ./examples/... ./internal/planner -run 'SelfHost|Example'` and confirm the expected failures
- [x] T043 GREEN `examples/copilot-agy-self-host/main.sofa.hcl`: delete `sandbox "qc_audit"` and `sandbox = sandbox.qc_audit`
- [x] T044 GREEN `examples/copilot-agy-self-host/README.md`: Gatekeeper runs in `sandbox.go_dev`
- [x] T045 GREEN `docs/hcl-contract.md`: remove `qc.sandbox` from the example, fix the inheritance comment, add the rejection contract line
- [x] T046 Confirm T042 now passes

## Phase 6: Refactor and verification

- [x] T050 Remove dead helpers/branches exposed by the unification (mixed-phase platform plumbing, obsolete QC sandbox fixtures, stale `qcHostSandboxes()` entries)
- [x] T051 Verified-unchanged record: `internal/actor/config/plan_refs.go` and `internal/server/handlers.go` contain no QC sandbox scanning (see `research.md`); no source change
- [x] T052 Gate: `gofmt -l .` prints nothing
- [x] T053 Gate: `go vet ./...` is clean
- [x] T054 Gate: `go test ./internal/worker/spec/... ./internal/planner/... ./internal/applyeval/... ./internal/worker/runner/... ./internal/actor/node/... ./internal/server/... ./examples/... -count=1` passes
- [x] T055 Gate: `go test ./... -count=1` passes
- [x] T056 Gate: `grep -rn "QC\.Sandbox\|qc\.sandbox" --include=*.go internal examples` shows no unintended residue
- [x] T057 Gate: `grep -rn "sandbox = sandbox.qc_audit\|sandbox \"qc_audit\"" examples` is empty
- [x] T058 Record all verification evidence in `tasks.md` and mark every box `[x]`

## Phase 7: QC negotiation round 1 repairs

- [x] T060 RED: add `internal/worker/spec/json_codec_test.go` `TestQCConfigJSONWireOmitsSandbox` (populated `harness`, `model_provider`, `model`, `profile`, `reasoning_effort`, `permission`, `max_qc_rounds`, `max_qc_negotiation_rounds`, `max_gatekeeper_reworks`) asserting the serialized object has no `sandbox`-cased key while every supported key survives, and that a legacy payload containing `Sandbox` does not survive decode → re-encode
- [x] T061 RED proof: temporarily reintroduce `QCConfig.Sandbox`; T060 fails with `Should not be: "sandbox"` and the wire dump showing `"Sandbox":{}`; revert and confirm T060 passes again
- [x] T062 Remove the out-of-scope production surface `WSHub.SubscriberCount`; `internal/server/ws_hub.go` is byte-identical to baseline `bc64f97`
- [x] T063 Move the WebSocket subscription barrier into `internal/server/server_test.go`: start the client read goroutines first, then `conn.Ping` (coder/websocket only processes the pong from inside the peer's read loop, and the server subscribes before starting its read loop, so a successful Ping proves registration)
- [x] T064 Fix `nestingIntegrationHarness.execRootDir()` in `internal/worker/runner/nesting_workspace_integration_test.go` to skip the persistent `plugin-logs/<run>` entry while still requiring exactly one exec root
- [x] T065 Rerun the tagged suite: `go test -tags integration ./internal/worker/runner -run 'TestWorkerRunnerNesting' -count=1 -v` → 4/4 PASS (see note 9)
- [x] T066 Reword `examples/copilot-self-host/README.md` so QC audits a read-only workspace mount in the owning worker's container; shallow-clone isolation is stated as the `runtime = "host"` path only
- [x] T067 Rerun every gate in Phase 6 after the repairs

## Verification evidence (2025 run of slice 056)

| Gate | Command | Result |
| --- | --- | --- |
| Formatting | `gofmt -l .` | empty output |
| Static analysis | `go vet ./...` | exit 0, no diagnostics |
| Integration build | `go vet -tags integration ./internal/worker/runner ./internal/worker/spec ./internal/planner ./internal/applyeval ./internal/actor/node ./internal/server` | exit 0 (integration fixtures still compile after the `QCConfig.Sandbox` removal) |
| Targeted Tier 1 | `go test ./internal/worker/spec/... ./internal/planner/... ./internal/applyeval/... ./internal/worker/runner/... ./internal/actor/node/... ./internal/server/... ./examples/... -count=1` | all 7 packages `ok` |
| Full Tier 1 | `go test ./... -count=1` | no failures |
| QC wire codec | `go test ./internal/worker/spec -run TestQCConfigJSONWireOmitsSandbox -count=1` | `ok`; fails when `QCConfig.Sandbox` is reintroduced |
| Tagged nesting | `go test -tags integration ./internal/worker/runner -run TestWorkerRunnerNesting -count=1 -v` | 4/4 `PASS` (~0.16s each) after the `execRootDir` fix |
| Tagged slice packages | `go test -tags integration ./internal/worker/spec ./internal/planner ./internal/applyeval ./internal/actor/node ./internal/server -count=1` | spec/planner/applyeval `ok`; `internal/actor/node` and `internal/server` blocked by a missing `daprd` binary in this environment (note 10) |
| Go residue | `grep -rn "QC\.Sandbox\|qc\.sandbox" --include=*.go internal examples` | empty |
| Example residue | `grep -rn "sandbox = sandbox.qc_audit\|sandbox \"qc_audit\"" examples` | empty |
| Repo quality gate | `go run ./scripts/check-go-quality.go` (gofmt + `go vet ./...` + `go test ./... -count=1`) | exit 0 |

### Notes recorded during verification

1. **`internal/actor/config/plan_refs.go` / `internal/server/handlers.go`**: no `qc.sandbox` credential or host-sandbox scanning existed before this slice (`collectWorkerRefs` walks only `qc.harness` / `qc.model_provider`; `planHasHostSandbox` scans `sandbox` nodes). No source change was made, per the scope guard.
2. **Object (`qc = { ... }`) form**: no bespoke allowlist was added. `internal/worker/spec/object_source.go` renders non-`gatekeepers`/`retry` members as attributes of a synthesized `qc` block, so dropping `"sandbox"` from `qcAllowedAttrs` alone produces the frozen message for the list-element form too (covered by T011).
3. **`examples/copilot-self-host`**: the leftover `sandbox "qc_audit"` block there was referenced only by `merge.sandbox` (out of scope: `merge` sandbox contracts are untouched by 056). To satisfy the T057 residue gate without touching the `merge` contract, the block and its `var.qc_sandbox_image` were renamed to `merge_env` / `var.merge_sandbox_image`; `merge "integrate"` now points at `sandbox.merge_env`. No QC binding changed.
4. **`README.md` / `readme-en.md`**: the design-overview HCL excerpt also showed `sandbox = sandbox.qc_audit` inside `qc`; both were aligned (attribute and now-unused `sandbox "qc_audit"` block removed).
5. **`-tags integration` nesting suite**: `TestWorkerRunnerNesting*Integration` used to fail with `expected exactly one exec root ... got [.../plugin-logs/..., .../run-...]` and never reached the `trusted-repo` assertions. This is **pre-existing** (it reproduces on a pristine `git archive HEAD` snapshot) because `execRootDir()` globbed `tempRoot/*/*`, which always also matches the persistent `plugin-logs/<run>` directory. Because those tests are this slice's runtime evidence for the QC full-history clone, T064 excludes the `plugin-logs` entry while still requiring exactly one exec root; all four tests now pass (note 9).
6. **Pre-existing load-sensitive flakes in untouched packages**: repeated full-suite runs on this host intermittently fail two tests in packages that slice 056 did not modify (`git diff bc64f97..HEAD -- internal/server internal/tool/runtime` is empty):
   - `internal/server` `TestWebSocket_GlobalAndRunFilteredPubSubFanOut` — `websocket.Dial` returns `failed to get reader: context deadline exceeded` because the whole test (dial + publish + reads) shares a single 5s `context.WithTimeout`; it passed 20/20 isolated runs.
   - `internal/tool/runtime` `TestCompilerCompileCacheHitConcurrencyAndStaging` — `fork/exec .../tool: text file busy` (Linux `ETXTBSY` when executing a binary whose write descriptor is still open elsewhere in the process); it passed 15/15 isolated runs.
   Both packages have no dependency on the code changed here, so neither can be caused by this slice.
7. **Blocking-gate stabilisation (test-only, no production surface)**: the two flakes in note 6 failed the `go_quality` gatekeeper (first run: WebSocket; second run: WebSocket again; an intermediate local run: `ETXTBSY`), so they were fixed surgically:
   - `internal/server/server_test.go` — the test now starts the two client read goroutines first and then uses `conn.Ping` as the subscription barrier: coder/websocket answers a pong only from inside the peer's read loop, and `handleWebSocket` subscribes before starting its own read loop, so a successful Ping deterministically proves registration. This removed the publish-before-subscribe race; the shared budget grew from 5s to 30s while the negative read keeps its 120ms deadline. Assertions are unchanged. An earlier attempt used a new exported `WSHub.SubscriberCount()` accessor; that production surface was **removed** (T062) so `internal/server/ws_hub.go` is byte-identical to baseline.
   - `internal/tool/runtime/executor_test.go` — `runNativeCompiledBinary` retries up to 5×/20ms when `exec` returns `ETXTBSY` (an OS refusal to execute a just-written binary on overlay-backed filesystems, not a tool result). This stays confined to the test-only helper; every other error and all exit-code assertions are untouched.
8. **Post-fix verification**: `go run ./scripts/check-go-quality.go` passed on the delivered tree (gofmt + `go vet ./...` + `go test ./... -count=1`), and the previous stress pattern (repeated and concurrent full-suite runs) no longer reproduces either package flake.
9. **Tagged nesting rerun**: `go test -tags integration ./internal/worker/runner -run TestWorkerRunnerNesting -count=1 -v` → `PASS` for `TestWorkerRunnerNestingCheckpointPublishesFromTrustedRepoIntegration` (0.18s), `TestWorkerRunnerNestingCorruptedWorkGitSurvivesIntegration` (0.16s), `TestWorkerRunnerNestingHandoffRejectionRevertsBothTreesIntegration` (0.15s) and `TestWorkerRunnerNestingQCRoundIsFullHistoryCloneIntegration` (0.16s), so the trusted-repo assertions — including the QC round's full-history clone — now actually execute.
10. **Environment-limited tagged tests**: `go test -tags integration ./...` cannot pass on this host because `podman` and `daprd` are absent from `PATH` (`TestWorkerRunnerWithExternalAgyPluginPodmanIntegration`, `TestWorkerRunnerWithExternalCopilotPluginPodmanIntegration`, `TestWorkerRunnerEndToEndGitPodmanAndBlobStoreIntegration`, `TestExecuteMergeCandidateEndToEndGitAndPodmanIntegration`, `TestWorkerRunnerBundleMountSkillStagingAndGatekeeperIntegration`, `TestNodeActorAndRemoteControlPlane_RealDaprPauseAndCrossEpochResume`, `TestServer_RealDaprEndToEndPreflightWSRunPreviewAndDelete`). Every one of these fails with `podman: executable file not found in $PATH` or `daprd not found in ~/.dapr/bin or PATH` before any slice code runs; they are environment prerequisites, not regressions.
11. **Net diff scope check**: `git diff bc64f97 --stat -- internal/server internal/tool/runtime` now lists only `internal/server/server_test.go` and `internal/tool/runtime/executor_test.go`, i.e. slice 056 adds no production surface outside the QC-sandbox binding, and `internal/server/ws_hub.go` is byte-identical to the baseline.
