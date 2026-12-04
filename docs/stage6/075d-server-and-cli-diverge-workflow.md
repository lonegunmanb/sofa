# 分片 075d：服务端 `/hcl`、`/diverge` 派生闭环、`RunActor` 覆盖派发与 `sofa diverge` CLI

## 1. 目标与边界

1. **在 `RunActor` 落地持久化 `NodeOverrides` 派发集成**：
   - `persistedRunState` 保存 `NodeOverrides map[string]PersistedNodeOverride`（记录节点生效的合并后 HCL 源码与 `OverrideMode`）；
   - 在 `prepareWorkerDispatchLocked`、`dynamic_worker` 展开及 `merge` 求值时，对命中 `NodeOverrides` 的节点调用 `075c` 的 `diverge.ApplyHCLOverride` 生成最终运行配置（同步重算 `RequiredEnvKeys` 以拉取新切换 `harness` / `model_provider` / `tool` / `mcp` 所需的凭据，并将 `self.*` / `var.*` 中的敏感字符串并入 `068` 日志脱敏词表）。
2. **在 `internal/server` 新增两个受鉴权保护的 REST 端点**：
   - `GET /api/v1/runs/{run_id}/nodes/{node_id}/hcl`：返回目标节点的可编辑 HCL 块源码、是否存在可继承的 `work_head` 提交（`has_work_head` / `work_head_sha`）及当前模块可用符号表 `available_symbols`（全程零敏感明文回显）；
   - `POST /api/v1/runs/{run_id}/nodes/{node_id}/diverge`：校验上游已 `SUCCEEDED`、校验并预检 HCL Override（语法或契约违规返回 `422` 附行列号 `diagnostics`）、执行 `061` `--allow-host-sandbox` 与 `ConfigActor.PreflightCheck` 守卫、完成自包含克隆（`.sofaplan`、复用节点制品 Blob、胜出轮次 `.jsonl` 日志、新 Run `sofa/base` & `sofa/work` 分支指针），拉起全新 `run_id` 并返回 `201 Created`。
3. **在 `internal/cli` 新增 `sofa diverge` 命令**：
   - 支持 `--hcl`（含裸属性自动包裹）、`--override-file`（支持多节点覆盖）、`--from-head`、`--replace`、`--print-hcl` 导出原块，以及与 `sofa apply` 一致的 `-n/--namespace`、`-e/--env`、`--secret-env`。

**前置依赖**：`061`, `068`, `075b`, `075c`。

---

## 2. 涉及包与文件清单（严格限定 5 个核心位置）

- `internal/actor/run/{types.go,run_actor.go,run_test.go}`
- `internal/server/{server.go,diverge_handlers.go,diverge_test.go}`
- `internal/cli/{diverge_cmd.go,root.go,cli_diverge_test.go}`

---

## 3. 保姆级实现细则与防坑约束

### 3.1 REST 契约与状态码规范（`internal/server/diverge_handlers.go`）

1. **`GET /api/v1/runs/{run_id}/nodes/{node_id}/hcl`**：
   - **归档解压缓存复用（防点开弹窗卡顿）**：优先按 `PlanSHA256` 在 `BundleCacheRoot`（或与 `075` 共享的只读归档目录缓存）复用本地已解压的 `.sofaplan` 目录，仅在本地缓存缺失时才从 `BlobStore` 下载解压，杜绝每次在 Web UI 点开 `Diverge` 代码编辑器时重复触发远端 S3 下载与 ZIP 解压；
   - 响应体 `NodeHCLResponse`：
     ```go
     type NodeHCLResponse struct {
         RunID            string                   `json:"run_id"`
         NodeAddr         string                   `json:"node_addr"` // canonical address
         Kind             string                   `json:"kind"`      // "worker" | "dynamic_worker" | "merge"
         HCL              string                   `json:"hcl"`
         HasWorkHead      bool                     `json:"has_work_head"`
         WorkHeadSHA      string                   `json:"work_head_sha,omitempty"`
         BaseSHA          string                   `json:"base_sha,omitempty"`
         AvailableSymbols diverge.AvailableSymbols `json:"available_symbols"`
     }
     ```
   - `WorkHeadSHA` 取值优先级：若原节点已有终态 `CommitSHA` 则取 `CommitSHA`；否则从 `NodeActor.GetNodeState` 取最新一个合法 `Checkpoint.CommitSHA`（若均无或等于初始 `BaseSHA` 且无检查点，则 `HasWorkHead = false`）。
