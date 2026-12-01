# 分片 093：`sofa im` CLI 子命令族与 Vue 3 `SettingsView.vue` 可视化渠道及零信任绑定面板

## 1. 目标与边界

1. 在 `internal/cli` 新增完整 `sofa im` 命令树（复用 `internal/cli/client.go` 的 `--server` 与 `SOFA_API_TOKEN` 鉴权客户端，全部支持可读对齐表格与 `--json` 机器可读输出）：
   - `sofa im channel add|list|remove|status`：一行命令配置 7 大平台机器人渠道、写入只写密钥并查看各渠道单活租约持有节点（`holder_server_id`）与长连接健康状态；
   - `sofa im bind` 与 `sofa im bind-group`：签发 5 分钟单次个人绑定口令（`--label`、`--role operator|viewer`、`--scope global|namespaces`、`--namespace`）与群聊播报口令，醒目打印可直接粘贴到聊天框的完整指令；
   - `sofa im bindings list|revoke <binding_id>` 与 `sofa im groups list|revoke <route_id>`：审计已绑定人员/项目群并支持秒级踢出离职人员或解绑旧群。
2. 扩展 Vue 3 看板 `web/src/views/SettingsView.vue`（抽离清晰子组件 `web/src/components/IMSettingsPanel.vue`，保持单文件精简）：
   - 新增页内切换标签页 **`Env & Secrets` | `IM Channels & Bindings`**；
   - 顶部展示 **7 大平台渠道管理区**（带实时绿/黄/灰/红状态指示灯、`holder_server_id`、新建/编辑抽屉表单，密钥输入框严格按只写模式交互，留空代表保留原已配密钥不覆盖）；
   - 下方并排展示 **「已绑定操作员列表（Bound Operators）」** 与 **「已绑定播报群列表（Group Routes）」**（支持一键吊销），右上角提供 **「生成 5 分钟个人绑定口令」** 与 **「生成群绑定口令」** 弹窗（含 `05:00` 实时倒计时与一键复制完整 `/bind ...` / `@bot /bind-group ...` 按钮）。
3. 补齐 Go CLI 单测与前端 Vitest 组件测试，并执行 `go run ./scripts/build-webui.go` 同步内嵌静态产物 `internal/webui/dist/`。

**前置依赖**：`092`。

---

## 2. 涉及包与文件清单（严格限定 6 个核心源码文件 + 测试与构建产物）

- `internal/cli/im_cmd.go`（新增）
- `internal/cli/client.go` & `internal/cli/command.go`（追加 IM API 客户端方法并挂载 `newIMCmd`）
- `internal/cli/im_cmd_test.go`（新增）
- `web/src/api/{types.ts,client.ts}`（新增 IM 渠道、绑定口令、人员绑定与群路由类型及请求函数）
- `web/src/components/IMSettingsPanel.vue`（新增）与 `web/src/views/SettingsView.vue`（新增双标签切换）
- `web/src/components/__tests__/IMSettingsPanel.spec.ts`（新增）与 `internal/webui/dist/`

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `sofa im` CLI 交互语法与防泄露细则（`internal/cli/im_cmd.go`）

1. **避免命令行历史残留密钥明文**：
   - `sofa im channel add <channel_id> --platform <feishu|slack|telegram|dingtalk|discord|wecom|msteams>`：
     - 推荐方式一：`--secret-ref bot_token=MY_SAVED_SECRET`（直接引用 `sofa config set --secret` 已存的密钥名）；
     - 推荐方式二：`--secret-env bot_token=TG_TOKEN_ENV` 或 `--secret-stdin bot_token`（从环境变量或标准输入读取密钥值上传至 `secret_values`，**不鼓励在进程参数 `ps aux` 中裸写明文 Token**！）；
     - 同时支持 `--scope global|namespace`、`--namespace`、`--notify-mode dashboard|alerts_only`、`--web-base-url` 与 `--set key=val`（如 `--set app_id=cli_xxx --set region=apac`）。
2. **一行签发绑定口令输出体验**：
   - `sofa im bind --label "张三-飞书" --role operator --scope global` 输出示例：
     ```text
     One-time user bind command (expires in 5m00s at 2026-12-01T10:25:00Z):

       /bind sf_bind_8K3N9P2Q7R4M6W8X9Y2Z4B6C

     Send the line above in a direct message (DM) to your configured sofa bot.
     (Unbound messages without this exact token are silently ignored.)
     ```
   - `sofa im bind-group --label "支付组发布群" --namespace pay-prod` 明确提示需由**已完成全局 `operator` 个人绑定的管理员**在目标群内发送 `@bot /bind-group sf_grp_...`。

### 3.2 Vue 3 `IMSettingsPanel.vue` 表单字段矩阵与只写密钥 UX

1. **按所选 `platform` 动态渲染必填配置与只写密钥框**：
   - `telegram`：密钥 `bot_token`；可选设置 `api_base_url`；
   - `slack`：密钥 `app_token`（`xapp-...`）、`bot_token`（`xoxb-...`）；
   - `discord`：密钥 `bot_token`；
   - `feishu`：设置 `app_id`、`domain`（`feishu` / `lark`）；密钥 `app_secret`；
   - `dingtalk`：设置 `client_id`、`robot_code`、`card_template_id`；密钥 `client_secret`；
   - `wecom`：设置 `bot_id`（`aibotid`）、`corp_id`；密钥 `secret`；
   - `msteams`：设置 `app_id`、`app_tenant_id`、`region`（`amer`/`emea`/`apac`）、`webhook_enabled` 开关；密钥 `client_secret`。
2. **编辑已有渠道时的只写密钥防误清空保护**：
   - 编辑已存在渠道时，所有密钥输入框置空并显示占位提示 `"已配置（引自 <secret_ref>）— 留空保持不变，输入新值即旋转密钥"`；提交 `PUT` 时仅当用户输入了非空新值才附带对应 `secret_values[k]`，绝不把空字符串传给后端覆盖原密钥！
3. **一次性口令弹窗阅后即焚**：
   - 关闭生成绑定令弹窗时立即清空组件内存中的 `issuedCommand` 字符串，再次打开必须重新请求新口令；倒计时归零后自动将复制区置灰并显示 `口令已过期，请重新生成`。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`internal/cli/im_cmd_test.go`**：
   - 基于模拟管理 API `httptest.Server` 完整验证：
     1. `sofa im channel add`（含 `--secret-env` 与 `--secret-ref`）、`channel list`（对齐打印 `CHANNEL_ID`、`PLATFORM`、`SCOPE`、`STATE`、`HOLDER`）、`channel remove`；
     2. `sofa im bind` 与 `sofa im bind-group` 在默认文本模式与 `--json` 模式下的输出及非法 `--role` 参数 `ExitUsage`（退出码 `2`）校验；
     3. `sofa im bindings list|revoke` 与 `sofa im groups list|revoke`。
2. **前端 Vitest 测试与静态构建对齐**：
   - 运行 `npm --prefix web run typecheck` 与 `npm --prefix web test -- --run`：
     1. 验证 `SettingsView.vue` 在 `Env & Secrets` 与 `IM Channels & Bindings` 标签间切换正常，原有环境变量/密钥增删测试 100% 保持绿灯；
     2. 验证 `IMSettingsPanel.vue` 渲染 7 平台状态灯、编辑渠道留空密钥不发空 `secret_values`、签发 5 分钟绑定令弹窗展示完整指令与倒计时过期态、点击吊销按钮刷新列表；
   - 运行 `go run ./scripts/build-webui.go` 并确认 `git status` 中 `internal/webui/dist/` 与前端源码完全同步。
