# sofa 并行 DAG 无极缩放画布与输入变量面板交互设计规范

> **文档状态**：交互与前后端契约定稿（已完成 `/grill-me` 对齐、源码边界核查与可交互原型验证，2026-12-01）
> **交互原型**：[prototypes/run-dag-canvas-prototype.html](./prototypes/run-dag-canvas-prototype.html)
> **落地微切片**：Stage 6 分片 `072`–`079`（专为单包/单组件小步 TDD 拆解，详见本文第 5 节及对应编号蓝图）
> **适用范围**：`internal/plan/`、`internal/planner/`、`internal/actor/config/`、`internal/server/` 与 `web/src/`（Vue 3 控制台）

---

## 1. 设计背景与现存痛点诊断

`sofa plan` 编译产出的工作流本质上是一张**高度并行、可能极长极宽的有向无环图（DAG）**（包含多路并行 `worker`、10 至 30 路并发扇出的 `dynamic_worker`、嵌套子模块 `module`、滚动递进的 `serialized_worker`、流式串行合并的 `merge` 以及零容器门禁 `trap` / `action`）。

原版 `web/src/components/DagGraph.vue` 与 `web/src/views/RunDetailView.vue` 采用“无连线的静态分列卡片墙 + 图外单节点检查器”布局，在复杂工作流下存在 4 个核心体验瓶颈：

1. **缺乏真实有向图结构与缩放能力**：仅按拓扑深度切成水平滚动列，没有有向边连线，且将 `dynamic_worker` 子实例硬塞在父卡片下方列表内而不连向下游 `merge`，无法自由缩放或鸟瞰全图；一旦超过 8 个阶段或展开 20 个并发切片，单列高度突破数千像素，整体拓扑关系断裂。
2. **缺少 URL 节点级深链定位**：`web/src/router.ts` 仅解析 `window.location.pathname`（`/runs/{run_id}`），忽略查询参数，无法通过分享链接直接定位并平滑聚焦到某个报错或卡住的节点。
3. **运行中节点信标弱、看输出必须跳出图外**：在大图中难以一眼扫出当前哪几条并行链路正在运行；点选节点只能在图外独立区域单点查看，无法在图上原地展开卡片实时并排盯看多个并行节点的滚动输出。
4. **缺少与 HCL `variable` 对齐的输入变量面板**：原 `SettingsView.vue` 仅管理扁平容器环境变量（`env` / `secret`），无法按工作流 `*.sofa.hcl` 声明展示带类型的 `Input Variables`，也不支持在 Web UI 上直接改参重新编译并拉起新任务。

---

## 2. 核心交互设计总览（方案 A 定稿）

在保留 `web/src/App.vue` 全局顶栏导航（`sofa | Runs | Decisions | Workers | Settings | API Token`）的前提下，`run-detail` 路由切换为全宽无外边距工作台，采用**“工作台双层顶栏 + 全屏无极缩放并行有向图画布 + 右侧可折叠双标签抽屉（`Input Variables | Run Outputs`）”**布局：

