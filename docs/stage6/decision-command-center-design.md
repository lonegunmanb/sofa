# sofa 作战中心级人工决策平台（Decision Command Center）架构与交互设计规范

> **文档定位**：Stage 6 人工决策子系统全链路升级规范（在 `060e`、`076a`、`076b`、`076`、`078b` 底座之上，将原 `080`、`081` 升级并拆分为 `080a`、`080b`、`081a`、`081b` 四个微切片）
> **交互原型**：[decision-command-center-prototype.html](./prototypes/decision-command-center-prototype.html)
> **适用范围**：`internal/session/`、`internal/worker/daemon/`、`internal/actor/node/`、`internal/server/` 与 `web/src/`（Vue 3 控制台）
> **核心目标**：在多项目并发、百节点级 `dynamic_worker` 扇出的暗黑工厂（Dark Factory）运行态下，消除决策卡片平铺过载与上下文割裂，实现**按爆炸半径自动分诊、受控标签过滤、零跳转自包含拍板、零外联票据沙盒隔离、单焦点 `iframe` 内存封顶与单卡独立深链真 `O(1)` 分享**。

---

## 1. 设计背景与现存架构痛点诊断

在 `sofa` 工作流大规模并行执行时，多个项目的不同分支会同时涌入架构选型、安全边界确认、环境兼容微调、`trap "human"` 发布门禁与 `trap "github_pr"` 异常挂起等决策事件。对仓库现行源码与原 `080`–`081` 草案交叉核查后，定位出 **8 个制约实战效率、性能与安全的深层问题**：

| 痛点维度 | 现行源码与原草案现状 | 高并发实战下的故障、性能与安全后果 |
| :--- | :--- | :--- |
| **1. 平铺展开淹没高优问题** | `web/src/views/DecisionsView.vue` 将所有 `PENDING` 卡片按完整表单纵向平铺展开 | 18 路并行切片若有 8 个同时提问，真正卡死主干 `merge` 的 `P0` 门禁瞬间被数千像素高的表单墙淹没 |
| **2. 缺少项目与领域过滤维度** | `DecisionRequest` 无分类标签，`DecisionsView.vue` 仅有一个 `status` 下拉框 | 架构师、安全负责人或多个项目并行盯盘时，无法按 `Namespace`（项目）或问题性质（`#security`、`#architecture`）隔离噪音 |
| **3. 提问缺失背景，被迫翻日记** | `internal/session/protocol_tools.go` 中 `sofa_request_decision` 仅将 `question` 设为 `required`，`context` 无必填校验；`NodeActor` 未附带现场状态 | 模型倾向只吐出一句孤立问题与裸选项字符串，人类不知道触发原因、选项副作用、当前工作分支及刚跑通哪些测试，被迫跳回 DAG 画布翻看日记 |
| **4. 并发待办下多 `iframe` 漏网** | 原 `081` 虽休眠了 `ANSWERED` 历史卡，但对所有可见 `PENDING` 卡仍默认自动挂载概念图 `iframe` | 若同一页面积压 10 张带交互概念图的 `PENDING` 卡片，浏览器仍会同时实例化 10 个运行 JS 的沙盒上下文 |
| **5. `:srcdoc` 外联窃密与 Actor 状态膨胀** | 原 `080`/`081` 将最高 `256 KiB` 的 `widget_html` 直接存入 `NodeActor` 状态并通过 `<iframe sandbox="allow-scripts" :srcdoc="...">` 渲染 | ① 裸 `sandbox="allow-scripts"` 无 HTTP `Content-Security-Policy` 时，恶意/幻觉脚本仍可通过 `fetch()` / `new Image()` 向公网外传信息；② 单节点累计多张 `256 KiB` 卡片会撑爆 Dapr Actor `node_actor_v1` JSON 状态读写 |
| **6. 新增协议字段绕过 `068` 脱敏与 `Prompt` 泄密风险** | `internal/worker/daemon/daemon.go` 的 `scrubDecisionRequest` 仅清洗旧版 4 个字段；若快照摘取 `DispatchSpec.Prompt` 会暴露 HCL 注入的敏感变量 | `recommended_reason`、`option_hints`、`widget_html`、`questions` 中的密钥明文会绕过 `068` 脱敏直接落盘并推送到前端 |
| **7. 原 `080` 存在服务端丢参断层** | `internal/server/handlers.go` 的 `handleRespondDecision` 使用局部匿名结构体解码，仅提取 `selected_option` 与 `answer_text` | 前端提交的多题多选 `answers` 字典会在 `handleRespondDecision` 入口被静默丢弃，导致提交 `400` 报错或数据丢失 |
| **8. 单条决策无真 `O(1)` 独立分享 URL** | `web/src/router.ts` 仅有裸 `/decisions`，后端无单卡查询端点；若深链仅带 `?run=` 不带 `&node=`，已完结 Run 仍会触发全节点 `ListDecisions` 扇出 | 无法把某条待拍板链接发到飞书/Slack 摇人决策；且 `dynamic_worker` 子分片因 `DependsOn` 挂在父地址上，若 BFS 漏算 `ParentDynamicAddr` 会被误判为 `0 下游阻塞 (P2)` |

