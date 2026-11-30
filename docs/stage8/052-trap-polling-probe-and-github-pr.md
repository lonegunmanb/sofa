# 分片 052：默认 `1m` 持久化轮询引擎、`trap "probe"` 与 `trap "github_pr"`（含 CI 结算及关闭干预）

## 1. 目标与边界

1. 在 `RunActor` 与 `WorkerDaemon` 之间实现无 Webhook 的纯持久化定时轮询机制：轮询间隔 `poll_interval` 省略时**统一默认 `"1m"`**；等待间隙零容器、零槽位占用，仅在单次轮询触发的那几百毫秒内发起短探针请求。
2. 实现 `trap "probe"` 处理器：按 `poll_interval` 在所绑定 `sandbox`（`host` 或一次性短容器）中调用 `go_tool` / `external_tool`，依据返回的 `{ status, summary, payload }` 判定继续等待、放行或触发 `rework`。
3. 实现 `trap "github_pr"` 处理器：复用 `049` GitHub API 客户端轮询 PR 合并状态、Review 结论与 Check Runs / Commit Statuses，完整落地 **`checks_fail_fast`（默认 `false` 等本轮全部检查结算打包）**、**PR 未合并被关闭时自动弹出人工干预卡片**，以及 **PR 合并后自动将宿主节点最终 `upstream` 推进至 `merge_commit_sha`**。

**前置依赖**：`051`。

---

## 2. 涉及包与文件清单

- `internal/trap/runtime/{poller.go,probe_handler.go,github_pr_handler.go}`（新增）
- `internal/trap/runtime/{probe_handler_test.go,github_pr_handler_test.go}`（新增）
- `internal/worker/daemon/{daemon.go,daemon_test.go}`（暴露短耗时 `PollTrap` 端点）
- `internal/actor/run/{after_chain.go,run_actor_test.go}`

---

## 3. 实现细则与防坑约束

1. **统一轮询调度与超时语义（`after_chain.go`）**：
   - `trap "probe"` 与 `trap "github_pr"` 的 `poll_interval` 省略时取常量 `DefaultTrapPollInterval = time.Minute`（显式配置须为 `> 0` 的 Go duration）；
   - 进入步骤时立即执行首次探测（第 0 秒快速反馈），若结果为 `WAITING` 则注册周期为 `poll_interval` 的 Dapr Reminder 并释放锁；若配置了 `timeout` 且 `now >= ArmedAt + timeout`，注销 Reminder 并将步骤标为 `FAILED`（报错指明超时及最后一次观测状态摘要）。
2. **`trap "probe"` 探针契约（`probe_handler.go`）**：
   - 平铺字段：必填 `tool`（已注册 `go_tool` / `external_tool` ID，其静态输出结构必须包含必填字符串字段 `status`，可选字符串 `summary` 与任意类型 `payload`），可选 `sandbox`（遵循 `0 / 1 / >=2` 规则）、`input`（传入工具的参数对象）、`env_refs`、`poll_interval`（默认 `"1m"`）、`timeout`、必填 `pass_on` 与可选 `rework`；
   - 单次轮询返回 `status` 命中 `pass_on` → `SUCCEEDED` 并暴露 `{ outcome = status, summary, payload }`；命中 `rework.on` → 携带 `summary` 触发 `051` 返工逻辑；其余值（如 `"pending"` / `"waiting"`）→ 保持 `ARMED` 等待下一轮 Reminder。
