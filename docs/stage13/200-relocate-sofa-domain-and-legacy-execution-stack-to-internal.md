# 分片 200：业务包与旧执行栈整体反向剥离至 `sofa/internal/`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 C（业务与旧执行栈反向剥离，启用 `[NIB002]`）
> **前置依赖**：`197`、`199`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  严格按照设计文档 2.2 节无编译死锁拓扑，将 Stage 12 混入 `nib/` 的 HCL/DAG/Git/MCP 业务包**连同旧 `NodeActor`、旧 `WorkerDaemon`（3,400+ 行）与旧 `Executor` 一并整体平移回 `sofa/internal/`**，彻底净空 `nib/` 业务污染，同时保持旧 `sofa` 系统 100% 可编译、可运行：
  1. `nib/actor/run` → `internal/actor/run`；
  2. `nib/actor/config`、`nib/actor/mergeapi` → `internal/actor/{config,mergeapi}`；
  3. `nib/actor/node`（旧手写 6,100+ 行） → `internal/legacy/node`（阶段 H `215` 核对无遗漏后彻底删除）；
  4. `nib/worker/daemon`、`nib/worker/executor`（旧四动词栈） → `internal/legacy/worker/{daemon,executor}`；
  5. `nib/{config,module,plan,variableschema,hcloverride}` → `internal/{config,module,plan,variableschema,hcloverride}`；
  6. `nib/{sandbox,harness,mcp,tool}/spec`、`nib/tool/gotool`、`nib/spec/{condition,cty,sandbox_runtime}.go` → `internal/{sandbox,harness,mcp,tool}/spec`、`internal/tool/gotool`、`internal/spec/`；
  7. `nib/provider`（`schema.go`/`json_codec.go`/`config.go` HCL 部分） → `internal/provider`；
  8. `nib/gitx`、`nib/actor/mcpjournal`、`nib/mcpserver` → `internal/{git,actor/mcpjournal,mcpserver}`；
  9. `nib/server` 中混装的 Run/Plan/Vars/MCP 旧 `sofa` 路由与 `nib/examples/minimal_domain` → `internal/server` 与 `internal/examples/minimal_domain`（`nib/server` 仅保留纯工作面壳子或留待阶段 E 填充）。
- **严禁触碰的禁区**：
  - **纯搬迁与改行为严格物理分离（铁律 2）**：本片只允许移动目录、修正 `import` 路径与必要过渡 `type` 别名，**严禁**在搬迁过程中顺手修改调度算法、Actor 状态机或任何业务行为；
  - 严禁触碰保留在 `nib/` 的纯净底座资产（2.1 节清单：`sched`/`sysinfo`/`devicehealth`/`actor/registry`/`actor/gen/registry`/`brand`/`protocol`/`daprhost`/`actorrt`/`actorspec`/`specgen`/`actor/relay`/`blob`/`redact`/`checkpoint`/`artifact`/`sandbox/runtime`/`harness`/`tool/runtime`/`session`/`model`）；
  - 严禁修改 `web/**`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Move | `nib/actor/run` → `internal/actor/run` | 迁回 DAG 推进、`after_chain`、`work_promotion`、`publication` 与 cty 钩子 |
| Move | `nib/actor/{config,mergeapi}` → `internal/actor/{config,mergeapi}` | 迁回 `ConfigActor` 与 `mergeapi` |
| Move | `nib/actor/node` → `internal/legacy/node` | 暂迁旧手写 `NodeActor` 解除 `[NIB001]` 编译死锁 |
| Move | `nib/worker/{daemon,executor}` → `internal/legacy/worker/{daemon,executor}` | 暂迁旧四动词执行栈 |
| Move | `nib/{config,module,plan,variableschema,hcloverride}` → `internal/...` | 迁回 `golden`/`hcl/v2`/`go-cty` 编译期加载与 `.sofaplan` 归档包 |
| Move | `nib/{sandbox,harness,mcp,tool}/spec`, `nib/tool/gotool`, `nib/spec/{condition,cty,sandbox_runtime}.go`, `nib/provider` → `internal/...` | 迁回 HCL Block Schema 与 cty 求值包 |
| Move | `nib/gitx`, `nib/actor/mcpjournal`, `nib/mcpserver`, `nib/server`（旧路由）, `nib/examples/minimal_domain` → `internal/...` | 迁回 Git 账本、MCP 账本、旧 `sofa` 路由与 `minimal_domain` |
| Modify | `cmd/...`, `internal/...`, `tests/...` | 同步更新全部 `import` 路径 |

---

## 3. 核心契约与验收标准

1. `go list -deps ./nib/...` 确认 `nib/...` 下所有剩余包均零 `golden`、零 `hcl/v2`、零 `go-cty`、零 `internal/...` 导入。
2. 旧 `sofa` 全量单元测试、集成测试与阶段 A 基线混沌门禁（`tests/chaos/baseline_regression_test.go`）100% 原样通过。
3. 门禁验收：`go run scripts/check-go-quality.go`（含 `[NIB001]`）与 `scripts/verify-tla.sh` 全绿。