---

## 2. 核心设计总览：作战中心（Command Center）五大支柱

### 2.1 双层受控标签体系（严禁纯自由打标与严禁模型自评紧急度）

允许 Agent 在发起 `sofa_request_decision` 时打标签，但必须防止多 Agent 自由发挥演变为同义词碎片（如 `#sec`、`#security`、`#auth`、`#权限` 并存导致过滤栏失效），同时防止模型因局部视角偏差将所有小问题都自封为 `urgent`：

1. **受控一级领域分类（`category`，Schema `enum` 强约束）**：
   - Agent 调用 `sofa_request_decision` 时必须从固定 5 值枚举中择一：
     - `security`：凭据边界、权限范围、沙盒隔离、敏感数据处理；
     - `architecture`：模块职责、状态机流转、并发策略、第三方依赖选型；
     - `schema-api`：REST / Protobuf / HCL Schema、持久化键格式、跨节点契约；
     - `env-compat`：宿主机 OS / WSL2 / GPU 驱动 / 容器运行时兼容与超时阈值；
     - `product-ux`：交互细节、文案呈现、前端布局或业务规则确认。
   - 宿主自动生成的门禁卡片（`trap_human`、`trap_pr_closed`）由系统固定注入 `category = "release-gate"`（无需模型填写，且**严禁**模型在 `sofa_request_decision` 中伪造传入 `release-gate`）。
2. **规范化二级细粒度标签（`tags`，可选自由词，上限 3 个）**：
   - 允许 Agent 附加 `0..3` 个小写 `kebab-case` 标签（正则 `^[a-z0-9][a-z0-9-]{0,23}$`，如 `s3-zero-cred`、`wsl2`、`dapr-actor`），用于搜索框检索与同类问题快速聚合。
3. **客观拓扑定级红线（禁止 Agent 传入 `priority`）**：
   - 协议工具 Schema 中**不暴露**任何紧急度/优先级字段；卡片的 `P0 / P1 / P2` 定级 100% 由控制面根据 DAG 拓扑阻塞关系客观算出。

### 2.2 基于 DAG 爆炸半径（Blast Radius）的客观定级公式（含 `dynamic_worker` 聚合边）

服务端在返回决策卡视图时，结合所属 Run 的实时拓扑依赖图（`076a` 导出的 `DependsOn` 与 `ParentDynamicAddr`）构建正向依赖邻接表：
- 显式拓扑边：对每个节点 `n` 的 `dep ∈ n.DependsOn`，添加有向边 `dep -> n.CanonicalAddress`；
- **动态分片汇聚隐式边（关键准确性修正）**：若 `n.ParentDynamicAddr != ""`，添加有向边 `n.CanonicalAddress -> n.ParentDynamicAddr`。这样当 `merge.main` 依赖 `dynamic_worker.slices` 时，任意子分片 `dynamic_worker.slices["k"]` 挂起都能沿 `child -> parent -> merge.main` 准确穿透计算出真实下游阻塞节点！

统计当前尚未处于 `SUCCEEDED` 态的下游可达真实执行节点集合 `BlockedNodes`（过滤虚拟聚合壳节点本身以免重复计数，或仅统计实际可调度/门禁节点）：