| 核心能力模块 | 交互体验目标 | 关键视觉与行为规则 |
| :--- | :--- | :--- |
| **工作台顶栏与运行控制** | 100% 保留既有控制能力且零遮挡 | 顶栏左侧放置 `← All Runs`、`run_id`、状态徽标与紧凑运行控制组（`Pause (Planned)`、`Pause (Immediate)`、`Resume`、`Delete`）；中部放置 `/runs/{run_id}?node=...` 深链聚焦框与「复制深链」按钮；右侧放置节点搜索框、「收起卡片」与右侧抽屉开关。 |
| **有向无环图无极画布** | 容纳百节点级超长超宽并行拓扑 | SVG 三次贝塞尔有向边与 HTML 交互卡片同处于 `translate + scale` 变换层；支持光标中心滚轮缩放（`18%` 至 `185%`）、拖拽平移与语义级细节缩放（LOD `< 46%`）。 |
| **鹰眼小地图与活跃信标** | 0 秒掌握全局进度与正在运行的分支 | 默认停靠右下角的 `228 × 116 px` 缩略鹰眼小窗（**仅渲染轻量节点状态色块、支持一键折叠收起零开销、支持按住顶部标题栏自由拖动悬浮位置**，小窗内点击或拖拽蓝色取景框瞬移主画布）；`RUNNING` 节点挂载伪元素 `opacity` 呼吸光环，活跃流入边放入独立 SVG 层驱动虚线流动，副栏悬浮活跃信标胶条支持「轮巡运行中」。 |
| **URL 节点级深链聚焦** | 复制链接即可精确分享并飞跃至任意节点 | 路由实时同步 `/runs/{run_id}?node={canonical_addr}`；打开链接或输入地址回车时，摄像机以 `380ms` 缓动动画将该节点平滑移至视口正中（缩放低于 `78%` 时自动拉近）并点亮双轮金色脉冲外框。 |
| **图内节点原地展开终端** | 不离开拓扑图即可并排监看多节点实时流 | 点击节点或「展开输出」按钮直接在图上撑开卡片（自动推开同列与右侧列节点、重算防重叠连线），内置「实时输出（复用 `071` 可拖拽列宽表格）」「日记与产物」「干预 / 决策」三栏及全屏终端模态框。 |
| **右侧双标签抽屉（`Input Variables | Run Outputs`）** | 一站式管理三级输入变量、查看流水线输出并一键改参重跑 | 标签 1 自动解析包内 `*.sofa.hcl` 顶层 `variable` 渲染类型化控件，对齐 `Global -> Namespace -> 单次 Run` 继承，`sensitive = true` 实施零线索只写遮盖并支持一键 `fork` 新 Run；标签 2 完整承载 `Run Outputs` 表格与 `Reveal Sensitive` 开关（采用 `v-show` 保活，零退化）。 |

---

## 3. 并行 DAG 无极缩放画布详细规范

### 3.1 动态防重叠分层布局引擎（`web/src/lib/dagLayout.ts`）

放弃不可控的力导向布局，采用确定性的分层有向图布局算法（Sugiyama 简化模型），保证每次状态刷新与卡片展开时相对位置稳定、不乱跳：

* **拓扑定级（`rank`）与并行轨道排序（`track`）**：
  * 将 `dynamic_worker` 派生的子实例作为真实有向图节点参与拓扑计算：每个动态子实例默认隐式依赖其父 `dynamic_worker`（`parent_dynamic_addr`），而下游依赖父 `dynamic_worker` 的节点（如 `merge`）在图中连线改为汇聚自各展开子实例。
  * 按有效上游依赖最长路径计算每个节点的列序号 `rank`（从左至右 `Rank 0 .. N`）。
  * 同一 `rank` 内按父节点纵坐标重心（Barycenter）与节点 `canonical_address` 字典序稳定排列，减少跨层有向边交叉。
* **同构已完成并发分支的智能复合收拢**：
  * 当某个 `dynamic_worker` 下的展开子实例中处于 `SUCCEEDED` 状态的节点**多于 6 个**且未开启「摊开全部分支」时，默认将这批无异常已完成子实例收拢为 1 个复合摘要节点（如 `+ 11 个已完成并行切片`，上游连自父 `dynamic_worker`，下游连向对应 `merge` / 后继节点），同时将 `RUNNING`、`WAITING_HUMAN`、`FAILED`、`QUEUED_SLOT`、`PAUSED`、`FALLBACK_TRIGGERED` 及已手动展开的实例全部独立保留在图上；副栏与复合节点均提供一键摊开/收拢切换。
* **节点原地展开时的动态避让重算**：
  * 收起态卡片尺寸固定为 `258 × 88 px`；展开态卡片尺寸扩展为 `456 × 336 px`（允许用户同时展开多个节点并排对比日志）。
  * 当任意列 `rank` 存在展开态卡片时，该列宽度自动扩展至 `456 px`，其右侧所有列的横坐标 `rankX` 自动向右顺延（列间距 `96 px`），同列下方兄弟节点纵坐标 `y` 自动下移留出 `22 px` 间距，并以全图最高列中心线纵向居中对齐。
  * **连线锚点防甩动规则**：所有节点左右两侧的输入/输出连线端口固定锚定在卡片顶部标题带中心高度（`y + 44 px`），避免卡片向下撑开输出面板时牵动上方已连接的三次贝塞尔曲线剧烈摆动。

