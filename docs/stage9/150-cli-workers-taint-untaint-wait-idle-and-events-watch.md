# 分片 150：CLI Worker 污点管控与零竞态排干等待命令（`sofa workers taint / untaint / wait-idle`、`workers list` 与 `sofa events watch --worker`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md) §2.7。
> **前置依赖**：`148`（`PUT` / `PATCH /api/v1/workers/{process_id}/taints` 与 `GET /api/v1/workers` `taints` 投影）、`149`（SEP-3415 四类 Worker 事件与 `process_id` / `tainted_only` 过滤）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：**仅修改 `internal/cli/` 单包**，提供面向运维人员与自动化 Shell 管道的完整 CLI 污点控制及零竞态排干阻塞能力：
  1. **专用退出码 `ExitTaintsCleared = 3`（`internal/cli/command.go`）**：
     - 在 `command.go` 新增常量 `ExitTaintsCleared = 3` 与错误包装类型 `taintsClearedError`，在 `ExitCode(err)` 中精确映射 `errors.As(err, &taintsCleared)` → `ExitTaintsCleared`（`3`）；
  2. **`sofa workers list` 扩展（`internal/cli/workers_cmd.go`，兼容 Track D 分片 `141` 表头列序）**：
     - 表格紧随 `STATUS` 列之后新增 `TAINTS` 列（有污点显示升序逗号串如 `canary,upgrading`，无污点显示 `-`）：
       - 若合入时 Track D 分片 `141` 已落地，完整表头精确为：`PROCESS_ID HOST/OS IP STATUS TAINTS RUNTIMES NESTED_VIRT CPU (USED/ALLOC) MEMORY (USED/ALLOC) GPUS (USED/HEALTHY/TOTAL) NOTES`；
       - 若在 `141` 之前独立执行，表头精确为：`PROCESS_ID HOST/OS IP STATUS TAINTS CPU (USED/ALLOC) MEMORY (USED/ALLOC) GPUS (USED/HEALTHY/TOTAL) NOTES`（后执行的 `141` 保持 `TAINTS` 在 `STATUS` 右侧、`RUNTIMES` 在 `TAINTS` 右侧）；
     - `Pending Queue` 表中的 `placementRejectionsEntry` 新增 `Tainted int`（`json:"tainted"`），`Summary()` 在 `host_disabled=%d` 后追加 `tainted=%d`；
  3. **`sofa workers taint` 与 `sofa workers untaint`（`internal/cli/workers_cmd.go` + `client.go`）**：
     - `sofa workers taint <process_id> <taint>... [--replace] [--wait] [--timeout <dur>] [--json]`：
       - 支持多个位置参数或逗号分隔（如 `sofa workers taint w1 upgrading,canary`）；客户端先用 `corespec.NormalizeTaintSet` 做快速语法预检（非法直接返 `ExitUsage = 2`）；
       - 默认调用 `PATCH /api/v1/workers/{id}/taints` `{"add": taints}`；传 `--replace` 时调用 `PUT /api/v1/workers/{id}/taints` `{"taints": taints}`；
       - 未传 `--wait` 时：默认向 `stdout` 输出简洁可读确认行（含当前 `taints` 与 `active_slots`），传 `--json` 时输出紧凑 JSON；
       - **传 `--wait` 时**：打污点成功后立即无缝进入 `waitWorkerIdle` 零竞态排干等待流程，最终向 `stdout` 输出单行结算 JSON！
     - `sofa workers untaint <process_id> [<taint>...] [--all] [--json]`：
       - `--all` 与 `<taint>...` 位置参数严格互斥（同时传或都不传均返 `ExitUsage = 2`）；
       - `--all` 调 `PUT /api/v1/workers/{id}/taints` `{"taints": []}`；传具体污点名调 `PATCH /api/v1/workers/{id}/taints` `{"remove": taints}`；
  4. **`sofa workers wait-idle <process_id> [--allow-untainted] [--timeout <dur>]`（零竞态 Subscribe-Before-Snapshot 协议）**：
     - 支持位置参数 `<process_id>` 或从非空 `stdin` 读取首行（纯文本 `process_id` 或 `{"process_id": "..."}`，支持 `sofa workers taint w1 upgrading --json | sofa workers wait-idle` Unix 管道串联！）；
     - **Step 1（Subscribe 锚定游标）**：调用 `/mcp` `events/poll`（`name: "sofa.control.event"`, `arguments: {"process_id": id, "event_names": ["sofa.worker.drained", "sofa.worker.taints_cleared", "sofa.worker.liveness_changed"]}`, **严禁传 `tainted_only: true`** 以免服务端滤掉 `taints_cleared`, `cursor: null`）获取尾部 `cursor`；
     - **Step 2（Snapshot 权威核验）**：调用 `GET /api/v1/workers?include_dead=true` 查找 `process_id`：
       - 未找到 → `stdout` 输出一行 `{"process_id": id, "settled": false, "aborted_reason": "not_found"}` 并返回普通错误（退出码 `1`）；
       - `status == "DEAD"` → `stdout` 输出一行 `{"process_id": id, "status": "DEAD", "settled": false, "aborted_reason": "worker_dead"}` 并返回普通错误（退出码 `1`）；
       - `!allowUntainted && len(taints) == 0`（机器当前无污点，说明在两步命令间隙已被他人并发 `untaint` 清空或运维忘打污点）→ `stdout` 输出一行 `{"process_id": id, "status": status, "taints": [], "active_slots": slots, "settled": false, "aborted_reason": "taints_cleared"}` 并返回 `&taintsClearedError{...}`（**退出码 `3`**）；
       - `active_slots == 0` → `stdout` 输出一行 `{"process_id": id, "status": status, "taints": taints, "active_slots": 0, "drained": len(taints) > 0, "settled": true}`，**退出码 `0`**！
     - **Step 3（Stream -> Poll 阻塞等待）**：从 Step 1 `cursor` 建立 `events/stream`（断线回退 `events/poll`，发生 `truncated: true` 或流心跳时重跑 Step 2 快照对账）：
       - 收到 `sofa.worker.drained`：立即重拉快照做四分支完备复核——① 未找到或 `status == "DEAD"` 写 JSON 退 **`1`**；② `!allowUntainted && len(taints) == 0` 写 JSON 退 **`3`**；③ **若 `active_slots > 0`（排干瞬间被容忍该污点的新灰度任务抢占了槽位），不报错也不退出，继续留在事件流循环等待下一次 `drained`**；④ 确认 `active_slots == 0` 后写单行 JSON，退出码 **`0`**；
       - 收到 `sofa.worker.taints_cleared`（且 `!allowUntainted`）：写 `aborted_reason: "taints_cleared"` 单行 JSON，返回 `&taintsClearedError{...}`（退出码 **`3`**）；
       - 收到 `sofa.worker.liveness_changed`：`status == "SUSPECT"` **继续等待自愈不退出**；`status == "DEAD"` 写 `aborted_reason: "worker_dead"` 单行 JSON，退出码 **`1`**；
       - `--timeout` 到期：**先向 `stdout` 输出一行 `{"process_id": id, "settled": false, "aborted_reason": "timeout"}`**（保证下游 `jq` 管道始终拿到合法单行 JSON），再返回 `&timeoutError{...}`（退出码 **`124`**）；
  5. **`sofa events watch` 扩展（`internal/cli/events_cmd.go`）**：
     - `knownEventName` 白名单加入 `sofa.worker.task_started`、`sofa.worker.drained`、`sofa.worker.taints_cleared`、`sofa.worker.liveness_changed`；
     - 新增 `--worker <process_id>`（映射 `arguments["process_id"]`）与 `--tainted-only`（映射 `arguments["tainted_only"] = true`）过滤标志。