| 优先级 | 判定条件（满足任一即命中） | 作战台视觉标识与默认排序 |
| :--- | :--- | :--- |
| **`P0` 全局阻塞** | 1. `kind` 为 `trap_pr_closed` 或 `trap_human`；<br>2. `BlockedNodes` 中包含任意 `merge` 节点，且该 `merge` 的其他并行前置分支均已完成或仅剩本节点所在链路；<br>3. `len(BlockedNodes) >= 3` | 左侧红色竖条 + 红色 `P0 · 阻塞 N 节点` 徽标，绝对置顶 |
| **`P1` 关键分支** | 1. `len(BlockedNodes)` 为 `1` 或 `2`；<br>2. 或 `category` 属于 `"security"` / `"architecture"` | 左侧琥珀色竖条 + 琥珀色 `P1` 徽标，次优排列 |
| **`P2` 局部微调** | `len(BlockedNodes) == 0` 且不属于 `security` / `architecture`（典型如并行叶节点的超时参数或局部 UI 文案确认） | 左侧灰蓝竖条 + `P2 · 0 下游阻塞` 徽标，沉底排列并开放「一键采纳推荐值」快车道 |

同一优先级内部按 `blocking_count` 降序、再按 `created_at` 升序（等待最久优先）、最后按 `card_id` 字典序稳定排序。

### 2.3 零跳转自包含现场简报 + 全字段脱敏防泄密

彻底消灭“人类点开决策卡看不懂前因后果，被迫跳去 DAG 页加载日记”的断层，同时严守 `068` 零明文泄密红线：

1. **协议层强制要求结构化背景（LLM 侧产出 + 算力面 `068` 全量脱敏）**：
   - `sofa_request_decision` 将 `context` 提升为 **`required` 必填项**（去除空白后不少于 `8` 个有效 Unicode 字符，上限 `8 KiB`），Schema 描述明确要求交代**触发事实（刚刚在代码或环境中观测到了什么具体现象/冲突）**；
   - 当传入 `recommended` 时，支持填写 `recommended_reason`（上限 `1 KiB`）；
   - 为顶层与每道子题新增可选 `option_hints: map[string]string`（上限每条 `512B`，说明选择该项的技术后果或风险提示）；
   - **全字段 `068` 脱敏硬红线**：在 `DecisionRequest` 上定义纯函数方法 `Scrub(fn func(string) string) DecisionRequest`，一次性递归清洗 `Question`、`Context`、`Recommended`、`RecommendedReason`、`Options`、`OptionHints`（键与值）、`WidgetHTML` 及 `Questions[]` 全部子字段，并由 `daemon.go` 的 `scrubDecisionRequest` 直接调用，杜绝新增字段绕过脱敏器。
2. **宿主层零 Token、零敏感变量自动挂载运行态微快照（`NodeActor` 侧产出）**：
   - `NodeActor` 在创建 `DecisionCard` 时，直接从本 Actor 内存状态提取客观证据写入 `card.Snapshot`（不经过 LLM，零额外 Token 开销）：
     - **严禁摘抄 `DispatchSpec.Prompt` 或 `SystemPrompt`**（因 HCL `prompt` 可能插值拼接了 `sensitive = true` 的输入变量或凭据片段）；
     - 仅提取安全客观元数据：`NodeKind`（如 `"worker"` / `"trap.human"`）、当前登记的受管 `WorkBranch`、最新 `CommitSHA`、`LastCheckpointSeq`、最新完成 `Checkpoint` 的 `Diary.Completed`（最后 3 条，每条 `<= 200B`）与 `Diary.TestEvidence`（最后 2 条，每条 `<= 200B`），以及当前轮次人类最近一条留言摘要 `RecentHumanContext`（`<= 200B`）。

### 2.4 `BlobStore` 卸载 + HMAC 票据 + `ArtifactPreviewCSP` 零外联沙盒

彻底消除 `:srcdoc` 网络外联盲区与 Actor 状态膨胀：

