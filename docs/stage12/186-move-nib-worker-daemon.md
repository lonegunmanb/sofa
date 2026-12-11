# 分片 186：`nib/worker/daemon` 下沉

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`183`、`185`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 将已在 `185` 完成解耦的 `internal/worker/daemon` 完整迁入 `nib/worker/daemon`（包含心跳与动态污点保留、`selfFenceAndRotate`、零凭据 `PresignedHTTPBlobStore` 按任务装配、`SidecarManager` 与 `sidecar_{ask,get,reset}` Dapr RPC、`start_node`/`pause_node`/`abort_node`/`execute_action`/`poll_trap` 通用 RPC 服务端与客户端）；
  2. 在原 `internal/worker/daemon` 保留过渡 type alias 与转发；
  3. 确认 `nib/worker/daemon` 可被外部模块（如 `r42`）直接实例化并传入自定义 `executor.NodeExecutor`。
- **严禁触碰的禁区**：
  - 严禁修改任何心跳退避、租约续期、Sidecar 并发锁（`opMu`）或零凭据 Blob 校验语义；
  - 严禁触碰 `NodeActor` / `RunActor` 内部实现（留给 Phase 4）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/worker/daemon/*.go` | 迁移 `daemon` 全部实现、客户端封装与单测（全部 import 指向 `nib/*`） |
| Modify | `internal/worker/daemon/` | 替换为指向 `nib/worker/daemon` 的过渡 type alias 与转发 |

---

## 3. 核心契约与验收标准

1. `nib/worker/daemon` 通过 `nibboundary ./nib/...` 零告警，所有单测（含 `SidecarManager`、零凭据 Blob、动态污点与 `selfFenceAndRotate`）全绿。
2. `sofa server --dev` 与分布式 `sofa worker` 相关集成测试零回归。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
