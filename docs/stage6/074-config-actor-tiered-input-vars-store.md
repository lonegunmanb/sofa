# 分片 074：`ConfigActor` 独立三级 `Input Variables` 存储桶与只写遮盖保护

## 1. 目标与边界

1. 在 `internal/actor/config` 中为 HCL `Input Variables` 新增独立持久化状态键 `vars_store_v1`（与现有容器环境变量/密钥存储 `config_store_v1` 物理隔离，同名键互不覆盖、互不报错）。
2. 完整支持 `Global`、`Namespace`、`Run` 三级作用域的增删改查与合并求值：
   - `UpsertVars`：批量原子写入带 JSON 值（`json.RawMessage`，支持字符串、数值、布尔、数组、对象）及 `Sensitive` 标记的输入变量；
   - `DeleteVar`：按作用域删除单个输入变量；
   - `ListVars`：按作用域列出输入变量——普通变量返回原始 JSON `Value`，**`Sensitive == true` 的变量严格只返回元数据（零明文、零前缀、零长度字段）**；
   - `ResolveVarsForPlan`：供服务端 `fork` / 编译内部调用，按 `Global -> Namespace -> Run` 顺序合并出完整键值映射 `Values map[string]json.RawMessage` 以及去重排序后的 `SensitiveNames []string`。
3. 联动清理：调用既有 `ConfigActor.DeleteRunScope` 销毁某个 `RunID` 的临时作用域时，**同步删除 `vars_store_v1.Runs[runID]`**，防止状态泄漏。

**前置依赖**：Stage 5（`055`；可与 `072`、`073` 并行开发）。

---

## 2. 涉及包与文件清单（严格限定 4 个文件）

- `internal/actor/config/vars_types.go`（新增）
- `internal/actor/config/vars_actor.go`（新增）
- `internal/actor/config/actor.go`（仅在 `DeleteRunScope` 追加清理 `vars_store_v1` 及在客户端桩 `client.go` 暴露新 Actor 方法）
- `internal/actor/config/vars_actor_test.go`（新增）

*(注：若 `internal/actor/config/client.go` 定义了 Dapr Actor Client Stub，同步在 `client.go` 挂载对应方法签名，不改动其他包。)*

---

## 3. 保姆级实现细则与防坑约束

### 3.1 数据结构与 RPC 请求/响应契约（`internal/actor/config/vars_types.go`）

```go
package config

import (
    "encoding/json"
    "time"
)

const varsStateKey = "vars_store_v1"

// VarInput describes one Input Variable upsert item.
type VarInput struct {
    Name      string          `json:"name"`
    Value     json.RawMessage `json:"value"`      // Must be valid JSON (e.g. `"main"`, `6`, `true`, `["a","b"]`)
    Sensitive bool            `json:"sensitive"`
}

// VarEntryView is returned by ListVars. When Sensitive is true, Value MUST ALWAYS be nil/omitted!
type VarEntryView struct {
    Name      string          `json:"name"`
    Value     json.RawMessage `json:"value,omitempty"` // Strictly nil when Sensitive == true
    Sensitive bool            `json:"sensitive"`
    IsSet     bool            `json:"is_set"`          // Always true for stored entries
    Scope     Scope           `json:"scope"`
    Namespace string          `json:"namespace,omitempty"`
    RunID     string          `json:"run_id,omitempty"`
    UpdatedAt time.Time       `json:"updated_at"`
}

type UpsertVarsReq struct {
    Scope     Scope      `json:"scope"`
    Namespace string     `json:"namespace,omitempty"`
    RunID     string     `json:"run_id,omitempty"`
    Entries   []VarInput `json:"entries"`
}

type UpsertVarsResp struct {
    Updated []string `json:"updated,omitempty"`
}

type DeleteVarReq struct {
    Scope     Scope  `json:"scope"`
    Namespace string `json:"namespace,omitempty"`
    RunID     string `json:"run_id,omitempty"`
    Name      string `json:"name"`
}

type DeleteVarResp struct {
    Deleted bool `json:"deleted"`
}

type ListVarsReq struct {
    Scope     Scope  `json:"scope"`
    Namespace string `json:"namespace,omitempty"`
    RunID     string `json:"run_id,omitempty"`
}

type ListVarsResp struct {
    Scope     Scope          `json:"scope"`
    Namespace string         `json:"namespace,omitempty"`
    RunID     string         `json:"run_id,omitempty"`
    Vars      []VarEntryView `json:"vars"`
}

// ResolveVarsForPlanReq merges Global -> Namespace -> Run for internal server-side plan compilation.
type ResolveVarsForPlanReq struct {
    Namespace string `json:"namespace,omitempty"`
    RunID     string `json:"run_id,omitempty"` // Optional: include Run-scoped saved vars when non-empty
}

type ResolveVarsForPlanResp struct {
    Values         map[string]json.RawMessage `json:"values"`
    SensitiveNames []string                   `json:"sensitive_names,omitempty"`
    SourceScopes   map[string]Scope           `json:"source_scopes,omitempty"`
}
```

