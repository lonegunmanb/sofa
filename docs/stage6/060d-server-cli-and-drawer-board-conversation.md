# 分片 060d（P0 最高优）：REST 看板消息与跨 Epoch 连续日志 API、CLI `--clear-chat` 及 `NodeInspectorDrawer.vue` 看板聊天落地

## 1. 目标与边界

1. **REST API 升级与跨 Epoch 无缝日志拼接（`internal/server/`）**：
   - `NodeDetailResponse` 新增 `Conversation []session.ConversationEntry \`json:"conversation,omitempty"\``（返回当前节点完整对话记录，前端可默认展示未归档记录并折叠查看 `archived` 历史轮次）；
   - 新增语义化看板留言路由 `GET /api/v1/runs/{run_id}/nodes/{node_id}/messages` 与 `POST /api/v1/runs/{run_id}/nodes/{node_id}/messages`（同时 **100% 保留** `POST /api/v1/runs/{run_id}/nodes/{node_id}/diary-messages` 兼容别名）：
     - `POST` 处理时自动查询当前 `RunState` 计算 `runPaused`，调用 `Backend.EnqueueInterjection`；若目标节点原处于 `FAILED` 且本次留言触发了自动唤醒（返回状态变为 `QUEUED_SLOT` / `RUNNING`），确保 `RunActor` 同步唤醒至 `RUNNING`；
     - 当节点处于 `SUCCEEDED` 或挂起在 `trap_human` / `trap_pr_closed` 时被拒绝，映射为 `409 Conflict` 并返回清晰可读错误提示；
   - `POST /api/v1/runs/{run_id}/nodes/{node_id}/rerun` 请求体新增可选布尔字段 `clear_conversation`（透传至 `RunActor.RerunNode`）；
   - **修复跨 Epoch 日志切换 `404` 断层并原生支持尾部窗口截断（`GET /api/v1/runs/{run_id}/nodes/{node_id}/logs`）**：
     - 当显式传入 `?epoch=N` 时：保持单 Epoch 精确查询语义（不存在仍返回 `404`，兼容 `sofa logs --epoch N`）；
     - 当**未传 `?epoch=`** 时：支持可选参数 `?tail_lines=K`（`K > 0`）：
       - 未传 `tail_lines` 时按 `e = 1 .. CurrentEpoch` 升序遍历 `BlobStore` 流式拼接输出；
       - **传入 `tail_lines=K`（Web UI 默认传 `tail_lines=500`）时，按 `e = CurrentEpoch .. 1` 从新到旧倒序读取已存在的日志分片，累计凑够最后 `K` 行即立刻停止向前读取更早的历史轮次**（避免在远端 S3 上对 10 轮重跑节点串行发起 10 次网络请求），最终仍按时间正序输出这 `K` 行 NDJSON，并在发生截断时写入响应头 `X-Sofa-Logs-Truncated: true`；
       - 若所有 Epoch 均尚未归档落盘（例如节点刚启动 Epoch 1，或刚回答完决策进入 Epoch 2），返回 **`200 OK` 空 NDJSON 响应体**（而非 `404`），彻底消灭回答决策切换 Epoch 瞬间前端拉日志 `404` 报错与历史日志丢失问题！
2. **CLI 同步增强（`internal/cli/ops_cmd.go`）**：
   - `sofa rerun <run_id> <node_id>` 新增 `--clear-chat` 布尔标志（映射至请求体 `clear_conversation`）；
   - 为 `sofa interject` 增加语义化命令别名 `Aliases: []string{"comment", "msg"}`，输出中同步展示是否触发了节点自动唤醒（如 `auto_resumed=true, epoch=2, status=RUNNING`）。