1. **控制面 `BlobStore` 卸载（零 `069`/`070` 改动、零 Actor 膨胀）**：
   - `NodeActor` 本身运行在控制面并持有权威 `a.blobStore`：收到含非空 `WidgetHTML` 的 `ReportNodeOutcome` 时，在加锁写状态前将 HTML 字节写入 `BlobStore`（键路径 `runs/{run_id}/decisions/{card_id}/widget.html`），在 `DecisionCard` JSON 状态中仅保存 `HasWidget: true`、`WidgetBlobKey` 与 `WidgetSHA256`（清空 `WidgetHTML = ""`，使单卡状态恒 `< 2 KB`；仅当纯内存单测未注入 `BlobStore` 时保留内存 `WidgetHTML` 兜底）。
2. **短效票据与内核级 `connect-src 'none'` 封网**：
   - 复用 `internal/server/auth.go` 现成的 `previewTicketSigner`（作用域绑定 `(run_id, "decision-widget:" + card_id)`，默认 `5m` 过期）与 `ArtifactPreviewCSP`：
     - `POST /api/v1/runs/{run_id}/decisions/{card_id}/widget-ticket`（需 Bearer 鉴权）签发短效票据；
     - `GET /api/v1/runs/{run_id}/decisions/{card_id}/widget?ticket=...` 返回 HTML 并强制携带响应头：
       - `Content-Security-Policy: sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; connect-src 'none'; form-action 'none'; frame-ancestors 'self'`
       - `Origin-Agent-Cluster: ?1`（通知浏览器为该沙盒分配独立渲染进程/Agent Cluster，隔离重型 SVG/JS 卡顿）
       - `Referrer-Policy: no-referrer`、`X-Content-Type-Options: nosniff`、`Cache-Control: private, no-store`
   - 前端 `<iframe sandbox="allow-scripts" referrerpolicy="no-referrer" :src="widgetSrc">` 加载该票据地址：浏览器内核级阻断一切 `fetch`、`XMLHttpRequest`、`WebSocket`、外链图片/字体/表单外发（`default-src 'none'; connect-src 'none'`），且源恒为不透明 `"null"`。

### 2.5 左右分栏单焦点拍板舱 + 真 `O(1)` 独立分享 URL 闭环

1. **左队列、右单舱分诊布局**：
   - 顶部三行态势感知漏斗栏：第 1 行按 `Namespace`（项目）切换并显示待办数与 `P0` 红点，右侧放 `P0/P1/P2` 过滤胶囊与状态筛选；第 2 行放 6 个受控 `category` 标签过滤与全文搜索框；
   - 左栏（占 5/12 宽）仅渲染紧凑分诊摘要行（使用 `shallowRef` 承载列表避免大数组深层响应式代理开销），**后台通过 WebSocket 新涌入的 `P0` 事件自动排入队列顶部并弹轻提示，但绝不强制顶替人类当前正在右侧编辑草稿的焦点卡片**；
   - 右栏（占 7/12 宽）为**单焦点自包含拍板舱**：全页面任何时刻最多只挂载 **1 个** `widget` 沙盒 `iframe`，右上角常驻 **「复制决策链接」** 与 **「跳转至 DAG 节点 ↗」** 双按钮。
2. **真 `O(1)` 单条决策独立分享 URL 与已抢答兜底**：
   - 规范化分享路由格式为 `/decisions/{card_id}?run={run_id}&node={encodeURIComponent(node_addr)}`（同时向后兼容仅传 `?run={run_id}` 或裸 `/decisions/{card_id}`）；
   - 当携带 `run` + `node` 参数时，后端 `GET /api/v1/decisions/{id}?run_id={run_id}&node_addr={node_addr}` 先查 `RunActor.GetRunState`（含宿主 `TrapDecisions`），若未命中则**仅单点读取那 1 个 `NodeActor.GetNodeState(runID, canonicalNodeAddr)`**——即便该 Run 包含 80 个已完结节点，也只需 **1 次 Run 读取 + 最多 1 次 Node 读取**，真正做到严格 `O(1)`！
   - 当同事点开已被抢先答复（`ANSWERED`）或重跑失效（`INVALIDATED`）的分享链接时，前端在保持左栏 `PENDING` 待办队列不变的同时，将目标卡作为 `pinnedCard` 单独固定在右侧拍板舱展示只读归档结论与状态说明横幅，彻底杜绝空白页。

