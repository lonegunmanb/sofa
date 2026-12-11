# 分片 180：解耦并迁入 `nib/sandbox/runtime`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`179`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 消除 `internal/sandbox/runtime` 当前对 `internal/git` 与 `internal/worker/spec` 的两处耦合（通过消费侧配置字段或回调注入替代直接引用）；
  2. 将多运行时容器引擎（`podman`/`docker`/`nerdctl`/`katacontainer`/`gvisor`/`host`、RSA-4096 mTLS 嵌套 Docker Sidecar、流式执行 `StreamingEngine`、Out-of-Band `ToolIPCDir` 挂载）完整迁入 `nib/sandbox/runtime`；
  3. 原 `internal/sandbox/runtime` 保留过渡 type alias 与转发。
- **严禁触碰的禁区**：
  - 严禁修改任何容器安全不变量（非特权主容器、RSA-4096 mTLS、无 ECDSA P-256、Kata `driver` 路由、GPU `withHostDeviceEnv` 隔离、Sidecar 五步逆序清理）；
  - 严禁修改 `internal/git` 或 `internal/worker/runner` 的业务行为。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/sandbox/runtime/*.go` | 迁入容器/宿主运行时引擎与单测；用纯配置/消费侧接口替换对 `internal/git` 和 `internal/worker/spec` 的引用 |
| Modify | `internal/sandbox/runtime/` | 保留过渡 type alias 与转发（如有 `sofa` 专属辅助函数留在 `internal/sandbox/runtime` 或调用侧） |
| Modify | 直接调用被解耦签名的调用方（如有） | 传入对应参数或适配层 |

---

## 3. 核心契约与验收标准

1. `go list -f '{{.Imports}}' ./nib/sandbox/runtime` 中不出现 `internal/git`、`internal/worker/spec` 或任何 `sofa/internal/...`。
2. 多运行时路由、RSA-4096 Sidecar TLS、流式执行与宿主机引擎全部单测无回归。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿，且 `nibboundary ./nib/...` 零告警。