### 3.2 缩放、语义细节分级（Semantic LOD）与鹰眼导航

* **滚轮光标中心缩放**：在画布空白处或收起态卡片上滚动鼠标滚轮时，保持鼠标落点对应的世界坐标 `(worldX, worldY)` 不动进行无极缩放（范围 `[0.18, 1.85]`）；当鼠标位于已展开节点的内部滚动容器（`.custom-scroll`）上方且未按下 `Ctrl` / `Meta` 键时，滚轮正常滚动内部日志/文本，不误触画布缩放（按住 `Ctrl` / `Cmd` 加滚轮仍可强制缩放画布）。
* **语义级细节裁剪（LOD）**：
  * 当 `zoom >= 0.46` 时，完整显示节点类型徽标、模块前缀、轮次 `e{current_epoch}`、状态、算力机标识以及展开后的内部终端面板。
  * 当 `zoom < 0.46`（鸟瞰大图模式）时，画布变换层挂载 `.lod-far` 样式类：隐藏次要副标题、操作按钮与内部展开面板，将节点主名称字号放大加粗，并保留高对比度状态边框与运行中呼吸光环。
* **可折叠、可自由拖动的鹰眼缩略图小窗（Minimap）**：
  * 默认悬浮停靠于画布右下角，展开尺寸为 `228 × 116 px`（`viewBox="0 0 {worldWidth} {worldHeight}"`）；**仅按状态颜色绘制节点色块 `<rect>` 与当前视口蓝色取景框（不重复绘制全图数百条连线，避免 SVG 节点数翻倍与缩略图糊成一团）**；
  * **一键折叠/展开**：点击小窗标题栏折叠按钮收起为紧凑胶囊，通过 `v-if` 完全卸载内部缩略图 SVG，折叠态零渲染开销；
  * **双区独立拖拽**：按住小窗顶部标题栏可自由移动小窗在视口内的停靠位置（自动钳制视口边界防拖丢，避免遮挡右下角节点）；在小窗 SVG 内部单击或按住拖拽取景框则实时平移主画布视角。
* **高频交互与图层合成性能红线**：
  * 拖拽/缩放通过 `requestAnimationFrame` 合帧，节点与静态边列表绑定 Vue 3 `v-memo` 实现平移缩放 `O(1)` 零子树 diff；超大世界容器禁止常驻静态 `will-change: transform`（仅在拖拽/动画期间临时挂载以防高分屏显存爆炸）；少量动态流动边独立置于 `<svg class="dag-edges-active">` 图层，并在 `.lod-far`、后台隐藏（`document.hidden`）或 `prefers-reduced-motion` 下自动暂停动画。

### 3.3 运行中信标、因果追光与 URL 深链聚焦

1. **运行中与异常节点永不暗淡**：
   * 处于 `RUNNING` 状态的节点常驻青色外发光呼吸动效，其所有来自 `SUCCEEDED` 或 `RUNNING` 上游的有向边显示动态流动虚线（`stroke-dashoffset` 循环动画）。
   * 开启「因果追光」并聚焦某个节点时，系统递归高亮其完整上游祖先链与下游影响链（金色有向边）；背景无关的 `SUCCEEDED` / `PENDING` / `QUEUED_SLOT` 节点降至 `35%` 透明度退后，但**全图所有 `RUNNING`、`WAITING_HUMAN`、`FAILED` 节点始终保持 `100%` 亮度**。
2. **副栏活跃信标胶条**：
   * 固定展示当前所有 `RUNNING`、`WAITING_HUMAN`、`FAILED` 节点胶囊（点击即聚焦并展开该节点），附带「轮巡运行中」按钮，每按一次按序将视角平滑切往下一个 `RUNNING` 节点。
3. **URL 查询参数双向绑定（`web/src/router.ts` 升级）**：
   * 扩展 `ParsedRoute` 解析并监听 `/runs/{run_id}?node={encodeURIComponent(canonical_addr)}`。
   * 页面初次加载或收到 `popstate` 事件时，若带有 `?node=` 参数，待节点列表就绪后立即将目标节点中心平滑移至画布视口中心（若当前 `zoom < 0.78` 则自动拉近至 `0.78`），触发两轮金色脉冲外框提示。
   * 在图上点击节点的 `#URL` 按钮或顶栏「复制深链」按钮，通过 `history.replaceState` 更新地址栏并复制完整可分享 URL。