---

## 3. 协议层与 Actor 状态模型详细设计（`080a`）

### 3.1 `internal/session/diary.go` 结构、配额与脱敏方法

```go
const (
	MaxDecisionWidgetHTMLBytes    = 256 << 10 // 256 KiB
	MaxDecisionQuestionBytes      = 512
	MaxDecisionContextBytes       = 8 << 10   // 8 KiB
	MinDecisionContextRunes       = 8
	MaxDecisionReasonBytes        = 1 << 10   // 1 KiB
	MaxDecisionOptionHintBytes    = 512
	MaxDecisionOptionBytes        = 256
	MaxDecisionOptions            = 16
	MaxDecisionQuestions          = 10
	MaxDecisionTags               = 3
)

type DecisionCategory string

const (
	DecisionCategorySecurity     DecisionCategory = "security"
	DecisionCategoryArchitecture DecisionCategory = "architecture"
	DecisionCategorySchemaAPI    DecisionCategory = "schema-api"
	DecisionCategoryEnvCompat    DecisionCategory = "env-compat"
	DecisionCategoryProductUX    DecisionCategory = "product-ux"
	DecisionCategoryReleaseGate  DecisionCategory = "release-gate" // Reserved strictly for host traps
)

type DecisionQuestion struct {
	ID          string            `json:"id"`
	Question    string            `json:"question"`
	MultiSelect bool              `json:"multi_select,omitempty"`
	Options     []string          `json:"options,omitempty"`
	OptionHints map[string]string `json:"option_hints,omitempty"`
	Recommended string            `json:"recommended,omitempty"`
}

type DecisionRequest struct {
	Category          DecisionCategory   `json:"category,omitempty"`
	Tags              []string           `json:"tags,omitempty"`
	Question          string             `json:"question"`
	Context           string             `json:"context"`
	RecommendedReason string             `json:"recommended_reason,omitempty"`
	Options           []string           `json:"options,omitempty"`
	OptionHints       map[string]string  `json:"option_hints,omitempty"`
	Recommended       string             `json:"recommended,omitempty"`
	WidgetHTML        string             `json:"widget_html,omitempty"`
	Questions         []DecisionQuestion `json:"questions,omitempty"`
}
```

**校验、归一化与脱敏规则**：
1. `NormalizeAndValidate(requireContext bool) error`（`DecisionRequest.Validate()` 默认校验配额与白名单；`requestDecisionHandler` 工具入口调用 `NormalizeAndValidate(true)` 强制要求 `utf8.RuneCountInString(strings.TrimSpace(r.Context)) >= MinDecisionContextRunes`）：
   - `Category` 为空时默认回退为 `DecisionCategoryArchitecture`；若传入 `DecisionCategoryReleaseGate` 或非 5 个受控枚举值则拒绝并提示合法列表；
   - `Tags` 最多 `3` 个：自动 `strings.ToLower(strings.TrimSpace(strings.TrimPrefix(t, "#")))` 并去重，逐个匹配 `^[a-z0-9][a-z0-9-]{0,23}$`；
   - 严格执行字节配额：`len(Question) <= 512`、`len(Context) <= 8192`、`len(RecommendedReason) <= 1024`、`len(Options) <= 16`（单选项 `<= 256B`）、`OptionHints` 单条值 `<= 512B`、`len(Questions) <= 10`（`ID` 非空唯一且匹配 `^[a-zA-Z0-9_-]{1,64}$`）、`len(WidgetHTML) <= 256 KiB`。
2. `Scrub(scrub func(string) string) DecisionRequest`：深拷贝并对全部字符串字段（含 `RecommendedReason`、`OptionHints` 键值、`WidgetHTML`、`Questions` 内全部文本）执行 `scrub`，由 `internal/worker/daemon/daemon.go` 的 `scrubDecisionRequest` 统一调用。

### 3.2 `internal/actor/node` 状态结构、Blob 卸载与防注入围栏

在 `internal/actor/node/types.go` 新增：