3. **立即升级现有 `NodeInspectorDrawer.vue` 为 `jjc` 风格看板对话流（`web/`）**：
   - 在 `078a` 无极画布尚未落地前，**立即修复并升级当前线上正在使用的 `RunDetailView.vue` + `NodeInspectorDrawer.vue`**：
     - 修复 `RunDetailView.vue` 实时日志地址对齐：同时兼容 `node.address` 与 `node.canonical_address` 归集 `liveLogsByNode`，并在收到 `kind === 'board_message' || kind === 'human_interjection'` 或 `sofa.run.events` 节点状态变化时通知抽屉实时刷新看板对话；
     - 在 `NodeInspectorDrawer.vue` 中移除令人困惑的旧 `Interjection Timeline`（`PENDING`/`DRAINED`），替换为统一的 **`Board Conversation`（节点看板对话区）**：
       - 按 `timeline_seq` 顺序连贯展示：`[Human]` 留言气泡、`[Agent]` 回帖气泡（由 `sofa_post_message` 产生）、内联历史已答复/待答复的 `DecisionCardItem`（待答复卡片可直接原地勾选提交，已答复卡片展示当时选中的答案与补充说明，避免上下文割裂）、以及 `rerun_divider` 重跑分界条（若有 `archived` 历史轮次提供折叠展开开关）；
       - 底部统一聊天输入框（支持 `Ctrl+Enter` / `Cmd+Enter` 快捷发送）：当节点处于 `trap` 审批态时提示先在上方审批卡选择动作；当节点处于 `SUCCEEDED` 时禁用直接发帖并引导使用上方带留言的 `Rerun Node`；在 `RUNNING` / `WAITING_HUMAN`（非 `trap`）/ `FAILED` / `PAUSED` 下均可直接发送留言（保留可选 `Wait for confirmation after agent replies` 复选框）；
       - `Rerun Node` 控制栏新增 `Clear conversation history` 复选框（默认不勾选，对应 `clear_conversation`）。

**前置依赖**：`060c`。

---

## 2. 涉及包与文件清单（严格限定 6 个核心区域）

- `internal/server/{handlers.go,server.go,server_test.go}`
- `internal/cli/{ops_cmd.go,command_test.go}`
- `web/src/api/{types.ts,client.ts}`
- `web/src/views/RunDetailView.vue`
- `web/src/components/NodeInspectorDrawer.vue`
- `web/src/__tests__/{run-dag-ws.spec.ts,waiting-human-contract.spec.ts}`（及新增 `board-conversation.spec.ts`）

---

## 3. 保姆级实现细则与防坑约束

1. **后端跨 Epoch 日志流式拼接细节（`handleGetNodeLogs`）**：
   - 未指定 `epoch` 查询参数时，先校验 `run_id` 与 `node_id` 合法存在（若 Run 或 Node 本身不存在，依然返回 `404`！仅当节点合法存在但部分或全部 `epoch-k.jsonl` 尚未写入 `BlobStore` 时跳过 `blob.ErrNotFound`）；
   - 设置响应头 `Content-Type: application/x-ndjson; charset=utf-8` 与 `X-Content-Type-Options: nosniff`，按 `1..maxEpoch` 逐个读取并拷贝，若某分片非空且末尾字节不是 `\n` 则补写一个 `\n`，防止相邻 Epoch 首尾两行粘连导致 `JSON.parse` 失败。
