# 分片 303b：`TaskSpec.ExecutorRef` 契约与 `ProcessRegistryActor` 动态源调度

> **上位规范**：执行本分片前必须通读 [nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)（§1、§3.2）。
> **所属阶段**：Stage 18 Track B（共享集群版本化插件体系第 2 片：任务模型与集群调度打通）
> **前置依赖**：`303a`。
> **工作量预算**：`C=3 (model.TaskSpec 新增 ExecutorRef/HostHelperRefs 与校验 / nib/server/handlers.go 校验透传与 dispatcher.go 传递 ExecutorSource / ProcessRegistryActor AllowedExecutorSources 纯域匹配), B=2 (nib/model + nib/server/dispatcher + nib/actor/registry 调度边界), L=1 (增量扩展 types.go 与 scheduler.go，零 TLA+ 状态机改动), S=2 (静态 Executor 与动态 ExecutorSource 双路径兼容 / 无匹配源返 UnsupportedExecutor 拒绝计数), G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：打通动态版本化任务从提交到 `ProcessRegistryActor` 选机的完整调度链路，彻底消除“动态 `ExecutorRef` 任务无法被 `ProcessRegistryActor` 调度”的死锁：
  1. **扩展 `model.TaskSpec`（`nib/model/task.go`）**：
     - 新增可选字段：
       - `ExecutorRef *PluginRef`（`json:"executor_ref,omitempty"`）
       - `HostHelperRefs map[string]PluginRef`（`json:"host_helper_refs,omitempty"`）
     - 校验规则：当 `ExecutorRef != nil` 时调用 `ExecutorRef.Validate()`；当 `HostHelperRefs` 非空时校验每个 key 严格匹配 `^[a-z0-9][a-z0-9-]{0,63}$` 且 value 通过 `Validate()`；两者均为空时 100% 沿用既有静态 `Executor` 路径。
  2. **接入 `nib/server/handlers.go` 与 `nib/server/dispatcher.go`**：
     - `(*Server).handleSubmitTask`（`nib/server/handlers.go`）在任务入队前校验 `ExecutorRef` / `HostHelperRefs` 非法即返回 `400`；
     - `Dispatcher.buildClaimRequest`（`nib/server/dispatcher.go`）在 `spec.ExecutorRef != nil` 时将 `ClaimSlotReq.ExecutorSource = spec.ExecutorRef.Source` 透传给 `ProcessRegistryActor`。
     - 注：`nib/client.SubmitTask(ctx, spec model.TaskSpec, opts)` 已直接承载 `model.TaskSpec`，无需新增冗余 DTO。
  3. **扩展 `ProcessRegistryActor` 纯域选机逻辑（`nib/actor/registry/types.go`、`nib/actor/registry/domain/logic.go`、`nib/actor/registry/domain/scheduler.go`、`nib/actor/registry/actor.go`）**：
     - 在 `ProcessRecord` 与 `RegisterProcessReq` 新增可选 `AllowedExecutorSources []string`（在 `domain/logic.go` 的 `Register` 中规范化、排序去重并写入 `ProcessRecord`）；
     - 在 `ClaimSlotReq` 与 `PendingClaim` 新增可选 `ExecutorSource string`（在 `scheduler.go` 的 `upsertPendingClaim` 拷贝并在 `hostsClaimOnEmpty` 中一并校验，保障排队动态任务与 Drain 预留兼容）；
     - 更新 `nib/actor/registry/domain/scheduler.go` 中的 `supportsExecutor(proc, req.Executor, req.ExecutorSource)`（并保持 `nib/actor/registry/actor.go` 旧路径一致，保持 100% `hookspurity` 纯函数，零 TLA+ 状态机变动）：
       - 当 `req.ExecutorSource != ""` 时，调用 `model.MatchAllowedSource(req.ExecutorSource, proc.AllowedExecutorSources)` 判定是否可调度（若不匹配同样计入 `rejections.UnsupportedExecutor++`）；
       - 当 `req.ExecutorSource == ""` 时，100% 保持既有 `proc.SupportedExecutors` 静态匹配逻辑。
- **严禁触碰的禁区**：
  - 严禁修改 `nib/contracts/registry/registry_spec.go` 或任何 TLA+ 产物；
  - 严禁在 `nib/actor/registry/domain/` 中破坏 `hookspurity` 规则；
  - 严禁本片实现 Worker 进程池与下载逻辑（留给 `303c`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/model/task.go` | `TaskSpec` 新增 `ExecutorRef` / `HostHelperRefs` 及严格校验 |
| Modify | `nib/model/task_test.go` | 新增 `ExecutorRef` / `HostHelperRefs` 合法与非法 helper 名单测 |
| Modify | `nib/server/handlers.go` | `handleSubmitTask` 校验 `ExecutorRef` / `HostHelperRefs` 非法返 `400` |
| Modify | `nib/server/dispatcher.go` | `buildClaimRequest` 透传 `ClaimSlotReq.ExecutorSource` |
| Modify | `nib/actor/registry/types.go` | `ProcessRecord`/`RegisterProcessReq` 新增 `AllowedExecutorSources`，`ClaimSlotReq`/`PendingClaim` 新增 `ExecutorSource` |
| Modify | `nib/actor/registry/domain/logic.go` | `Register` 规范化、排序去重并写入 `ProcessRecord.AllowedExecutorSources` |
| Modify | `nib/actor/registry/domain/scheduler.go` | `supportsExecutor`、`upsertPendingClaim` 与 `hostsClaimOnEmpty` 支持 `ExecutorSource` 段边界匹配 |
| Modify | `nib/actor/registry/actor.go` | 保持旧路径 `supportsExecutorCapability` 与 `domain/scheduler.go` 一致 |
| Create | `nib/actor/registry/domain/dynamic_executor_sched_test.go` | 覆盖动态源命中、前缀伪造拒止、静态/动态共存与 `UnsupportedExecutor` 计数单测 |

---

## 3. 实施要点与验收门禁

1. **纯域合规**：`nib/actor/registry/domain` 改动后必须通过 `go run ./cmd/hookspurity ./internal/... ./nib/...`。
2. **验收命令**：
   - `go test -race ./nib/model/... ./nib/server/... ./nib/actor/registry/...`
   - `go run ./cmd/hookspurity ./internal/... ./nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