### 3.4 节点卡片图内原地展开输出（按 `nodeAddr` 隔离防串台）

每个处于展开态的节点卡片在下半部独立挂载 `NodeInlinePanel.vue`（绑定 `:key="node.canonical_address"`，各自拥有独立的请求生命周期，彻底杜绝切换或并发加载串台），内置 3 个标签页：

* **实时输出（Live Logs）**：合并 `GET /api/v1/runs/{run_id}/nodes/{node_id}/logs` 历史 `.jsonl` 记录与 WebSocket `sofa-events` 实时增量帧，直接复用分片 `071` 的可拖拽列宽语义化日志表格组件（保留 `data-testid="node-log-viewer"`），右上角提供「全屏终端」按钮弹出大尺寸模态框。
* **日记与产物（Diary & Artifacts）**：展示当前轮次检查点序列、结构化工作日记、`work_branch` 受管分支名一键复制，并完整复用 `ArtifactSandboxPreview.vue`（严格沙盒隔离无 `allow-same-origin`）、`ArtifactTextPreview.vue` 与 `ArtifactLinkActions.vue`。
* **干预 / 决策（Actions）**：当存在待处理决策卡时内嵌 `DecisionCardItem.vue` 直接提交审批；当处于可重跑态时提供递增 Epoch 重跑表单；同时提供 `form.interject-form` 发送实时日记插话（调用 `POST /api/v1/runs/{run_id}/nodes/{node_id}/diary-messages`）。

---

## 4. Input Variables 面板、`.sofaplan` 打包边界与零线索遮盖规范

### 4.1 `.sofaplan` 源码边界加固（防本地 `.sofavars` 泄漏 + 完整打包子模块）

为保证服务端 `fork` 重编译既绝对干净又支持动态切换子模块开关，对 `internal/plan/archive.go` 实施两项打包加固：

1. **彻底排除本地变量赋值文件**：`walkCleanBundleDir` 在扫描 `ConfigDir` 与 `ModulesDir` 时，自动跳过所有后缀为 `.sofavars` 或 `.sofavars.json` 的文件（含 `sofa.sofavars`、`sofa.sofavars.json`、`*.auto.sofavars`、`*.auto.sofavars.json`），杜绝开发者本机敏感变量明文打入 `bundle/config/` 或在服务端 `fork` 时污染变量优先级。
2. **完整打包全部已声明的 `module` 子目录（排除未声明孤儿缓存）**：`collectBundleEntries` 在扫描 `source.ModulesDir` 时，除了收集 `planned` 中已展开的模块外，递归扫描 `ConfigDir/*.sofa.hcl`（及子模块 `*.sofa.hcl`）中静态声明的所有 `module "<name>"` 块对应的 `module.Directory` 一并打入 `bundle/modules/`（未在任何 `.sofa.hcl` 声明的孤儿缓存目录仍予排除，并继续强制执行禁止符号链接、单文件 `32 MiB` 与总解压体积 `256 MiB` 预算检查），从而支持用户在 Web UI 修改变量后激活原本 `for_each` 为空的子模块。

### 4.2 三级存储模型与 `golden` 优先级无缝衔接

* **独立存储桶隔离**：在 `ConfigActor` 中新增独立状态键 `vars_store_v1`，与既有容器环境变量存储 `config_store_v1` 物理隔离（同名 HCL `variable` 与容器 `Env` 互不干扰；`DeleteRunScope` 销毁某次 Run 时同步清理两处 Run 桶）。
* **三级继承与求值优先级**：请求当次覆盖（`Request vars`） > 单次任务保存值（`Run`） > 命名空间保存值（`Namespace`） > 全局默认保存值（`Global`） > HCL `variable.default`。
* **100% 复用 `golden` 原生求值**：服务端在 `fork` 重编译时，将合并后的变量映射序列化为标准 JSON 写入隔离临时目录 `varDir/fork.auto.sofavars.json`，通过 `planner.NewSofaConfig(ConfigArgs{ ..., VarConfigDir: &varDir, IgnoreUnknownVariables: true })` 交由 `golden` 原生完成 JSON 到 `cty.Value` 的类型转换、`typeexpr.Defaults` 默认值填充以及 `validation {}` 断言检查，绝不手写重复求值器。
* **单次 Run 聚合变量回显（`GET /api/v1/runs/{run_id}/vars`）**：服务端从该 Run 的 `.sofaplan` 中调用 `planner.ScanVariableSchemas` 提取顶层 `variable` 声明列表，结合 `Plan.Context()["var"]`（该 Run 编译时固化的实际值与 `SensitiveMark`）以及 `ConfigActor` 当前作用域存储元数据，一次性返回前端渲染所需的类型化表单视图。

