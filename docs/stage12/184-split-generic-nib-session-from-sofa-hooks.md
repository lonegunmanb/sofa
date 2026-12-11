# 分片 184：拆分通用 `nib/session` 与 `sofa` 专属会话钩子

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`178`、`181`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 将领域无关的通用会话控制内核迁入 `nib/session`：
     - `runner.go`（含 `OnSessionOpened`）、`gates.go`（插话检查、强制检查点、`roundComplete`、`pauseRequested`、`CallerSource` 围栏）、`watchdog.go`、`quota.go`、`recovery.go`、`remediation.go`、`diary.go`、`protocol_tools.go`、`pseudo_tool.go`、`previous_epoch_tools.go`；
  2. 将软件工程专属文件留在 `internal/session`（并通过 `nib/session` 提供的通用扩展工具/门禁回调注册接口挂载）：
     - `git_chmod.go`、`gitignore.go`、`arbitration.go`、`arbitration_prompts.go`、`qc_ledger.go`；
  3. 消除 `nib/session` 对 `internal/git` 与 `internal/worker/spec` 的任何依赖（`internal/session` 对已迁出符号保留过渡 type alias）。
- **严禁触碰的禁区**：
  - 严禁削弱任何四道门禁语义（插话拦截、`checkpointPending`、`roundComplete` + `activeToolCalls`、`sofa_pause`、`<mcp_agent_*>` 提示词围栏、`isReadOnlyBuiltInTool`）；
  - 严禁修改 `WorkerRunner` 的 QC/仲裁行为。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/session/*.go` | 迁移通用会话执行器、四道门禁、看门狗、配额、日记与协议工具（支持通过 `brand.Config` 配置协议工具名前缀） |
| Modify | `internal/session/` | 保留 `git_chmod.go`、`gitignore.go`、`arbitration*.go`、`qc_ledger.go` 及指向 `nib/session` 的过渡 type alias |

---

## 3. 核心契约与验收标准

1. `nib/session` 可独立编译并运行全量门禁/看门狗/配额/暂停单测，零 `internal/git` 或 `internal/worker/spec` 依赖。
2. `sofa` 的 `git_chmod`、`.gitignore` 守卫、QC 问题账本与 `duo_review` 仲裁全部通过 `nib/session` 扩展点正常工作，测试零回归。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿，且 `nibboundary ./nib/...` 零告警。