```go
const (
	MaxDecisionAnswerTextBytes     = 16 << 10 // 16 KiB
	MaxDecisionPerQuestionNoteByte = 4 << 10  // 4 KiB
)

type DecisionContextSnapshot struct {
	NodeKind           string   `json:"node_kind,omitempty"`
	WorkBranch         string   `json:"work_branch,omitempty"`
	CommitSHA          string   `json:"commit_sha,omitempty"`
	LastCheckpointSeq  uint64   `json:"last_checkpoint_seq,omitempty"`
	Completed          []string `json:"completed,omitempty"`
	TestEvidence       []string `json:"test_evidence,omitempty"`
	RecentHumanContext string   `json:"recent_human_context,omitempty"`
}

type DecisionAnswer struct {
	SelectedOptions []string `json:"selected_options,omitempty"`
	Text            string   `json:"text,omitempty"`
}
```

`DecisionCard` 扩展字段：
- 持久化字段：`Category`、`Tags`、`RecommendedReason`、`OptionHints`、`HasWidget bool`、`WidgetBlobKey string`、`WidgetSHA256 string`、`WidgetHTML string`（当 `a.blobStore != nil` 时落盘至 `runs/{run_id}/decisions/{card_id}/widget.html` 后立即清空 `WidgetHTML`）、`Questions []session.DecisionQuestion`、`Answers map[string]DecisionAnswer`、`Snapshot *DecisionContextSnapshot`；
- 服务端读时富化字段：`Namespace string`、`Priority string`（`"P0" | "P1" | "P2"`）、`BlockingCount int`、`BlockingNodes []string`。

**`SubmitDecision` 多题校验与 `<human_decision_response>` 围栏格式化**：
- 校验 `len(req.AnswerText) <= 16 KiB`；当 `len(req.Answers) > 0` 时，校验所有键均声明于 `card.Questions`、`!q.MultiSelect` 时 `len(ans.SelectedOptions) <= 1`、所有选项均存在于 `q.Options`、`len(ans.Text) <= 4 KiB`，且至少有一题含有效选择/备注或顶层 `AnswerText` 非空；
- `formatDecisionInterjection(card)` 将人类输入包裹在确定性 `<human_decision_response card_id="...">...</human_decision_response>` 标签内写入恢复上下文，防止包含特殊符号的备注污染系统指令结构。

---

## 4. REST API、真 `O(1)` 深链寻址与票据沙盒端点（`080b`）

1. **修复 `POST /api/v1/decisions/{id}/respond`**：解码结构体新增 `Answers map[string]node.DecisionAnswer` 并原样透传给 `Backend.SubmitDecision`（同时把 `"exceeds"` / `"unknown question"` / `"not a declared"` 等 `ErrInvalidDecision` 精确映射为 `400 Bad Request`）。
2. **新增真 `O(1)` 单卡查询 `GET /api/v1/decisions/{id}`**：
   - 支持可选查询参数 `?run_id=`（兼容 `?run=`）与 `?node_addr=`（兼容 `?node=`）；
   - 若同时提供 `run_id` 与 `node_addr`：先查 `GetRunState(ctx, runID)`（匹配 `TrapDecisions`），未命中则**仅调用单次 `GetNodeState(ctx, runID, canonicalNodeAddr)`** 在 `ns.DecisionCards` 中定位 `card_id`，彻底避免已归档大 Run 下的全节点 `ListDecisions` 扇出；
   - 若仅提供 `run_id`：调用 `GetRunState` + `ListDecisions(ctx, runID, nil)`；若均未提供则回退 `locateDecisionOwner`；
   - 返回经 `enrichDecisionCard` 富化后的完整卡片元数据（不内联大体积 `WidgetHTML`，前端统一通过票据接口加载概念图）。