### 4.3 `sensitive = true` 零线索只写遮盖与 `068` 日志脱敏联动

对齐 `sofa secret` 的最高安全水位，严禁任何形式的敏感值回显或特征侧漏：

1. **保存后彻底不可回读（零前缀、零长度提示）**：
   * 凡在 HCL 中声明了 `sensitive = true`、在 `Plan.Context()["var"]` 中携带 `SensitiveMark`、或在 `ConfigActor` 中标记为 `sensitive: true` 的变量，`GET /api/v1/vars` 与 `GET /api/v1/runs/{run_id}/vars` **一律不返回明文、默认值、首尾掩码或长度**，仅返回 `{ name, kind, type_expr, sensitive: true, is_set, source_scope, updated_at }`。
   * 前端面板对 `is_set == true` 的敏感变量统一渲染固定长度占位符 `••••••••••••` 与 `已设置 · 只写保护` 标记，右侧仅提供「重新设置」按钮。
2. **草稿输入态防窥与保存即焚**：
   * 点击「重新设置」后切换为 `type="password"` 输入框（`autocomplete="off"`；仅在尚未点击保存的本地输入草稿态允许临时点小眼睛核对手误）。
   * 一旦点击「保存变量集」或「保存并用此参数发起新 Run」，前端立即清空输入框草稿内存并切回只写锁定态。
3. **脱敏导出与 `068` 算力面日志脱敏闭环**：
   * 面板底部的「预览脱敏 JSON」生成 `.sofavars.json` 预览时，所有 `sensitive = true` 的键固定输出字符串 `"<sensitive>"`。
   * 控制面在派发节点/合并/动作任务时，自动递归遍历当次 `Plan.Context()["var"]` 中所有携带 `specpkg.HasSensitiveMark` 的 `cty.Value` 字符串叶子，并入分片 `068` 的 `internal/redact.Redactor` 敏感词表，确保容器内误打印敏感输入变量（及其 Git Basic Base64 / URL 编码衍生串）时在实时流与 `.jsonl` 出口统一替换为 `[redacted]`。

### 4.4 Web UI 一键改参发起新 Run（`POST /api/v1/runs/{run_id}/fork`）

* **请求体**：`{ namespace?: string, persist_scope?: "none" | "namespace" | "global", vars?: Record<string, any> }`。
* **服务端执行流**：
  1. 若 `persist_scope` 为 `"namespace"` 或 `"global"`，先将本次提交的非空修改项原子写入 `ConfigActor` 对应作用域；
  2. 从 `BlobStore` 读取原 `run_id` 的 `.sofaplan` 解压至临时目录，按 `Global -> Namespace -> 原 Run 保存的敏感变量（若未在本次覆盖且同属可见链） -> 本次请求 vars` 合并生成 `fork.auto.sofavars.json`；
  3. 调用 `config.LoadDirectoryContext` + `planner.NewSofaConfig` + `Init` + `RunPlan` + `ExportPlan` + `plan.SaveArchive` 生成全新 `.sofaplan`（若类型不匹配、缺少必填变量或触发 `validation` 失败，直接返回 HTTP `422 Unprocessable Entity` 与清晰诊断信息）；
  4. 将新 `.sofaplan` 写入 `BlobStore`，为新 `run_id` 执行 `PreflightCheck`（**仅继承目标 `Namespace` 与 `Global` 的容器 `Env/Secret`，不隐式拷贝旧 `run_id` 的一次性临时 `Run` 级 `Env/Secret`**），调用 `Backend.StartRun` 启动新任务并返回 `{ run_id, namespace, status, plan_sha256 }`，前端路由自动跳转至 `/runs/{new_run_id}`。

