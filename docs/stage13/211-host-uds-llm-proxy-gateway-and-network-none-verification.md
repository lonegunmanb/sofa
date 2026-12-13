# 分片 211：宿主机 UDS 模型出口网关（`nib/llmproxy`）与 `--network=none` 容器验证

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 F（异构插件 `ProcessExecutor`、Outbox/决策、纯资源调度与 UDS 网关）
> **前置依赖**：`208`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  新建宿主机 UDS 模型出口网关 `nib/llmproxy`，在保持 Agent 沙箱容器 `--network=none` 物理断网且零真实 API Key 的前提下，为容器内 Harness 提供受控模型调用通道：
  1. **宿主机 UDS 代理监听与挂载（`/.nib/llm-proxy.sock`）**：
     - `nib/llmproxy` 为每次任务 `Attempt` 在宿主机创建专用 Unix Domain Socket，并按最小权限挂载至沙箱容器的 `/.nib/llm-proxy.sock`；
     - 为该次 `Attempt` 签发高熵一次性**虚拟令牌（ephemeral bearer token）**，任务结束或 `Attempt` 切换时立即撤销失效；
  2. **零真实 API Key 与白名单出口**：
     - 容器内仅收到虚拟令牌与 UDS 入口配置，容器进程内存与环境变量中**零真实模型 API Key**；
     - 宿主机代理在内存中校验虚拟令牌后，经 `208` 的 `SecretResolver`（限定 `Scope = "llm_proxy"`）获取真实上游凭据，仅转发至允许的模型服务商白名单出口（拒绝非白名单域名、内网元数据地址及重定向窃密 `follow_redirects=False`）；
  3. **真实 `--network=none` 容器沙箱 Harness 适配验证**：
     - 将 `nib/llmproxy` 接入 `Runtime.LLMProxy()` 与 `nib/sandbox/runtime`；
     - 编写容器集成测试验证：① `--network=none` 容器内直接访问外网（任意公网 IP/域名）100% 失败；② 容器内经 `/.nib/llm-proxy.sock` + 虚拟令牌调用模型网关 100% 成功（使用本地受控桩上游）；③ 容器环境与日志中零真实 API Key 明文；④ `Attempt` 结束后旧虚拟令牌 100% 失效被拒。
- **严禁触碰的禁区**：
  - 严禁向容器环境变量、文件系统或 Harness 配置文件写入真实上游模型 API Key；
  - 严禁放开通用 HTTP 隧道代理（必须严格限定模型 API 白名单出口，且禁止自动跟随外部 3xx 重定向）；
  - 严禁在 `nib/llmproxy` 引入 `sofa/internal` 或 HCL/`cty` 依赖。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/llmproxy/*.go` | 宿主机 UDS 监听、单次 `Attempt` 虚拟令牌签发与撤销、白名单上游转发、禁止 3xx 重定向与真实凭据内存注入 |
| Modify | `nib/sandbox/runtime/*.go`、`nib/worker/*.go` | 挂载 `/.nib/llm-proxy.sock` 至 `--network=none` 沙箱，对接 `Runtime.LLMProxy()` |
| Modify | `nib/harness/runtime/*.go`（及受影响的插件启动配置） | 支持通过 UDS 入口与虚拟令牌驱动模型请求 |
| Create | `nib/llmproxy/*_test.go` | 单元与 `--network=none` 容器集成测试（外网断连、UDS 转发成功、令牌失效与零明文泄露断言） |

---

## 3. 核心契约与验收标准

1. `--network=none` 容器内直连外网 100% 失败；经 `/.nib/llm-proxy.sock` 调用模型网关 100% 成功。
2. 容器环境变量、挂载卷与流式输出中 0 处真实上游 API Key 明文；`Attempt` 结束后旧虚拟令牌返回 `401`。
3. 非白名单上游请求或 3xx 重定向响应 100% 被网关拦截拒绝。
4. 门禁验收：`go test ./nib/llmproxy/...`、`go run ./cmd/nibboundary ./nib/...` 与 `go run scripts/check-go-quality.go` 全绿。