### 3.2 校验、存储与合并防坑细则（`internal/actor/config/vars_actor.go`）

1. **变量名与 JSON 合法性校验**：
   - 变量名直接复用 `ValidateKeyName(entry.Name)`（匹配 `^[A-Za-z_][A-Za-z0-9_]*$`，与 HCL 标识符规则一致）；
   - 对 `entry.Value`：去除首尾空白后长度必须 `> 0` 且 `json.Valid(trimmed)` 为 `true`，否则返回 `ErrInvalidVarValue`（定义 `var ErrInvalidVarValue = errors.New("config: invalid input variable JSON value")`）；保存前对 `json.RawMessage` 做紧凑归一化（`bytes.TrimSpace` 并深拷贝切片，防止复用底层数组）。
2. **同作用域敏感度防降级保护**：
   - 与 `UpsertEntries` 一致：若同一作用域已存在同名变量且 `existing.Sensitive == true` 而新请求 `entry.Sensitive == false`，拒绝直接降级为明文并返回 `ErrKindConflict`（提示需先 `DeleteVar` 再重建，防止误操作把已存敏感项暴露；允许从 `Sensitive: false` 升级为 `Sensitive: true` 或同敏感度覆盖更新）。
3. **只写遮盖硬红线（`ListVars`）**：
   - 遍历目标作用域桶时，按 `Name` 字典序稳定输出 `[]VarEntryView`；
   - 若 `stored.Sensitive == true`，构造的 `VarEntryView` 中 **`Value` 必须为 `nil`**（绝不能填 `json.RawMessage("\"<sensitive>\"")` 或掩码星号，前端依据 `Sensitive: true && IsSet: true` 渲染固定锁定态）。
4. **跨层级敏感度传染（`ResolveVarsForPlan`）**：
   - 按 `Global -> Namespace(NormalizeNamespace(req.Namespace)) -> Run(strings.TrimSpace(req.RunID))` 依次覆盖 `Values[name]` 与 `SourceScopes[name]`；
   - **关键防坑（与 `068` 对齐）**：只要某个变量名 `k` 在 `Global`、`Namespace` 或 `Run` **任意一层**被标记为 `Sensitive == true`，即使上层用非敏感标记覆盖了它的值，`k` **仍必须留在 `SensitiveNames` 列表中**（按字典序去重排序）。
5. **`DeleteRunScope` 联动清理**：
   - 在 `actor.go` 的 `DeleteRunScope` 持锁临界区内，同时加载 `vars_store_v1`，若 `varsStore.Runs[runID]` 存在则一并删除并写回状态并将删除条目数累加到 `DeletedCount`。

---

## 4. 必测 TDD Red → Green 用例清单（`internal/actor/config/vars_actor_test.go`）

1. **`TestVarsStoreIsolatedFromEnvSecretStore`**：
   - 在 `global` 作用域同时向 `UpsertEntries` 写入 `Env("repo_url", "env-val")`、向 `UpsertVars` 写入 `Var("repo_url", `"hcl-val"`, false)`；
   - 断言 `ListMetadata` 与 `ListVars` 各自独立返回对应值，互不覆盖、不报 `ErrKindConflict`。
2. **`TestListVarsNeverReturnsSensitivePlaintextOrLength`**：
   - 写入敏感变量 `work_api_key`（值为 `"sk-live-9876543210abcdef"`）与敏感对象变量 `auth_cfg`（值为 `{"token":"secret-xyz"}`）；
   - 调用 `ListVars` 并对响应做 `json.Marshal`，断言输出 JSON 中 `value` 字段不存在，且不包含 `"sk-live"`、`"secret-xyz"` 或任何长度数值，同时 `sensitive == true && is_set == true`。
3. **`TestVarsSensitivityDowngradeBlockedInSameScope`**：
   - 同一作用域先写 `Sensitive: true`，再尝试 `UpsertVars` 传 `Sensitive: false`，断言返回 `errors.Is(err, ErrKindConflict)`；先 `DeleteVar` 后再写 `Sensitive: false` 则成功。
4. **`TestResolveVarsForPlanPrecedenceAndStickySensitivity`**：
   - `Global` 设 `a="g"`、`secret_k="g-sec"(Sensitive:true)`；`Namespace("dev")` 设 `a="ns"`、`b=42`；`Run("r1")` 设 `b=99`；
   - 断言 `ResolveVarsForPlan` 合并出 `a="ns"`, `b=99`, `secret_k="g-sec"`，`SourceScopes` 准确反映来源层级，`SensitiveNames` 包含 `"secret_k"`；
   - 调用 `DeleteRunScope("r1")` 后再查 `ListVars(ScopeRun, RunID: "r1")`，断言为空。
