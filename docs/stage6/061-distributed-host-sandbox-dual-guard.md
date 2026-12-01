# 分片 061：分布式 `runtime = "host"` 双端 `--allow-host-sandbox` 显式安全门禁

## 1. 目标与边界

1. 升级原 Stage 4（`038`）单机专属宿主沙盒限制，为 `sofa server` 与 `sofa worker` 同时新增布尔启动参数 `--allow-host-sandbox`（默认 `false`；`sofa server --dev` 模式下自动设为 `true`）。
2. 打通三道纵深防御门禁：
   - **API 入口门禁（`internal/server/handlers.go`）**：当 `!AllowHostSandbox` 时，`POST /api/v1/runs` 遇到包含 `runtime = "host"` 的 `.sofaplan` 立即返回 HTTP `422`（提示开启 `--allow-host-sandbox` 或使用 `--dev`）；开启时放行；
   - **注册表调度门禁（`internal/actor/registry`）**：`RegisterProcessReq` 与 `ProcessRecord` 新增 `AllowHostSandbox bool`，`ClaimSlotReq` 新增 `RequireHostSandbox bool`——当请求需要 `host` 沙盒时，仅匹配 `AllowHostSandbox == true` 的在线算力机；
   - **算力端执行门禁（`internal/worker/daemon`）**：`WorkerDaemon` 将原 `!DevMode` 拦截升级为 `!(DevMode || AllowHostSandbox)` 二次复核，覆盖 `start_node`、`run_merge_candidate` 及 Stage 5 的 `execute_action` / `poll_trap`。

**前置依赖**：`060`。

---

## 2. 涉及包与文件清单

- `internal/cli/{server_cmd.go,worker_cmd.go,server_cmd_test.go}`
- `internal/server/{server.go,handlers.go,server_test.go}`
- `internal/actor/registry/{types.go,actor.go,registry_test.go}`
- `internal/actor/node/actor.go`、`internal/actor/merge/actor.go`（在 `ClaimSlotReq` 中填充 `RequireHostSandbox`）
- `internal/worker/daemon/{daemon.go,daemon_test.go}`
- `docs/{hcl-contract.md,architecture-contract.md}`

---

## 3. 实现细则与防坑约束

1. **CLI 与服务端门禁语义**：
   - `sofa server --allow-host-sandbox`（或环境变量 `SOFA_ALLOW_HOST_SANDBOX=true`）：控制分布式 `server.Options.AllowHostSandbox`；当 `--dev` 为 `true` 时无论是否显式传 `--allow-host-sandbox`，有效值恒为 `true`（保持 `sofa server --dev` 100% 向后兼容）；
   - 当分布式服务端未开启 `--allow-host-sandbox` 时，`POST /api/v1/runs` 拒绝消息明确为：`sandbox runtime "host" requires "sofa server --dev" or "--allow-host-sandbox"`。
2. **异构集群精准派发（防容器节点误接 `host` 任务）**：
   - 在同一分布式集群中允许混合部署普通 Linux 容器算力机（`AllowHostSandbox = false`）与专用受信任宿主机（如开启 `sofa worker --allow-host-sandbox` 的 macOS Apple Silicon 算力机）；
   - 当 `NodeActor`、`MergeActor` 或 `Action`/`Trap` 请求绑定 `sandbox.runtime == "host"` 的槽位时，置 `ClaimSlotReq.RequireHostSandbox = true`，且对 `host` 任务按目标算力机自身 `GOOS/GOARCH`（而非 Linux 容器平台）匹配架构，确保容器专属节点绝不会被误派 `host` 任务。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/server/server_test.go`**：分布式 `Server` 默认拒绝含 `runtime = "host"` 的计划（`422`），开启 `AllowHostSandbox: true` 后正常返回 `201 Created`。
- **`internal/actor/registry/registry_test.go`**：注册 1 台 `AllowHostSandbox: false` 与 1 台 `AllowHostSandbox: true` 的算力机，`RequireHostSandbox: true` 的请求 100% 仅分配至后者；若全集群无开启该标记的机器则 `Granted: false` 排队等待。
- **`internal/worker/daemon/daemon_test.go`**：`DevMode: false, AllowHostSandbox: false` 拒绝 `host` 任务；`DevMode: false, AllowHostSandbox: true` 正常放行执行。