2. **前端历史日志与实时流无缝去重衔接及过渡期立竿见影止血红线**：
   - **提前消除 `RunDetailView.vue` 的 `O(E^2)` 逐 Token 拷贝**：不等 `078b`，在本 P0 分片中立即将 `RunDetailView.vue` 的 `run` 改为 `shallowRef`，并将 `handleWSEvent` 中的 `[...existing, logEv]` 改为原地 `push` 分桶 + `queueMicrotask` 批量刷新（兼容 `flushPromises()` 单测），当场解决当前线上流式输出时的数组复制卡顿；
   - **提前为 `NodeInspectorDrawer.vue` 加上 `300` 行默认尾部窗口保护**：抽屉默认调用 `getNodeLogs(runId, nodeAddr, { tailLines: 500 })`，且日志区 DOM 默认仅渲染最新 `300` 行（顶部提供「加载更早日志」按钮），防止跨 Epoch 拼接多轮几十 MB 日志后一次性挂载数万个 `.log-line` DOM 卡死浏览器；
   - `combinedLogs` 合并 `historicalLogs`（已包含归档日志）与 `props.liveLogs`（包含正在运行的 `eN` 实时 WebSocket 事件）时，按 `(epoch, event_id)` 或稳定特征键去重并按 `(epoch, timestamp)` 保序；
   - **严禁多余的全 Run `listDecisions` 扫描**：`NodeInspectorDrawer.vue` 直接使用 `getNode` 返回的 `detail.decision_cards` 与 `detail.conversation`（仅在 `detail.status === 'WAITING_HUMAN' && !detail.decision_cards?.length` 命中非 `worker` 宿主 `trap` 卡时才兜底单次查询 `listDecisions({ run_id, status: 'PENDING' })`，常规打开 `worker` 节点**零 `listDecisions` 请求**！）；
   - 当 WebSocket 推送 `sofa-events` 中 `kind === 'board_message'` 或 `kind === 'human_interjection'`，或 `sofa.run.events` 推送当前选中节点的新状态/新 Epoch 时，抽屉带 `150ms` 防抖轻量重新拉取 `getNode`，实现 Agent 在容器内调 `sofa_post_message` 的瞬间，前端看板聊天区自动弹出 `[Agent]` 回复气泡！
3. **重编译前端静态产物门禁**：
   - 完成前端修改并通过 `npm --prefix web run typecheck` 与 `npm --prefix web test -- --run` 后，必须运行 `go run ./scripts/build-webui.go`（或项目构建脚本）确保内嵌资源（若适用）与 Go 端全量测试一致通过。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`internal/server/server_test.go`**：
   - **跨 Epoch 日志拼接测试**：写入 `epoch-1.jsonl`（2 行），令节点当前处于 `CurrentEpoch = 2`（`epoch-2.jsonl` 尚未归档），请求无 `?epoch=` 的 `GET .../logs` 断言返回 `200 OK` 且精确包含 `epoch-1` 的 2 行日志（零 `404`）；随后写入 `epoch-2.jsonl`（1 行）再次请求，断言按序返回全部 3 行；请求 `?epoch=2` 仅返回第 2 轮的 1 行；对不存在的节点请求仍返回 `404`。
   - **看板留言路由与智能唤醒测试**：对 `POST .../messages` 与兼容路径 `POST .../diary-messages` 分别测试：向 `WAITING_HUMAN`（`request_decision`）和 `FAILED` 节点发留言返回 `200 OK` 并唤醒节点与 Run；向 `trap_human` 或 `SUCCEEDED` 节点发留言返回 `409 Conflict`。
   - **`POST .../rerun` `clear_conversation` 透传测试**：验证 `{"reason": "重来", "clear_conversation": true}` 准确传达至后端并归档旧对话。
2. **`internal/cli/command_test.go`**：
   - 验证 `sofa rerun <run> <node> --reason "fix" --clear-chat` 发送 `clear_conversation: true`，以及 `sofa comment <run> <node> -m "请汇报进度"` 正常工作。
3. **`web/src/__tests__/board-conversation.spec.ts`**：
   - 渲染包含 `human_message`、`agent_reply`、已答复 `decision_request`/`decision_response`、`rerun_divider` 及待答复 `DecisionCard` 的节点详情，断言按 `timeline_seq` 连贯展示聊天流；
   - 模拟回答 `request_decision` 卡片进入 `e2`（此时 `e2` 无归档日志、通过 WS 推送 `e2` 的 `board_message` 与 `assistant_message_delta`），断言 `e1` 历史日志不丢失、无 `404` 报错横幅，且聊天区实时刷出 Agent 的新回复。