2. **`POST /api/v1/runs/{run_id}/nodes/{node_id}/diverge`**：
   - 请求体 `DivergeRunRequest`：
     ```go
     type DivergeRunRequest struct {
         Namespace    string               `json:"namespace,omitempty"`     // 为空继承原 Run Namespace
         BaseMode     string               `json:"base_mode,omitempty"`     // "" | "base" (默认) | "work_head"
         OverrideMode diverge.OverrideMode `json:"override_mode,omitempty"` // "" | "merge" (默认) | "replace"
         InlineHCL    string               `json:"inline_hcl,omitempty"`    // 针对目标 node_id 的单节点 HCL（支持裸属性自动包裹）
         OverrideFile string               `json:"override_file,omitempty"` // 可选多节点 HCL Override 文件全文
         Overrides    map[string]string    `json:"overrides,omitempty"`     // 可选显式 map[canonical_addr]hclBlock
         Envs         map[string]string    `json:"envs,omitempty"`          // 可选当次新 Run 临时非敏感环境变量
         Secrets      map[string]string    `json:"secrets,omitempty"`       // 可选当次新 Run 临时敏感密钥（写入新 Run Scope）
     }
     ```
   - **五道前置校验守卫**：
     1. **节点与上游就绪校验**：目标 `targetCanon` 必须存在于原 Run（否则 `404`）；计算 `targetCanon` 的全部传递上游节点——若任一传递上游在原 Run 中状态不为 `SUCCEEDED`，返回 **`409 Conflict`**（指明尚未完成的上游节点地址；原 Run 自身即使仍在 `RUNNING` 也不阻塞、不中断原 Run）；若 `base_mode == "work_head"` 但目标节点尚无已提交的 `WorkHeadSHA`，返回 **`409 Conflict`**；
     2. **重跑子图范围校验**：计算 `ResetSet = {targetCanon} ∪ collectDownstreamNodes(plan, &sourceState, targetCanon)`；合并解析 `InlineHCL` / `OverrideFile` / `Overrides` 得到 `targetOverrides`——若任一被覆盖节点**不在** `ResetSet` 中（即属于将被直接克隆复用的已完成节点），返回 **`422 Unprocessable Entity`** 明确提示不可对已复用节点设置覆盖；
     3. **HCL 语法与契约静态/上下文预检**：调用 `diverge.ApplyHCLOverride` 预检全部 `targetOverrides`，任何语法错误、未知属性、类型不匹配或篡改 `upstream`/`terminate_tool_id`/`artifact` 均返回 **`422 Unprocessable Entity`** `{ "error": ..., "diagnostics": [...] }`；
     4. **Host Sandbox 双端门禁（对齐 `061`）**：检查原 Plan 待执行节点及 Override 切换后的 `sandbox`——若包含 `runtime == "host"` 且 `!s.cfg.AllowHostSandbox`（兼容现行 `DevMode` 标志），返回 **`403 Forbidden` / `422`** 拒绝提权；
     5. **零旧 Run 临时密钥继承 + 全量 `env_refs` `PreflightCheck`**：仅使用目标 `Namespace` + `Global` + 本次请求显式传入的 `Envs`/`Secrets`（**严禁拷贝原 `run_id` 的 `RunOverrides` 或 `ConfigActor` `ScopeRun` 密钥！**），收集原 Plan 待跑节点与 Override 新增绑定的全部 `env_refs` 调用 `Backend.PreflightCheck`，缺键返回 **`422`** `{ "error": ..., "missing_keys": [...] }`。
   - **自包含高性能并行克隆与单连接批量分支锚定（严禁逐节点串行 `git push`！）**：
     - 生成 `newRunID := "run-" + uuid.NewString()`；
     - 拷贝 `runs/{sourceRunID}/plan.sofaplan` -> `runs/{newRunID}/plan.sofaplan`；
     - **并行拷贝对象存储 Blob**：对原 Run 中所有 `addr ∉ ResetSet && rec.Status == SUCCEEDED` 的节点，使用 `errgroup`（`g.SetLimit(8)`）并发拷贝其发布的每个 Artifact Blob（至 `runs/{newRunID}/artifacts/...`）及胜出轮次日志（`daemon.NodeLogBlobKey(sourceRunID, addr, rec.CurrentEpoch)` -> `daemon.NodeLogBlobKey(newRunID, addr, 1)`），收集时加互斥锁写入新映射；
     - **按仓库分组单次批量 `git push` 锚定分支**：收集所有复用节点的 `sofa/base/{newRunID}/<addr>`（指向 `rec.BaseSHA`）、`sofa/work/{newRunID}/<addr>`（指向 `rec.CommitSHA`）以及 `targetCanon` 在新 Run 中的锁定基线 `sofa/base/{newRunID}/<targetCanon>`（`base_mode == "work_head"` 取 `WorkHeadSHA`，否则取原 `rec.BaseSHA`），**按 `repo_url` 分组后每仓库仅调用 1 次 `GitAdapter.AnchorBranchesAtCommits`（`075b` 批量多 refspec 推送）**，将数十次串行远端 Git 网络握手压缩为 **1 次（~1s）**，同步记入 `SeededLedgerEntries`；
     - 调用 `Backend.StartRun` 启动 `newRunID`，返回 **`201 Created`**：
       ```json
       {
         "run_id": "run-...",
         "parent_run_id": "run-source",
         "diverged_from_node": "worker.impl",
         "base_mode": "base",
         "namespace": "default",
         "status": "RUNNING"
       }
       ```

