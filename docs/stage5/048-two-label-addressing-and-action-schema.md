# 分片 048：双标签三段式地址打通、`action "<type>" "<name>"` HCL 契约与 `after = [...]` 静态校验

## 1. 目标与边界

1. 升级 `sofa` 计划模型与 Apply 上下文工具函数以原生支持 `golden` 双标签块（`AddressLength() == 3`，规范地址 `<kind>.<type>.<name>`，以及带 `for_each` 索引的 `<kind>.<type>.<name>[<key>]`），为 `action` 与后续 Stage 8 `trap` 铺平底层寻址。
2. 新建 `internal/action/spec`，实现可扩展动作类型注册表与 `action "<type>" "<name>"` 块解码（外层 `timeout`、`retry {}`、`env_refs`、`tool`、`sandbox`；内层 `config {}`；Plan 期注入类型化未知 `caller` 符号；`action "tool"` 接入 `0 / 1 / >=2` `sandbox` 默认推导与工具输入/输出静态类型校验）。
3. 在 `worker`（`schema.go` 与 `047` `object_decode.go`）和 `merge`（`internal/merge/spec/schema.go`）上新增可选 `after` 列表属性，完成引用合法性与同链前序依赖顺序的 Plan 期校验，并支持 `.sofaplan` 无损序列化往返。

**前置依赖**：Stage 6（`045`–`047`）。

---

## 2. 涉及包与文件清单

- `internal/action/spec/{registry.go,schema.go,builtins.go,tool_action.go,schema_test.go}`（新增）
- `internal/plan/{model.go,codec.go,display.go,plan_test.go}`
- `internal/planner/{config.go,defaults.go,export.go,action_test.go}`
- `internal/applyeval/{context.go,eval.go,eval_test.go}`
- `internal/actor/config/{plan_refs.go,config_test.go}`
- `internal/actor/run/run_actor.go`（`collectExprBlockRefs` 支持三段式地址提取）
- `internal/worker/spec/{schema.go,object_decode.go,worker_test.go}`
- `internal/merge/spec/{schema.go,schema_test.go}`
- `docs/hcl-contract.md`

---

## 3. 实现细则与防坑约束

1. **三段式地址全链路支持（必改点）**：
   - `internal/plan/model.go`：`validNodeKinds` 新增 `"action"`；
   - `internal/applyeval/context.go`：重构 `parseNodeAddress` 与 `insertBlockValue`——当节点地址为三段式 `action.<type>.<name>`（或 `action.<type>.<name>[<key>]`）时，在 `vars["action"]` 下构建双层嵌套 `cty.ObjectVal`（`vars["action"][<type>][<name>]`），与 `golden` `Values()` 的双标签求值树保持 100% 同构；
   - `internal/actor/run/run_actor.go`（`collectExprBlockRefs`）与 `internal/actor/config/plan_refs.go`：识别 `root == "action"`（及预留 `"trap"`）时拼接三段式 `root + "." + attr1 + "." + attr2`；同时确保 `sofa server` Preflight 对 `runtime == "host"` 的扫描覆盖 `action "tool"` 绑定的 `sandbox`。
2. **`action "<type>" "<name>"` 块注册与 `caller` 静态校验（`internal/action/spec`）**：
   - 为每个已注册动作类型（本阶段注册 `"tool"`、`"git_push"`、`"github_pr"`）向 `golden.RegisterBlock` 注册 `BlockType() = "action"`、`Type() = "<type>"`、`AddressLength() = 3` 的块实例；未知 `<type>` 由 `golden` 自动报 `unregistered action: <type>`；
   - 外层允许属性：通用 `timeout`、`env_refs`（值必须通过环境变量名格式校验）与 `golden.MetaAttributeNames`；仅当 `<type> == "tool"` 时额外允许必填 `tool`（必须匹配模块已注册 `go_tool` / `external_tool` ID）与可选 `sandbox`（在 `applyModuleDefaults` 中与 `worker` 一样走 `ResolveDefaultSandbox` `0 / 1 / >=2` 自动注入）；外层嵌套块仅允许至多 1 个 `retry {}`、至多 1 个 `config {}` 及 `precondition`（严禁声明 `enabled` 字段）；
   - Plan 期在求值 `config {}` 时，向子 `hcl.EvalContext` 注入未知占位对象 `caller`（含 `kind`, `name`, `url`, `work_branch`, `commit_sha`, `result` 及动态 `artifact` 映射），使 `caller.name`、`from = caller`、`body = caller.artifact.summary` 在离线 `sofa plan` 期完成严格类型检查，并将 `config {}` 原始表达式保留供运行期按真实 `caller` 单步求值；
   - 各类型公开 `Value()` 输出契约：
     - `action.git_push.<name>`：`{ address, kind = "action", type = "git_push", name, url, ref, commit_sha }`；
     - `action.github_pr.<name>`：`{ address, kind = "action", type = "github_pr", name, pr_number = number, pr_url = string, head_branch = string, base_branch = string, head_sha = string }`；
     - `action.tool.<name>`：`{ address, kind = "action", type = "tool", name, result = <tool.OutputType> }`。
3. **`after = [...]` 列表校验规则**：
   - `worker`（顶层块与 `dynamic_worker` 对象元素）及 `merge` 接受可选 `after`（列表/元组，省略或 `[]` 表示无后置步骤）；
   - 当 `after` 元素在 Plan 期已知时，每个元素必须是 `kind == "action"`（Stage 8 扩 `"trap"`）的块对象；
   - **同链前序依赖校验**：若 `after[i]` 的配置表达式引用了某个 `action.<t>.<n>` 的输出属性，则 `action.<t>.<n>` **必须出现在同一 `after` 列表的 `0 .. i-1` 位置**；若引用了未出现在前序位置的 `action`（或在非 `after` 的普通节点中直接读取某个 `action` 的运行期输出），在 Plan 期立即报错指明缺失的前序动作。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/action/spec/schema_test.go` & `internal/planner/action_test.go`**：
  - `action "github_pr"`、`action "git_push"`、`action "tool"`（含 `caller.*` 引用）通过 `sofa plan` 且 `.sofaplan` 往返无损；
  - `action "tool"` 在 0 / 1 / 2 个 `sandbox` 模块中严格遵循自动绑定与歧义报错规则；`config {}` 参数类型与 `go_tool` `Input` 不匹配时 Plan 期直接报错；
  - 未知 `action` 类型、声明 `enabled`、在 `after` 中倒序引用后续 `action` 输出或在普通 `worker.prompt` 中直接读未执行 `action` 输出均精确报错。
- **`internal/applyeval/eval_test.go`**：
  - 验证 `vars["action"]["github_pr"]["upsert_pr"]` 三段式寻址在 `BuildEvalContext`（含 `for_each` 索引变体）中准确求值。