### 4.5 节点级分叉演进与 HCL Override 编辑器（`sofa diverge` & `NodeDivergeModal.vue`）

* **正交分工**：`rerun` 保持纯原地重试（零改配，`Epoch++`）；`fork` 负责修改顶层 `variable` 重编译 `.sofaplan` 从头启动新 Run；`diverge` 直接复用原 Run 的 `.sofaplan`，从任意上游已 `SUCCEEDED` 的节点分叉创建自包含新 `run_id`（自动克隆非重跑子图中已完成节点的制品 Blob、胜出轮次 `.jsonl` 日志与新 Run `sofa/base` + `sofa/work` 分支指针，支持可选 `--from-head` 继承节点最新提交）。
* **Terraform Override 规则 + `self.*` 原属性引用**：底层统一接收 HCL 块覆盖（CLI 默认 `merge` 模式且 `qc`/`retry` 按属性合并，Web UI 整块编辑默认 `replace` 模式），在求值上下文提供只读 `self.*`（动态子分片导出遇到 `SensitiveMark` 时以 `self.<attr>` 零明文占位），并锁定 `upstream`、`depends_on`、`for_each`、`terminate_tool_id` 与已声明 `artifact` 契约不可篡改。
* **Web UI 体验**：在 `NodeInlinePanel.vue` 通过 `<Teleport to="body">` 弹出异步懒加载的 CodeMirror 6（`codemirror-lang-hcl`）编辑器模态框，内置基于 CSS 变量（`--cm-*`）与 `Compartment` 的 `dark / light` 双主题热切换底座、当前模块符号自动补全及 `422` 行列号诊断标红，提交成功后直跳 `/runs/{new_run_id}?node={node_addr}`。

### 4.6 移动端与触屏全链路自适应契约（`Runs` + `DAG` + `Drawers`）

* **全局防缩放与动态视口底座**：`index.html` 开启 `viewport-fit=cover`；窄屏触控设备（`< 768px` 且 `hover: none`）统一强制表单控件 `font-size: 16px` 根除 iOS/IM WebView 自动放大偏移，全屏容器统一采用 `100dvh` + `env(safe-area-inset-bottom)`；`RunsView.vue` 在 `< 768px` 自动将 5 列宽表转为紧凑单列卡片流。
* **画布多点触控与窄屏底部抽屉解耦**：`DagCanvas.vue` 支持 `touch-action: none` 单指平移 + 双指中点锚定捏合缩放（Pinch-to-Zoom），窄屏默认收起右下角鹰眼小地图；在 `< 768px` 手机端点击节点不再于缩放画布内部撑大卡片，而是弹出 `78dvh` 全宽底部抽屉（Mobile Bottom Sheet）承载 `<NodeInlinePanel>`（配单列紧凑日志流），右侧 `RunSideDrawer` 与 `NodeDivergeModal` 同步切换为 `100vw × 100dvh` 全屏覆盖层（符号速查转为编辑器顶部横向滑动胶囊条）。

---

## 5. Stage 6 超小粒度保姆级微切片映射表（`072`–`079b`）

为确保编码 Agent 在有限上下文内单次高成功率 TDD 交付，并彻底根除首屏 `O(R × N)` Actor 扫描、双通道 WebSocket 流式洪泛、`O(E^2)` 逐 Token 拷贝及万行日志 DOM 卡死隐患，本规范严格按单一职责拆分为 **14 个微切片**（每片仅修改 2～6 个核心实现文件）：