3. **`trap "github_pr"` 状态机与三大核心规则（`github_pr_handler.go`）**：
   - 平铺字段：必填 `source`（`source` 块引用）与 `pr_number`（正整数，如 `action.github_pr.upsert_pr.pr_number`），可选 `env_refs`、`poll_interval`（默认 `"1m"`）、`checks_fail_fast`（`bool`，**默认 `false`**）、`timeout`、必填 `pass_on`（合法值子集：`["merged", "approved", "checks_passed"]`，常用 `["merged"]`）与可选 `rework`（合法 `on` 枚举：`["changes_requested", "checks_failed"]`）。
   - **规则 A —— 合并放行与 `upstream` 自动推进**：
     - 当 `pr.Merged == true && pr.MergeCommitSHA != ""` 且 `"merged"` 位于 `pass_on` 时，步骤 `SUCCEEDED`；
     - 同时写入 `AfterStepRecord{ UpdatedURL: source.URL, UpdatedBranch: pr.Base.Ref, UpdatedSHA: pr.MergeCommitSHA }`，并公开输出 `{ pr_number, outcome = "merged", state = "merged", merge_commit_sha = pr.MergeCommitSHA, url = source.URL, branch = pr.Base.Ref, commit_sha = pr.MergeCommitSHA }`，使所属 `worker` 完成后自动以合并后的主干提交作为下游/下一片 `upstream`！
   - **规则 B —— CI 检查失败结算策略（`checks_fail_fast`）**：
     - 聚合当前 `pr.Head.SHA` 下的 GitHub Check Runs（`/commits/{ref}/check-runs`）与 Combined Status（`/commits/{ref}/status`）；
     - 若存在至少 1 项失败（`conclusion` 为 `failure` / `timed_out` / `cancelled` / `action_required` 或 status `failure` / `error`）：
       - **`checks_fail_fast == false`（默认）**：若同一 `head_sha` 上仍有任何 Check 处于 `queued` / `in_progress` / `pending`，**本轮暂不触发返工**，保持 `ARMED` 等全部在跑检查结束；一旦全部检查均已进入终态，将**所有失败项**的名称、链接与输出摘要汇总为一份完整 Markdown 报告，触发 `"checks_failed"` 返工；
       - **`checks_fail_fast == true`**：无需等待其余在跑检查，立即携带已失败项报告触发 `"checks_failed"` 返工。
     - 防重复打回保护：记录当前 `caller` Epoch 期望的最新 `head_sha`，忽略早于当前推送提交的旧 SHA 陈旧检查结果。
   - **规则 C —— PR 未合并被关闭（被拒绝）的人工干预兜底**：
     - 当观测到 `pr.State == "closed" && !pr.Merged` 时：立即暂停轮询 Reminder，生成 `DecisionKindTrapPRClosed` 人工决策卡片（标题说明 `PR #<n> 已被未合并关闭`，固定两个选项：`"continue_rework"`「打回当前 worker 继续修改（重跑时将重新创建新 PR）」与 `"abort_run"`「放弃并终止本次 Run」），将步骤与 Run 状态置为 `WAITING_HUMAN`：
       - 人类选 `"continue_rework"`（可附修改指示）：触发对 `caller` 的 `AdvanceForRework`（不受 `max_reworks` 阻断，开启新一轮开发，后续流经 `action.github_pr` 时因原 PR 已 `closed` 会自动创建新 OPEN PR）；
       - 人类选 `"abort_run"`：将该节点与当前 Run 标记为 `FAILED`（附带人类终止说明）并干净停止。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/trap/runtime/github_pr_handler_test.go`（`httptest.Server` 状态演进模拟）**：
  - 验证 `poll_interval` 省略时精确采用 `1m` 默认值；
  - 模拟 `3` 个 Check 中第 1 个先 `failure`、后 2 个 `in_progress`：验证默认 `checks_fail_fast = false` 下第 1 次轮询继续等待，第 2 次轮询第 3 个也 `failure` 后一次性返回包含全部 2 个失败 Check 的汇总报告；设 `checks_fail_fast = true` 时第 1 次轮询立即返回返工；
  - 模拟 Reviewer 提交 `CHANGES_REQUESTED` 评论：准确提取评论正文与行级意见触发返工；
  - 模拟 PR 被直接 Close（`merged = false`）：验证未标败、未盲等，而是生成 `DecisionKindTrapPRClosed` 卡片并覆盖选 `"continue_rework"` 与 `"abort_run"` 两条分支；
  - 模拟 PR `merged = true`：验证宿主 `worker` 最终发布的 `(WorkBranch, CommitSHA)` 自动更新为 `(base_branch, merge_commit_sha)`。