3. **新增概念图短效票据与零外联内容端点**：
   - `POST /api/v1/runs/{run_id}/decisions/{card_id}/widget-ticket`（Bearer 鉴权，可选 `?node_addr=` 加速校验卡片存在且 `HasWidget == true`）：调用 `s.MintPreviewTicket(runID, "decision-widget:"+cardID, s.cfg.PreviewTicketTTL)` 返回 `{ "ticket": "...", "expires_at": "..." }`；
   - `GET /api/v1/runs/{run_id}/decisions/{card_id}/widget`（支持 Bearer 或 `?ticket=` 鉴权）：从 `BlobStore` 读取 `runs/{run_id}/decisions/{card_id}/widget.html`（验校 `WidgetSHA256`），设置 `Content-Security-Policy: ArtifactPreviewCSP`、`Origin-Agent-Cluster: ?1`、`Referrer-Policy: no-referrer`、`X-Content-Type-Options: nosniff`、`Cache-Control: private, no-store` 与 `Content-Type: text/html; charset=utf-8`。
4. **增强 `GET /api/v1/decisions` 爆炸半径富化与服务端过滤**：
   - 基于 `RunState.Nodes`（含 `DependsOn` + `ParentDynamicAddr` 隐式汇聚边）计算每张卡的 `namespace`、`blocking_count`、`blocking_nodes`（最多 4 个样本）与 `priority`（`P0/P1/P2`），按优先级与等待时间稳定排序；
   - 支持 `?namespace=`、`?category=`、`?tag=`、`?priority=`、`?status=`、`?run_id=`、`?count_only=true`、`?exclude_widgets=true`。

---

## 5. 前端组件、单焦点作战台与深链交互规范（`081a` & `081b`）

### 5.1 `DecisionCardItem.vue`（`081a`）

1. **自包含现场简报（Zero-Click Context Brief）**：固定渲染触发事实 `card.context`、推荐理由 `card.recommended_reason` 以及双栏客观宿主快照（左栏 `node_kind` + `work_branch` + `commit_sha` + `recent_human_context`；右栏 `blocking_nodes` 阻塞链 + 最新 `Checkpoint` 的 `completed` 与 `test_evidence`）。
2. **按需票据沙盒 `iframe` 与节流自适应高度**：
   - 当 `card.has_widget || Boolean(card.widget_html)` 时渲染概念图折叠框：仅当 `widgetExpanded && props.visible !== false` 时请求一次 `mintDecisionWidgetTicket(card.run_id, card.card_id, card.node_addr)` 并挂载 `<iframe sandbox="allow-scripts" referrerpolicy="no-referrer" :src="widgetSrc">`（当切走标签页、收起预览或卡片变为 `ANSWERED` 时通过 `v-if` 立即销毁 `iframe` 并移除 `window` `message` 监听）；
   - `message` 监听严格校验 `event.source === widgetFrameRef.value?.contentWindow && event.origin === 'null'`，仅接受 `{ type: 'sofa-widget-resize', height: number }`，钳制在 `140px`～`560px`，并增加 **`>= 4px` 差值阈值 + `150ms` 节流保护**（防止死循环 `ResizeObserver` 刷爆主线程重排），丢弃一切其他消息载荷。
3. **表单矩阵与快车道**：支持多题复选/单选 + 每题备注 `DecisionAnswer.text`、`option_hints` 风险副标题、传统单选 + `060e` `Other (Custom answer)`（`trap` 严禁显示 `Other`），以及单题非 `trap` 含 `recommended` 时的 **「一键采纳推荐值」** 快捷按钮。

### 5.2 `router.ts` 与 `DecisionsView.vue` v2 作战分诊台（`081b`）

1. **深链路由契约（`web/src/router.ts`）**：
   - `ParsedRoute` 新增 `decisionId?: string`；当路径为 `/decisions/{card_id}` 时解析 `decisionId`、`runId`（`?run=` 或 `?run_id=`）与 `nodeAddr`（`?node=` 或 `?node_addr=`）；
   - 提供 `replaceDecisionUrl(cardId?: string, runId?: string, nodeAddr?: string)` 与 `buildDecisionShareUrl(cardId: string, runId: string, nodeAddr?: string)`，生成 `/decisions/{card_id}?run={run_id}&node={node_addr}`。