- **严禁触碰的禁区**：
  - **严禁**在本分片导入 `internal/mcpserver`（保持 `events_cmd.go:25` 的纯线协议客户端编译隔离红线）！
  - **严禁**修改 `web/*` 或 `internal/actor/*`。

---

## 2. 精确修改文件清单（仅 `internal/cli/` 单包）

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/cli/command.go`、`command_test.go` | `ExitTaintsCleared = 3`、`taintsClearedError`、`ExitCode` 映射 |
| Modify | `internal/cli/client.go` | `putWorkerTaints`、`patchWorkerTaints` REST 客户端方法 |
| Modify | `internal/cli/workers_cmd.go`、`workers_cmd_test.go` | `workersCmd` 标题更新为 `"Inspect and manage the worker fleet"`、`TAINTS` 列、`taint` / `untaint` / `wait-idle` 子命令实现与全时序单测 |
| Modify | `internal/cli/events_cmd.go`、`events_cmd_test.go` | 4 个新事件名白名单、`--worker` 与 `--tainted-only` 标志及过滤参数组装单测 |

---

## 3. 保姆级 TDD 执行步骤

### Step 1（Red）：先编写全矩阵失败单测

在 `internal/cli/workers_cmd_test.go` 与 `events_cmd_test.go` 覆盖以下 7 个必测场景：
1. `sofa workers list` 正确渲染 `TAINTS` 列（`-` vs `canary,upgrading`）与排队漏斗 `tainted=2`；
2. `sofa workers taint w1 upgrading canary`（`PATCH`）与 `--replace`（`PUT`），以及 `sofa workers untaint w1 canary`（`PATCH`）与 `--all`（`PUT []`）；`untaint` 同时传位置参数与 `--all` 返回退出码 `2`；
3. `sofa workers wait-idle w1` 命中**已处于 0 任务且带污点**机器：0ms 立即输出单行 JSON 退出 `0`；
4. `sofa workers taint w1 upgrading --wait`：机器初始 `active_slots = 1`，后台模拟任务释放发出 `sofa.worker.drained` 后命令立即输出单行 JSON 退出 `0`；
5. **并发清空污点中止（退出码 `3` 双路径）**：
   - 路径 A（启动前已被清空）：`w1` 当前 `taints: [], active_slots: 1`，不带 `--allow-untainted` 跑 `sofa workers wait-idle w1` → 立即输出 `aborted_reason: "taints_cleared"` 并返回退出码 **`3`**（带 `--allow-untainted` 则继续等待直至排空退出 `0`）；
   - 路径 B（等待中途被清空）：`w1` 初始 `taints: ["upgrading"], active_slots: 1`，等待期间收到 `sofa.worker.taints_cleared` → 立即解除阻塞并返回退出码 **`3`**；
6. **短暂 `SUSPECT` 容忍、`DEAD` 报错（退出码 `1`）与排干瞬间新容忍任务抢占续等**：
   - 等待期间先收到 `sofa.worker.liveness_changed(status="SUSPECT")` → 命令**不退出**；随后收到第 1 次 `sofa.worker.drained`，但此时快照复核 `active_slots == 1`（被新容忍任务抢占）→ 命令**继续等待不误退 `0`**；直到第 2 次 `sofa.worker.drained` 且复核 `active_slots == 0` → 正常退出 **`0`**；
   - 等待期间收到 `sofa.worker.liveness_changed(status="DEAD")` → 立即输出 `aborted_reason: "worker_dead"` JSON 退出 **`1`**；
7. `--timeout 50ms` 到期未排空 → `stdout` 输出 `{"process_id":"w1","settled":false,"aborted_reason":"timeout"}` 且退出码 **`124`**；`sofa events watch --event sofa.worker.drained --worker w1 --tainted-only --once` 准确收到 NDJSON 退出 **`0`**。

运行红灯验证：
```powershell
go test ./internal/cli/... -count=1
```

---

### Step 2（Green）& Step 3（Verify）：实现并全量回归

```powershell
gofmt -s -w internal/cli
go vet ./...
go test ./... -count=1
```
