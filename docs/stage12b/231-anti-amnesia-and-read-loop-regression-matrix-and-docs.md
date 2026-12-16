# 分片 231：防压缩失忆与防只读空转十大回归矩阵总验收、本地四插件联编验证与架构契约文档收口

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md) 全文。
> **前置依赖**：`225`、`226`、`227`、`228`、`229`、`230`。
> **工作量预算**：`C=2, B=2, L=1 (集成回归套件+文档同步), S=2, G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `219`–`230` 全部子模块就位后，编写端到端跨层联合回归测试矩阵（将 `WorkerRunner` + `GitWorkspaceProbe` + `nib/session` + `nodeLogPipeline`/`SofaWorkerExecutor` + 脚本化/真实插件桥接完整串起），验证本地 4 插件安装联编无误，并同步更新顶层契约文档：
  1. 新建 `internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go`：一次性锁死 **6 大核心功能场景 + 4 大二阶并发防死锁场景（共 10 项端到端回归断言）**；
  2. 验证 4 款插件（`codex`、`claude`、`copilot`、`agy`）在新 `harness.proto` 下的本地编译/测试全绿；
  3. 同步更新 `docs/hcl-contract.md`（补充 `worker`/`qc` 的 `context_window`、`auto_compact_token_limit`、`read_only_call_cap` 属性说明）与 `AGENTS.md`（登记 Stage 12b `docs/stage12b/` 真源索引）。
- **严禁触碰的禁区**：
  - 严禁修改任何形式化 Actor 模型（`contracts/actors/*.go` / `verification/tla/**`），更**严禁在任何脚本中传递 `--force` 或 `SOFA_TLA_FORCE=1` 重跑未变更的 TLA+ 模型**；
  - 严禁通过放宽 `.golangci.yml`（`funlen <= 80`, `gocognit <= 30`）或删除 `TestProductionFilesNeverInvokeGit` 使门禁变绿。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go` | 十大场景跨层端到端回归测试矩阵（`WorkerRunner` + 真实临时 Git 仓 + `LiveSessionRegistry` + 脚本化 Harness 流） |
| Modify | `docs/hcl-contract.md` | 补充 `worker` / `dynamic_worker` / `serialized_worker` / `qc` 新增的可选上下文窗口与只读配额属性契约 |
| Modify | `AGENTS.md` | 在第 1 节 `Sources of Truth` 中补齐 Stage 12b（`219`–`231`）蓝图索引摘要 |

---

## 3. 保姆级实现步骤与十大必测回归矩阵

在 `internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go` 中逐项实现并断言以下 **10 个独立子测试**（用独立测试函数组织，每个函数 `<= 65` 行）：

1. **场景 1（轮转只读熔断与零前缀篡改，`s213a` 模式）**：
   - 驱动真实 `WorkerRunner` + `GitWorkspaceProbe` 连续发出 `sed 1,100p → rg foo → sed 101,200p → git status` 互不重复只读 `EXEC` 序列；
   - 断言：第 25~34 次收到 `[HARNESS BUDGET]` 倒计时尾注；第 36 次在 `PreToolUse` 被精准 `deny`；已发出的历史轮次提示词前缀 0 篡改。
2. **场景 2（提交后空转识别与纯文档/纯产物任务 0 误杀，`s213a` 18:19 模式）**：
   - 先修改 1 个 `.md` 文件并调 `sofa_checkpoint` 推进 `CommitSHA`，随后连续跑纯只读 `shell`：断言令牌桶仅封顶回满 `35`（第 36 次被拒），累计 `60` 次无变更调用时 `checkpoint_watchdog` 触发 Post-Commit Stall 硬警告；
   - 对照组：持续分段编辑未跟踪目录 `specs/demo/spec.md` 以及仅向 `artifactsDir/summary.md` 写入报告的任务全程 **0 拒止、0 误杀**。
3. **场景 3（绕锁后门、越权写与测试刷票防护）**：
   - `Tokens == 0` 时：① `cd pkg && sed -n '1,50p' a.go` 被快拒且**不扣 `ProbationPass`**；② 跑第 1 次 `go test ./...` 获 `+15` 回血，同快照跑第 2 次 `go test ./...` **0 回血**；③ 用 `python3 -c "open(...)"` 烧光 2 张 `ProbationPass` 后锁死 `EXEC`；④ 尝试写 `WritablePaths` 之外的文件或无字节变化的空写 **0 回血**；唯有合法路径真实修改回满 `35`。
4. **场景 4（同 Turn 静默压缩竞态与修改文件失效回注）**：
   - 先读 `a.go` 与 `b.go`，再修改 `a.go`，随后模拟插件发出 `CompactionCompleted`（紧跟 `180K -> 35K` 用量采样）；
   - 断言：物理快照**只回注 1 次**（`highWaterTokens` 幂等去重生效），且回注文本明确标记 `b.go` 已读无需重读、而 `a.go` 为 `[MODIFIED SINCE LAST READ]`！
5. **场景 5（80% 水位主动换脑、16 KiB 坐标保留与 Stage 11 `LiveSessionRegistry` 同步）**：
   - 配置 `ContextWindow = 128000`（Codex 有效线 `115200`，80% 水位 `92160`）：当单长 Turn 内 `CurrentContextTokens` 达到 `93000` 时立即进入 `HANDOFF_DRAINING` 锁死新只读调用；
   - 模型调用 `sofa_checkpoint` 提交 `10 KiB` 精确代码坐标交接单 → 断言旧会话正常收到 Checkpoint 返回后受控退出并 `Close`、拉起全新会话（`session_id` 更新且 **`LiveSessionRegistry` 实时查到新 `session_id`**！），新会话首轮四段式 Prompt 完整包含 10 KiB 交接单（无 4 KiB 截断）与 `git diff --stat`。
6. **场景 6（高推理流 20 MiB 日志防截断）**：
   - 单节点执行期间发射 `40,000` 条 `assistant_reasoning_delta`（`> 20 MiB`）后再执行工具调用与 `sofa_complete_work`；
   - 断言归档 JSONL 日志中所有 `tool_execution_start`、`tool_shell_output`、`tool_execution_complete` 与 `assistant_message` **100% 完整无丢帧**。
7. **场景 7（二阶边界：空工作树换脑零死锁 + 排空期 `sofa_complete_work` 结项短路）**：
   - 子用例 A：0 文件修改时冲上 80% 水位 → `sofa_checkpoint` 纯 Diary 成功落盘换脑，`ConsecutiveNoChangeCheckpoints == 0`；
   - 子用例 B：80% 排空期内直接调 `sofa_complete_work` → 直接成功进入 Gatekeeper/QC，绝不多开第 2 个空会话。
8. **场景 8（二阶边界：并发 4 工具 `pendingAdvisoryContext` 单次消费 + 旧代际迟到高水位丢弃）**：
   - 断言 4 个并发 `PreToolUse` 仅消费 1 次尾注；换入 `gen=2` 新会话后迟到的 `gen=1, FillRatio=0.91` 事件被静默忽略。
9. **场景 9（二阶边界：子代理 `180K -> 12K` 用量混流零假暴跌）**：
   - 验证子代理小请求穿插在主会话 `180K` 请求之间时，绝不误触发静默压缩回注。
10. **场景 10（二阶边界：`DENY_FEEDBACK_MODE_BLIND` 盲撞 2 次受控抢占续跑）**：
    - 验证 `BLIND` 模式插件在 `Tokens == 0` 盲撞 2 次后受控中断当前 Turn（0 错误重试），并在下一轮 `StartTurn` Prompt 中收到去重后的拒止原因。

---

## 4. 全阶段总验收门禁命令（全部 0 错误方可收官）

```bash
# 1) 核心与宿主全仓测试 + 静态质量门禁（含 funlen<=80, gocognit<=30, hookspurity, nibboundary）
go run ./cmd/hookspurity ./nib/... ./internal/... ./cmd/... ./pkg/...
go run ./scripts/check-go-quality.go
go test ./nib/... ./internal/session/... ./internal/worker/... ./internal/legacy/worker/daemon/... -count=1

# 2) 四大外部 Harness 插件全量单测
(cd plugins/sofa-harness-codex && go test ./... -count=1)
(cd plugins/sofa-harness-copilot && go test ./... -count=1)
(cd plugins/sofa-harness-claude && uv run pytest)
(cd plugins/sofa-harness-agy && uv run pytest)
```
