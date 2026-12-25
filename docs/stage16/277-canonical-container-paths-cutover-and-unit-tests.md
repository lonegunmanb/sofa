# 分片 277：规范容器路径全栈切换（`artifact` / `tool` / `SessionMountLayout` / `prompts` / `agy`）与单测对齐

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sandbox-dual-root-mount-consolidation-design.md](./sandbox-dual-root-mount-consolidation-design.md)（尤其是 §2.1、§3.4、§3.5）。
> **所属阶段**：Track B（`/.sofa` 双安全域挂载收敛，Issue #177）
> **前置依赖**：`276`。
> **工作量预算**：`C=3, B=3, L=1 (各包规范常量切换与单测路径断言对齐，均为机械常量替换), S=1, G=0 => SWU=8`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **将所有核心容器内规范路径常量统一切换至 `/.sofa/ro/*` 与 `/.sofa/rw/*`（完成 `USER nonroot` 镜像全路径零软链依赖）**：
     - `nib/artifact/types.go`：`ContainerArtifactsRoot = "/.sofa/rw/artifacts"`、`ContainerImportsRoot = "/.sofa/ro/imports"`；
     - `nib/sandbox/runtime/spec.go`：
       - `ContainerQCReprosDir = "/.sofa/rw/qc-repros"`、`ContainerPreviousEpochDir = "/.sofa/ro/prev_epoch"`、`ContainerToolIPCDir = "/.sofa/rw/tool-ipc"`、`ContainerPluginDir = "/.sofa/rw/plugin"`、`ContainerSkillsDir = "/.sofa/ro/skills"`、`ContainerToolsDir = "/.sofa/ro/tools"`、`ContainerSessionStoreDir = "/.sofa/rw/session-store"`；
       - `RelocateBundleCommandArgs` 重写目标改为 `"/.sofa/ro/bundle/" + cleaned`；
       - 非双根 `SessionMountLayout` 的 `appendSystemMountArgs` 与 `appendSandboxAndSystemMountDescriptors`（`nib/sandbox/runtime/node_container_mounts.go`）将单目录挂载目标对齐为 `/.sofa/ro/{bundle,skills,imports,prev_epoch,tools}` 与 `/.sofa/rw/{artifacts,qc-repros,tool-ipc,session-store,plugin}`（**保持单目录独立挂载语义不变**，确保 `SidecarExecutor`、`Merge` gatekeeper、`action "tool"`、`trap "probe"` 绝不整挂 `sofa-rw` 且与 `RelocateBundleCommandArgs` 100% 一致）；
     - `nib/sandbox/runtime/podman.go`（`BuildNodeContainerMounts` 非合并回退分支）：将硬编码 `"/.sofa/{skills,tools,session-store}/" + role` 统一替换为 `ContainerSkillsDir`、`ContainerToolsDir`、`ContainerSessionStoreDir` 常量拼接，保持与合并分支一致；
     - `nib/tool/runtime/compiler.go` 与 `nib/tool/runtime/ipc.go`：`containerToolsDir = "/.sofa/ro/tools"`、`ContainerToolIPCDir = "/.sofa/rw/tool-ipc"`；
     - `nib/harness/runtime/container_runner.go`：`containerPluginUnixDir = "/.sofa/rw/plugin"`；
  2. **同步 Prompt / 工具描述 / 技能映射文案**：
     - `internal/session/arbitration_prompts.go`：容器默认 `reprosRoot` 切为 `"/.sofa/rw/qc-repros"`；
     - `internal/worker/runner/prompt_contract.go`、`internal/worker/runner/worker_runner.go`（`formatArtifactIssuesPrompt` 与 QC 轮次提示）、`internal/worker/runner/revise_triage.go` 与 `nib/session/protocol_tools.go`：将写死的 `/.sofa/artifacts` / `/.sofa/engine-tls` / `/.sofa/qc-repros` 文案更新为规范路径 `/.sofa/rw/artifacts`、`/.sofa/ro/engine-tls`、`/.sofa/rw/qc-repros`（同时保留 `.sofa/artifacts` 相对路径说明）；
     - `internal/worker/runner/skills.go`：`relocateContainerBundleSkill` 输出 `/.sofa/ro/bundle`；`mapContainerSkillDirToHost` 在解析 `bundle` 与 `imports` 时同时兼容新（`/.sofa/ro/{bundle,imports}`）与旧（`/.sofa/{bundle,imports}`）前缀。
  3. **兼容 `sofa-harness-agy` 与 `fakecopilot` 测试夹具路径，并对齐全仓单测断言**：
     - `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py`（L1619、L1658）与 `internal/worker/runner/testdata/fakecopilot/main.go`（L249–250、L307）：若 `/.sofa/rw/artifacts` 存在则优先使用，否则回退 `/.sofa/artifacts`；
     - 同步更新全仓受规范常量切换影响的路径字符串断言，确保 `go test -race ./...` 100% 绿灯。
