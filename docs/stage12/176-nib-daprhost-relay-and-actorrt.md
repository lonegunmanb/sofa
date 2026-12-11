# 分片 176：`nib/daprhost`、`nib/actor/relay` 与模型驱动 Actor 运行时（`actorspec` / `actorrt` / `specgen`）下沉

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`175`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 将 Dapr 宿主机启动与模型驱动 Actor 运行时迁入 `nib/`：
     - `internal/daprhost` → `nib/daprhost`
     - `internal/actor/relay` → `nib/actor/relay`
     - `internal/actorspec` → `nib/actorspec`
     - `internal/actorrt` → `nib/actorrt`
     - `internal/specgen` → `nib/specgen`
  2. 在原 `internal/` 对应包保留真实类型别名与转发函数；
  3. 确保 `cmd/sofa-spec-gen` 与 `internal/actor/gen/{merge,registry,publication}` 零破坏编译且单测全绿。
- **严禁触碰的禁区**：
  - 严禁修改 `actorrt` 状态持久化键结构、`SaveAtomic`、`daprhost` 冷启动修复或 `specgen` 生成代码格式；
  - 严禁修改 `contracts/actors/**`、`verification/tla/**`、`internal/actor/gen/**`；
  - 严禁修改 `web/**`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/daprhost/*.go` | 从 `internal/daprhost` 迁移实现与单测 |
| Create | `nib/actor/relay/*.go` | 从 `internal/actor/relay` 迁移（import 指向 `nib/protocol`） |
| Create | `nib/actorspec/*.go` | 从 `internal/actorspec` 迁移 |
| Create | `nib/actorrt/*.go` | 从 `internal/actorrt` 迁移（import 指向 `nib/actor/relay`、`nib/protocol`） |
| Create | `nib/specgen/*.go` | 从 `internal/specgen` 迁移（保持对 `internal/actorspec` 与 `nib/actorspec` 双路径兼容） |
| Modify | `internal/daprhost/`、`internal/actor/relay/`、`internal/actorspec/`、`internal/actorrt/`、`internal/specgen/` | 保留过渡 type alias 与转发 |

---

## 3. 核心契约与验收标准

1. `nib/specgen` 识别 `actorspec` 标记时同时兼容 `nib/actorspec` 与过渡别名，确保 `go test ./nib/specgen/... ./internal/actor/gen/...` 全绿。
2. `nib/actorrt` 含 `with_tla` tag 编译与常规测试均通过。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿，且 `nibboundary ./nib/...` 零告警。