2. **作战中心防打断与 `Submit & Next` 流**：
   - 卡片数组采用 `shallowRef<DecisionCard[]>([])` 存储；
   - **窄屏二级视图切换（`< 1024px` Master-Detail Stack）**：手机端进入裸 `/decisions` 默认全屏展示紧凑筛选条与队列列表（`mobilePane = 'list'`），点选行或从 IM 手机端打开 `/decisions/{id}?run=&node=` 分享深链时**直接全屏切入拍板舱（`mobilePane = 'detail'`）**，顶部配备 `← 返回队列 (N)` 与 `◀ / ▶` 翻卡条，彻底避免手机先划过 10 行队列才看得到审批表单；
   - WebSocket `300ms` 防抖刷新列表后，若当前 `selectedCardId` 仍在队列中或存在未提交草稿，**严禁重置焦点或覆盖草稿**；
   - 支持键盘 `J` / `K`（焦点不在输入框时）上下切卡；提交拍板成功后自动聚焦下一张最高优 `PENDING` 卡片；
   - 当初始深链指向不在当前过滤列表中的已答复/已失效卡片时，单点调用 `getDecision(decisionId, runId, nodeAddr)` 存入 `pinnedCard` 在右侧拍板舱独立只读回显。

---

## 6. 小步 TDD 微切片拆分表（替代原 `080`–`081`）

| 切片编号 | 蓝图文档 | 严格限定的核心实现文件（每片 `<= 5` 个实现文件） | 核心交付与必测验收点 | 前置依赖 |
| :--- | :--- | :--- | :--- | :--- |
| **080a** | [080a-decision-protocol-tags-context-and-snapshot.md](./080a-decision-protocol-tags-context-and-snapshot.md) | `internal/session/{diary.go,protocol_tools.go}`、`internal/worker/daemon/daemon.go`、`internal/actor/node/{types.go,actor.go}`（+ 单测） | 必填 `context` + 受控 5 值 `category` + 规范化 `tags` + 配额校验 + `DecisionRequest.Scrub` 全字段 `068` 脱敏；`NodeActor` 将 `WidgetHTML` 卸载至 `BlobStore`、注入零明文泄密 `Snapshot`（`trap` 标 `release-gate`）、支持多题 `Answers` 与 `<human_decision_response>` 围栏唤醒 | `060c`, `068` |
| **080b** | [080b-server-decision-blast-radius-and-deeplink-api.md](./080b-server-decision-blast-radius-and-deeplink-api.md) | `internal/server/{server.go,handlers.go,server_test.go}` | 修复 `handleRespondDecision` 透传 `Answers`；新增真 `O(1)` `GET /api/v1/decisions/{id}?run=&node=`；新增 HMAC 票据 `/widget-ticket` 与带 `ArtifactPreviewCSP` + `Origin-Agent-Cluster: ?1` 的 `/widget` 零外联端点；实现含 `ParentDynamicAddr` 的 `P0/P1/P2` 爆炸半径富化与多维筛选 | `076a`, `076b`, `080a` |
| **081a** | [081a-webui-decision-card-brief-widget-and-forms.md](./081a-webui-decision-card-brief-widget-and-forms.md) | `web/src/api/{types.ts,client.ts}`、`web/src/components/{DecisionCardItem.vue,DecisionCardItem.spec.ts}` | 前端类型与 `getDecision` / `mintDecisionWidgetTicket` 客户端方法；`DecisionCardItem.vue` 实现现场简报区块、票据 URL 按需挂载/隐藏卸载沙盒 `iframe`（含 `150ms`/`4px` resize 节流与越权消息拦截单测）、多选多题表单、`option_hints`、一键采纳推荐值及 `060e` `Other` 兼容 | `060e`, `080b` |
| **081b** | [081b-webui-decision-command-center-and-deeplink.md](./081b-webui-decision-command-center-and-deeplink.md) | `web/src/{router.ts,router.spec.ts}`、`web/src/views/{DecisionsView.vue,DecisionsView.spec.ts}` | `router.ts` 支持 `/decisions/{id}?run=&node=` 解析与无栈同步；重构 `DecisionsView.vue` 为左队列（`shallowRef` + 新事件不抢焦点）+ 右单舱作战分诊台（`Namespace`/`P0-P2`/`#category` 漏斗、`J/K` 切卡、`Submit & Next`、「复制决策链接」+「跳转至 DAG 节点」与已抢答深链 `pinnedCard` 只读兜底） | `076`, `078b`, `081a` |