| 编号 | 蓝图文档 | 核心职责与边界 | 前置依赖 |
| :--- | :--- | :--- | :--- |
| **072** | [072-sofaplan-sofavars-exclusion-and-full-modules.md](./072-sofaplan-sofavars-exclusion-and-full-modules.md) | `.sofaplan` 打包排除全部 `*.sofavars*` 文件并完整打包 `modules/` 目录 | Stage 5（`055`） |
| **073** | [073-planner-scan-variable-schemas.md](./073-planner-scan-variable-schemas.md) | `internal/planner.ScanVariableSchemas` 扫描顶层 `variable` 类型/说明/敏感元数据 | `072` |
| **074** | [074-config-actor-tiered-input-vars-store.md](./074-config-actor-tiered-input-vars-store.md) | `ConfigActor` 独立 `vars_store_v1` 三级输入变量存储与敏感值只写保护 | Stage 5（`055`） |
| **075** | [075-server-vars-and-run-fork-endpoints.md](./075-server-vars-and-run-fork-endpoints.md) | REST `/api/v1/vars`、`/api/v1/runs/{run_id}/vars`（含 `PlanSHA256` 归档缓存）、`/fork` 重编译及 `068` 脱敏联动 | `068`, `072`, `073`, `074` |
| **075b** | [075b-base-branch-anchor-and-seeded-run-clone.md](./075b-base-branch-anchor-and-seeded-run-clone.md) | `sofa/base` 防远端 GC 锚点分支与 `RunActor` / `NodeActor` 自包含 `SeededNodes` 上游克隆 | `056b`, `075` |
| **075c** | [075c-hcl-block-override-merger-and-self-eval.md](./075c-hcl-block-override-merger-and-self-eval.md) | `internal/diverge`：节点 HCL 导出/动态块 `self.<attr>` 零明文逆向渲染、Terraform `merge`/`replace` 引擎 | `056`, `056b` |
| **075d** | [075d-server-and-cli-diverge-workflow.md](./075d-server-and-cli-diverge-workflow.md) | REST `/nodes/{node_id}/hcl` 与 `/diverge`、`RunActor` 覆盖派发及 `sofa diverge` CLI | `061`, `068`, `075b`, `075c` |
| **076a** | [076a-actor-dag-topology-and-state-cache.md](./076a-actor-dag-topology-and-state-cache.md) | `RunActor` 导出 `depends_on`/`parent_dynamic_addr`/`trap_decisions`、`daprhost` 单次读取状态缓存、`ListDecisions` 剪枝与无锁快照 | Stage 5（`055`） |
| **076b** | [076b-server-ws-topic-filter-and-read-perf.md](./076b-server-ws-topic-filter-and-read-perf.md) | REST `/decisions` 活跃剪枝、`/nodes/{id}` 自包含决策卡与 `SessionRuntime` 缓存、`/logs?tail_lines=`、WS `?topics=` 防踢断与静态资源缓存压缩 | `076a` |
| **076** | [076-webui-router-deeplink-and-dag-layout-engine.md](./076-webui-router-deeplink-and-dag-layout-engine.md) | `router.ts` `?node=` 双向深链同步与 `dagLayout.ts` 防重叠分层布局/几何签名纯函数 | `076a` |
| **077** | [077-webui-dag-infinite-canvas-and-minimap.md](./077-webui-dag-infinite-canvas-and-minimap.md) | `DagCanvas.vue` 无极缩放平移画布、几何缓存解耦、合成器层呼吸动效、SVG 贝塞尔边、LOD、鹰眼图与因果追光 | `076` |
| **078a** | [078a-webui-log-table-and-node-inline-panel.md](./078a-webui-log-table-and-node-inline-panel.md) | `LogTable.vue` 有界窗口化可调列宽日志表（替代过时 `071`）、`O(1)` 增量流聚合与零全表扫描 `NodeInlinePanel.vue` | `060d`, `076b`, `077` |
| **078b** | [078b-webui-run-workspace-and-active-beacons.md](./078b-webui-run-workspace-and-active-beacons.md) | `App.vue` 话题过滤重连防抖、`RunDetailView.vue` `shallowRef`/微任务无拷贝分桶、顶栏/活跃信标/深链聚焦与 `NodeInlinePanel` 接入 | `076b`, `077`, `078a` |
| **079** | [079-webui-vars-outputs-drawer-and-fork-flow.md](./079-webui-vars-outputs-drawer-and-fork-flow.md) | `RunSideDrawer.vue` 右侧按需懒加载 `Input Variables | Run Outputs` 双标签抽屉、零线索遮盖与一键 `fork` 闭环 | `075`, `078b` |
| **079b** | [079b-webui-node-diverge-hcl-editor-modal.md](./079b-webui-node-diverge-hcl-editor-modal.md) | `NodeDivergeModal.vue` 懒加载 CodeMirror 6（`codemirror-lang-hcl` + CSS 变量双主题 + 自动补全）与血缘徽标 | `075d`, `078a`, `078b`, `079` |
