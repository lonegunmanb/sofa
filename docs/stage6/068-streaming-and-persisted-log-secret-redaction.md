# 分片 068：实时滚动日志、落盘 JSONL 与失败回报的已知 Secret 自动脱敏

## 1. 目标与边界

1. 扩展 `ConfigActor.ResolveForNode`：在返回 `Values` 的同时返回排序去重后的 `SecretKeys []string`（凡在 `Run`、`Namespace` 或 `Global` 任一作用域中标记为 `IsSecret == true` 的已解析键，即使被 `RunOverrides` 覆盖其值，仍归入 `SecretKeys`）。
2. 新建零外部依赖的纯计算包 `internal/redact`：按“**最长匹配优先**”构建不可变多模式脱敏器 `Redactor`，统一将已知敏感明文及常见衍生编码串替换为 `[redacted]`，自动过滤空串与极短噪声值（长度 `< 4` 字节）。
3. 在 `StartNodeRequest`、`RunMergeCandidateRequest`（以及 Stage 5 引入的 `ExecuteActionRequest`）中携带 `SecretKeys []string`，并在 `WorkerDaemon` 的 `nodeLogPipeline.Emit`（发往 `sofa-events` PubSub **之前**与写入本地 `.jsonl` / 上传 `BlobStore` **之前**）、门禁报错事件及节点/合并/动作失败回报（`FailureReason` / `ErrMessage` / `Details`）出口统一执行脱敏。

**前置依赖**：Stage 5（`055`；可独立于 `056`–`067` 演进）。

---

## 2. 涉及包与文件清单

- `internal/redact/{redactor.go,redactor_test.go}`（新增）
- `internal/actor/config/{types.go,actor.go,actor_test.go}`
- `internal/actor/node/{actor.go,node_test.go}`
- `internal/actor/merge/{actor.go,merge_test.go}`（及 `internal/actor/run/` 中 `action` 派发处）
- `internal/worker/daemon/{daemon.go,daemon_test.go}`

---

## 3. 实现细则与防坑约束

1. **`internal/redact.Redactor` 编码覆盖与防误伤规则**：
   - 输入收集范围（全部汇总去重后喂入 `redact.New`）：
     1. `ResolvedEnv[k]`（所有 `k ∈ SecretKeys`）；
     2. Git 凭据：若 `Auth.TokenRef` / `Auth.SSHKeyRef` 非空，即使该键在 `ConfigActor` 中被误配为普通 `Env`，仍强制纳入 `ResolvedEnv[*Auth.TokenRef]` 与 `ResolvedEnv[*Auth.SSHKeyRef]`；
     3. 模型供应商凭据：`ModelProviders` 中的内联 `APIKey` / `BearerToken` 以及 `ResolvedEnv[*APIKeyRef]` / `ResolvedEnv[*BearerTokenRef]`。
   - 自动衍生编码模式：
     - 对每个有效单行 Token/密钥，额外注册 Git HTTP Basic Base64 编码串（与 `internal/git/cli.go` 一致的 `base64("x-access-token:" + secret)`，以及常见 `base64("oauth2:" + secret)`、`base64(":" + secret)`、`base64(secret + ":")`）与 URL 编码形式（当 `url.QueryEscape(secret) != secret` 时）；
     - 对多行 PEM/SSH 私钥（如 `-----BEGIN ...`），同时注册整段原文、`\r\n` 归一化文本、`\n` 转义为字面量 `\n` 的单行 JSON 形式，以及剥离首尾 `-----BEGIN/END-----` 头尾行后的每一行非空 Base64 正文行（防止分行打印泄露私钥体）。
   - **噪声过滤与最长匹配优先**：
     - 忽略 `strings.TrimSpace(s) == ""` 或 `len(s) < 4` 的短串（防止将 `"1"`、`"dev"`、`"yes"` 等正常字符误刷成 `[redacted]`）；
     - 所有待替换模式按字节长度**严格降序**排列（同长度按字典序稳定排序）后构造 `strings.NewReplacer`，确保当前缀密钥 `sk-abc` 与完整密钥 `sk-abcdef1234` 同时存在时，完整密钥被整体替换为单个 `[redacted]` 而不会残留明文后缀 `def1234`。
   - **流式 Delta 边界说明**：Harness 事件中的 `assistant_message_delta` / `tool_shell_output` 逐事件调用 `Redactor.Scrub(s)`；同时在 `EventAssistantMessage`、`EventToolExecutionComplete`、`EventGatekeeperFailure` 等聚合事件及落盘前再次经过同一 `Redactor.Scrub`，确保即使单字符 Delta 极少跨分片，完整消息与工具/门禁输出也无残留。
2. **`WorkerDaemon` 全出口兜底**：
   - `nodeLogPipeline.Emit`：在调用 `PubSub.PublishEvent` 与 `json.Marshal(logEv)` 写 `.jsonl` **之前**，对 `logEv.Text` 与 `logEv.Error` 执行 `redactor.Scrub`；
   - `runNodeTask` / `runMergeTask`（及 `ExecuteAction`）：在上报 `NodeOutcomeReport`、`MergeOutcomeReport` 之前，对 `Outcome.FailureReason`、`Result.Details` 及 `ErrMessage` 统一执行 `redactor.Scrub`。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/redact/redactor_test.go`**：
  - 最长匹配优先（重叠前缀密钥不泄露后缀）、短串 `< 4` 过滤、空输入零开销直通；
  - Git `x-access-token:<token>` Base64 串、URL 编码串、多行 OpenSSH 私钥（整段打印、单行打印、JSON 转义 `\n` 打印）全部被替换为 `[redacted]`。
- **`internal/actor/config/actor_test.go`**：
  - `ResolveForNode` 准确返回 `SecretKeys`（普通 `Env` 不入列；Global/Namespace `Secret` 即使被 `RunOverrides` 覆盖同名键仍入列 `SecretKeys`）。
- **`internal/worker/daemon/daemon_test.go`**：
  - 模拟沙盒 `tool_shell_output`、门禁失败输出及合并失败报错中打印 `SECRET_API_KEY` 明文与 Git Basic Base64 凭据，断言 `sofa-events` PubSub 收到的 `LogEvent`、`BlobStore` 落盘的 `e1.jsonl` 内容以及回报给 Actor 的 `FailureReason` / `ErrMessage` 中均仅出现 `[redacted]`，零明文残留。