- **严禁触碰的禁区**：
  - 严禁修改 `/.sofa/harness` 前缀或 `plugins/sofa-harness-{claude,codex,copilot}` 的容器检测逻辑；
  - 严禁删除分片 `273` 的新旧前缀双兼容校验器或分片 `274` 的 `NodeContainerDualRootBlockingScript` 兼容软链；
  - 严禁让 `SidecarExecutor` 整挂 `<execRoot>/sofa-rw`；
  - 严禁让 `nib/...` 导入 `internal/...`（死守 `[NIB001]`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/artifact/types.go` | `ContainerArtifactsRoot` -> `"/.sofa/rw/artifacts"`，`ContainerImportsRoot` -> `"/.sofa/ro/imports"` |
| Modify | `nib/sandbox/runtime/spec.go` | 更新 `Container*Dir` 规范常量、`RelocateBundleCommandArgs`（`"/.sofa/ro/bundle/"`）与 `appendSystemMountArgs` 单目录目标路径 |
| Modify | `nib/sandbox/runtime/node_container_mounts.go`、`nib/sandbox/runtime/podman.go` | 非双根挂载描述符与 `BuildNodeContainerMounts` 非合并分支对齐 `/.sofa/{ro,rw}/*` 常量 |
| Modify | `nib/tool/runtime/compiler.go`、`nib/tool/runtime/ipc.go` | `containerToolsDir` -> `"/.sofa/ro/tools"`、`ContainerToolIPCDir` -> `"/.sofa/rw/tool-ipc"` |
| Modify | `nib/harness/runtime/container_runner.go` | `containerPluginUnixDir` -> `"/.sofa/rw/plugin"` |
| Modify | `nib/session/protocol_tools.go`、`internal/session/arbitration_prompts.go` | 更新工具描述中的 `/.sofa/rw/artifacts` 与容器默认 `reprosRoot` (`"/.sofa/rw/qc-repros"`) |
| Modify | `internal/worker/runner/prompt_contract.go`、`internal/worker/runner/worker_runner.go`、`internal/worker/runner/revise_triage.go` | 更新 artifact/engine-tls/qc-repros prompt 规范路径文案 |
| Modify | `internal/worker/runner/skills.go` | `relocateContainerBundleSkill` 输出 `/.sofa/ro/bundle`；`mapContainerSkillDirToHost` 双前缀兼容 `bundle`/`imports` |
| Modify | `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py`、`internal/worker/runner/testdata/fakecopilot/main.go` | 优先解析 `/.sofa/rw/artifacts`，不存在时回退 `/.sofa/artifacts` |
| Modify | `nib/artifact/artifact_test.go`、`nib/harness/runtime/bridge_test.go`、`nib/harness/runtime/bridge_integration_test.go`、`nib/tool/runtime/ipc_internal_test.go` | `nib/` 层规范路径字符串断言对齐 |
| Modify | `internal/sandbox/runtime/podman_test.go`、`internal/artifact/artifact_test.go`、`internal/artifact/import_spec_test.go`、`internal/applyeval/eval_test.go`、`internal/diverge/merge_eval_test.go` | `sandbox`/`artifact`/`applyeval`/`diverge` 规范路径断言对齐 |
| Modify | `internal/planner/export_test.go`、`internal/planner/worker_test.go`、`internal/planner/dynamic_worker_merge_test.go`、`internal/worker/spec/worker_test.go`、`internal/worker/spec/dynamic_test.go`、`examples/examples_test.go` | `planner`/`worker/spec`/`examples` 规范路径断言对齐 |
| Modify | `internal/worker/runner/runner_test.go`、`internal/worker/runner/prompt_contract_test.go`、`internal/worker/runner/skills_host_test.go`、`internal/worker/runner/issue176_qc_repros_test.go`、`internal/worker/runner/sidecar_executor_test.go`、`internal/action/runtime/tool_handler_test.go`、`internal/trap/runtime/probe_handler_test.go`、`internal/tool/runtime/executor_test.go`、`internal/tool/runtime/host_mode_test.go`、`internal/tool/runtime/executor_integration_test.go` | `runner`/`action`/`trap`/`tool` 规范路径断言对齐（不得弱化任何权限或越界断言） |

---

## 3. 实施要点与验收门禁

1. **安全断言不可弱化铁律**：更新单测断言时，只允许替换对应的规范路径字符串，严禁删除或放松任何权限/越界/只读校验断言。
2. **复杂度门禁**：每个新增/修改函数严格满足 `funlen <= 80`、`gocognit <= 30`。
3. **验收命令**：
   - `go test -race ./...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