### 3.2 CLI 命令规范（`internal/cli/diverge_cmd.go`）

- 用法：`sofa diverge <run_id> <node_addr> [flags]`
- 参数：
  - `--print-hcl`：调用 `GET /api/v1/runs/{run_id}/nodes/{node_id}/hcl` 将节点 HCL 原样输出至 `stdout` 后直接退出（`exit 0`），便于重定向保存为 `.hcl` 文件编辑；
  - `--hcl string`：针对 `<node_addr>` 的内联 HCL Override（支持裸属性如 `--hcl 'model = "claude-opus-4-6"'` 或含 `self.*` 表达式）；
  - `-f, --override-file string`：读取本地 `.hcl` Override 文件内容填入 `override_file`；
  - `--replace`：将 `override_mode` 设为 `"replace"`（默认为 `"merge"`）；
  - `--from-head`：将 `base_mode` 设为 `"work_head"`（默认为 `"base"`）；
  - `-n, --namespace string`、`-e, --env stringArray`、`--secret-env stringArray`：与 `sofa apply` 保持一致。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestDivergeEndpoint_ClonesUpstreamAppliesHCLOverrideAndSurvivesSourceDelete`（`diverge_test.go`）**：
   - 在 `run-1` 中跑完 `worker.plan`（产出 `result` 与制品 `plan.md`），令 `worker.impl` 在写入部分提交 `shaWork1` 后失败；
   - 调用 `GET /api/v1/runs/run-1/nodes/worker.impl/hcl` 断言返回合法 HCL、`has_work_head: true`、`work_head_sha: shaWork1` 且不含任何密钥明文；
   - 调用 `POST /api/v1/runs/run-1/nodes/worker.impl/diverge` 传 `base_mode: "work_head"` 与 `inline_hcl: 'model = "claude-opus-4-6"\nprompt = "${self.prompt}\nFix test"'`；
   - 断言返回 `201` 新 `run-2`；立即调用 `DELETE /api/v1/runs/run-1` 销毁原 Run；断言 `run-2` 中 `worker.plan` 仍可读取完整日志与预览制品，`worker.impl` 以 `BaseSHA == shaWork1`、`Model == "claude-opus-4-6"` 及拼接后的 `Prompt` 成功派发完结！
2. **`TestDivergeEndpoint_GuardsUnfinishedUpstreamInvalidHCLAndHostSandbox`（`diverge_test.go`）**：
   - 上游未 `SUCCEEDED` 时返回 `409 Conflict`；
   - 对已复用的上游节点 `worker.plan` 传 override 或修改 `terminate_tool_id` 时返回 `422` 附带非空 `diagnostics` 行列号；
   - 未开启 `--allow-host-sandbox` 时尝试通过 HCL Override 将 `sandbox` 切到 `host` 沙箱被拦截拒绝；原 `run-1` 的一次性 `ScopeRun` Secret 不会泄漏到 `run-2`。
3. **`TestCLIDiverge_PrintHCLAndInlineOverride`（`cli_diverge_test.go`）**：
   - 验证 `sofa diverge run-1 worker.impl --print-hcl` 纯净输出 HCL 源码；
   - 验证 `sofa diverge run-1 worker.impl --from-head --hcl 'model = "gpt-5"'` 发送正确的请求载荷并打印新 `run_id`。
