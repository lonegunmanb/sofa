# 分片 208：`SecretRefs` 内存解析与 8 KiB 跨分片滑动窗口脱敏集成

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 F（异构插件 `ProcessExecutor`、Outbox/决策、纯资源调度与 UDS 网关）
> **前置依赖**：`206`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  严格落实设计文档 3.1 节 **`SecretRefs` 六条安全原则**（直接复用现有宿主密钥设施，不引入新 KMS）：
  1. `TaskSpec` 仅保存逻辑引用 `SecretRef{Name, Source, Scope}`，严禁保存任何原始密钥明文（入口校验拒绝可疑内联明文字段）；
  2. 仅由 `nib/worker` 受信宿主组件按需在**内存**中从宿主密钥源解析真实密钥值；
  3. **零明文落盘/零外泄**：原始密钥严禁进入 Actor State、事件（`EventSink`/Outbox）、日志、检查点元数据及任何通用 HTTP/WS API 响应；
  4. **零容器环境注入**：Agent 沙箱环境严禁获得仓库写凭据或原始模型密钥（仅在受信宿主组件如 `llm_proxy`、`git_cred_helper` 或 `redact_only` 范围内消费）；
  5. **最小权限与越界拒绝**：密钥解析严格校验任务 `OwnerRef`（`Namespace`/`Kind`/`ID`）与 `SecretRef.Scope`（如 `"llm_proxy"`、`"git_cred_helper"`、`"redact_only"`）授权策略，越界或未授权引用直接拒绝并返回结构化错误；
  6. **8 KiB 跨分片滑动窗口脱敏集成**：将本次任务内存中解析出的全部敏感值自动注册到任务级 `nib/redact` 脱敏器（8 KiB 滑动窗口 `ScrubStreamChunk`），确保即使敏感字符串被日志/工具输出跨两个分片截断也能被 100% 完整抹除。
- **严禁触碰的禁区**：
  - 严禁引入新的外部 KMS 服务（必须直接复用现有宿主密钥设施）；
  - 严禁将解析后的密钥写入磁盘临时文件、容器环境变量或 `AssignedTask` 持久化状态；
  - 严禁在 `nib/` 引入 `sofa/internal` 或 HCL/`cty` 依赖。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/worker/secrets/resolver.go` | `SecretResolver` 接口、基于 `OwnerRef` + `Scope` 的权限校验策略与宿主内存解析实现 |
| Modify | `nib/worker/*.go`、`nib/worker/executor/*.go` | 任务启动时内存解析 `SecretRefs`、自动注入任务级 `nib/redact` 8 KiB 滑动窗口脱敏器、任务结束清零引用 |
| Modify | `nib/server/*.go` | 校验 `TaskSpec.SecretRefs` 结构合法性，确保 API 响应绝不回显原始密钥值 |
| Create | `nib/worker/secrets/resolver_test.go` | 覆盖跨 8 KiB 分片边界密钥泄露拦截、`OwnerRef`/`Scope` 越界拒绝、容器环境与事件零泄露测试 |

---

## 3. 核心契约与验收标准

1. 构造恰好跨越 8 KiB 缓冲边界的敏感密钥日志输出流，断言经 `nib/redact` 处理后 100% 替换为 `[REDACTED]`，零明文残留。
2. 越界 `OwnerRef` 或非法 `Scope` 请求解析 `SecretRef` 时 100% 被拒绝。
3. 断言 Actor State、EventSink 输出、通用 REST/WS 响应与沙箱环境变量中均不含原始密钥明文。
4. 门禁验收：`go test ./nib/worker/... ./nib/redact/...`、`go run ./cmd/nibboundary ./nib/...` 与 `go run scripts/check-go-quality.go` 全绿。
