# 阶段六（Stage 6）开发总纲：分布式多维资源、GPU 感知调度、单节点共享长驻容器、算力面零信任隔离与并行 DAG 无极工作台

> **面向开发与 QC Agent 的强制阅读说明**：
> 阶段六包含 **39 个按序递进的超小粒度单职责微切片（`056`–`081b`，含 `056b`、最高优前置切片 `060b`–`060e`、`075b`–`075d`、控制面与 Web UI 高性能底座 `076a`–`076b`、`078a`/`078b`、`079b`、作战中心级决策平台 `080a`–`081b`）**，所有设计分支已通过 `/grill-me`、分布式零信任安全补充、全链路性能审计及可交互原型验证冻结。**最高优先级调度令：`060b` -> `060c` -> `060d`（节点看板双向对话流与跨机器 `TimelineSeq` 恢复）与可并行独立微切片 `060e`（`DecisionCardItem.vue` 自定义回答）为当前 Stage 6 最高优阻塞修复切片，必须在规划或实施 `061` 及后续任何未完成切片之前最先交付！** 为确保自举开发 Agent（含中小上下文编码模型）在有限上下文内高成功率交付，全阶段已被精细拆解为每个仅涉及单一包层或单一组件（约 2～6 个文件）的保姆级微切片。在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写代码之前，**必须完整阅读本总纲及对应编号的分片蓝图（`072`–`079b` 同时对照 [run-ui-dag-and-vars-design.md](./run-ui-dag-and-vars-design.md) 与 [prototypes/run-dag-canvas-prototype.html](./prototypes/run-dag-canvas-prototype.html)；`080a`–`081b` 同时对照 [decision-command-center-design.md](./decision-command-center-design.md) 与 [prototypes/decision-command-center-prototype.html](./prototypes/decision-command-center-prototype.html)）**，严格按文档给定的包路径、接口签名、许可证隔离边界与 Red → Green TDD 用例落地，**严禁自行发明替代架构或跨分片提前实现后续功能**。

---

## 1. `/grill-me` 与零信任安全冻结的 17 条核心设计契约

1. **内建多维资源账本 + 隔离移植 MPL-2.0 `wontonsched`（排除外部 Nomad 与 BUSL 依赖）**：
   - 不引入外部 Nomad 集群，不依赖 BUSL-1.1 许可证的 `hashicorp/nomad`；
   - 保持 `sofa server`（轻量 Actor 控制面）与 `sofa worker`（沙盒算力面，通过 Dapr Service Invocation 点对点派活）分离架构，在 `ProcessRegistryActor("global")` 内将一维并发槽位升级为 **CPU（毫核）、内存（字节）、物理/切分 GPU 卡租约、机器属性与标签** 多维账本；
   - 从 MPL-2.0 许可证的 `openwonton/openwonton` 与 `hashicorp/nomad-device-nvidia` 中剥离纯计算与设备记账逻辑，严格隔离存放于 `internal/third_party/wontonsched/`（保留 `SPDX-License-Identifier: MPL-2.0` 头与目录内独立 `LICENSE` 文件，不影响全仓 MIT 协议）。
2. **Nomad 风格 `sandbox` 资源、设备与约束偏好语法**：
   - `constraint {}`、`affinity {}` 与 `resources { device "<name>" { ... } }` 统一声明在 `sandbox` 块内；
   - `attribute` 直接写纯字符串名称（如 `"os"`、`"arch"`、`"meta.pool"`、`"memory"`、`"model"`，**禁止写 `${...}`** 以免与 `golden` 插值冲突）；
   - 支持操作符：`=`、`!=`、`>`、`>=`、`<`、`<=`（支持数值及 `16g`/`24576m` 容量单位自动按字节比较）、`regexp`、`set_contains`、`version`、`is_set`、`is_not_set`。
3. **未写 `resources` 时“记账有保底，显式才封顶”**：
   - 当 `sandbox` 未显式声明 `cpus` / `memory` 时，调度账本按默认保底值（**`500` 毫核 CPU、`1024 MiB` 内存**）扣减容量防止单机被塞爆，但容器启动参数**不加 `--cpus` / `--memory` 硬上限**（避免编译峰值触发 OOM Exit 137）；仅当 HCL 显式声明了 `cpus` 或 `memory` 时才同时在容器引擎侧施加硬限制。
4. **废除 `qc.sandbox` 与 `merge.target_branch`，单节点单次 Epoch 共享唯一长驻容器**：
   - 从 `qc` 块（及 `dynamic_worker` / `serialized_worker` 的 `qc` 对象）中彻底移除 `sandbox` 字段；从 `merge` 块中彻底移除 `target_branch` 字段（`merge` 恒产出本 Run 独占托管分支 `sofa/work/<run_id>/<merge_key>`，同时废除旧 `ALREADY_MERGED_SHARED_BRANCH` `409` 重跑拦截）；
   - 单个 `worker` 节点在一次 `epoch` 内只拉起**唯一一个长驻节点容器**（一次性只读挂载 `worker.harness` 与 `qc.harness` 两侧插件与技能目录），`Work`、`Gatekeeper` 与 `QC` 全部通过 `exec` 串行进入同一容器执行，100% 保留 Go/Rust/Node/Python 编译缓存；
   - 每轮 `exec` 结束后自动清理残留后台子进程；容器模式下 `Gatekeeper` 与 `QC` 前后同样执行宿主机侧工作区 SHA-256 快照防篡改校验；
   - 单节点账本扣减总额恒等于 `sandbox.resources`（未填取保底）加上可选的 `container_nesting.resources`。
5. **紧凑装箱（`BinPack`）默认打分 + GPU 软保护**：
   - 默认采用 `binpack` 打分（支持 `--scheduler-alg=binpack|spread` 切换），优先填满已在运行的机器以空出整机给大任务；
   - 未请求任何 GPU 设备的纯 CPU 任务在打分时对含健康 GPU 的算力机施加软扣分，优先调度至普通 CPU 机器，仅当普通机器全满时才借用 GPU 机器。
6. **大规格与多卡任务队首单机排空预留（Drain Reservation 防饿死）**：
   - 当 `QUEUED_SLOT` 队首任务因当前碎片化余量不足无法立即分配时，按 FIFO 为其锁定 1 台**总可分配容量可容纳且满足硬约束**的在线机器设为排空预留目标，暂停向该机派发会侵占预留额度的冲突小任务，待存量释放后优先上车（若全集群无任何机器总容量能满足，则不阻塞队列并返回明确容量不足原因）。
7. **双端 `--allow-host-sandbox` 受控开放分布式宿主机模式（含 Apple Silicon Mac）**：
   - `sofa server` 与 `sofa worker` 均新增 `--allow-host-sandbox`（默认 `false`；`sofa server --dev` 下自动为 `true`）；开启后允许 `runtime = "host"` 在受信任分布式节点（如跑原生 Xcode / MLX `apple/gpu` 的 macOS 算力机）上安全调度运行，同时解禁 `runtime = "host"` 声明 `resources`、`constraint` 与 `affinity`。
8. **零 CGo 硬件探测与默认系统保命预留**：
   - 全程保持 `CGO_ENABLED=0` 纯静态编译：用 `runtime.NumCPU()` + `shirou/gopsutil` 采集 CPU/内存，Linux/WSL2 调 `nvidia-smi` 识别物理卡与 MIG 切分实例（支持 `--ignored-gpu-ids`），macOS 调 `sysctl` + `system_profiler` 识别 `apple/gpu`；
   - 默认扣除 `--memory-reserve 1g`（总内存 `< 10g` 时上限为总内存 10%）与 `--cpu-reserve 0` 作为宿主机保命余量。
9. **容器 CDI 启动期强自检 + 心跳期单卡故障摘牌隔离**：
   - Linux/WSL2 探测到可用 NVIDIA GPU 且未传 `--disable-gpu` 时，启动期强制校验容器 CDI 配置（含 `nvidia.com/gpu`），未就绪直接拒绝启动并提示 `sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml`；仅传 `--disable-gpu` 才降级为纯 CPU 节点；
   - 后台每 30 秒复查显卡健康度随 `Heartbeat` 上报，单卡异常仅将该卡标为 `Healthy = false` 停派新活，不中断同机好卡与 CPU 任务。
10. **物理设备透传隔离**：
    - 容器模式逐卡注入 `--device nvidia.com/gpu=<allocated_id>`；Linux `host` 模式向子进程环境注入 `CUDA_VISIBLE_DEVICES=<allocated_ids>`；macOS `host` 模式由账本独占 `apple/gpu`。
11. **实时滚动日志、落盘 JSONL 与失败回报的已知 Secret 出口自动脱敏**：
    - 控制面在派发请求中附带 `ConfigActor` 解析出的 `SecretKeys`（同步涵盖 Git `TokenRef`/`SSHKeyRef` 与模型供应商 API 密钥）；`WorkerDaemon` 按“最长匹配优先”构建脱敏器（过滤 `< 4` 字节短噪声串，衍生 Git Basic Base64 与多行 PEM 私钥编码形式），在发往 `sofa-events` PubSub 前、写入 `.jsonl` 前及回报失败信息前统一替换为 `[redacted]`。
12. **算力机零全局 S3 密钥的预签名 URL 隔离（`PresignedHTTPBlobStore`）**：
    - 控制面基于 `aws-sdk-go-v2/service/s3` 的 `PresignClient` 在下发期预签只读 `GET` URL（`.sofaplan`、`Imports`、检查点快照），并在 `NodeActor.MintScopedBlobURL` 提供强制校验当前有效 `epoch`、严格白名单路径前缀及强绑定 `x-amz-meta-sofa-sha256` 校验头的短效 `PUT`/`GET` 签发能力；独立 `sofa worker` 无需配置任何 `--s3-bucket` 全局账密或 `--blob-dir` 即可安全读写当前任务专属对象，彻底阻断越权遍历与篡改。
13. **三级 `Input Variables` 零线索只写遮盖与离线 `fork` 改参重跑闭环**：
    - `.sofaplan` 归档包自动过滤所有 `*.sofavars` / `*.sofavars.json` 防本地敏感变量泄漏与优先级污染，同时将 `.sofa.hcl` 静态声明的全部已初始化 `module` 子目录打入 `bundle/modules/`；
    - `ConfigActor` 以独立状态键 `vars_store_v1` 管理 `Global -> Namespace -> Run` 三级 HCL 输入变量（与容器 `Env/Secret` 隔离）；凡 `sensitive = true` 的变量保存后实施零前缀、零长度提示的只写遮盖，且其运行期字符串叶子值自动并入 `068` 算力机日志脱敏词表；
    - `POST /api/v1/runs/{run_id}/fork` 基于原包 `bundle/` 与服务端生成的 `fork.auto.sofavars.json` 直接复用 `golden` 原生类型与 `validation` 规则离线重编译派生新 Run（仅继承目标 `Namespace`/`Global` 容器 `Env/Secret`，不拷贝旧 Run 一次性临时 Secret）。
14. **并行 DAG 无极缩放工作台、URL 节点深链与右侧双标签抽屉（方案 A）**：
    - `RunDetailView` 升级为全宽无极缩放混合变换画布（`DagCanvas.vue`：确定性 Sugiyama 分层防重叠布局与 `buildDagGeometryKey` 几何缓存、`v-memo` 平移缩放零 diff、`> 6` 个已完成 `dynamic_worker` 子切片智能复合收拢、固定 `y + 44px` 防甩动动静分层贝塞尔连线、`18%`–`185%` 光标滚轮缩放、`< 46%` 语义 LOD、**可折叠/可拖动标题栏移位/仅绘节点色块的右下角鹰眼缩略图小窗**、因果追光下 `RUNNING`/`WAITING_HUMAN`/`FAILED` 节点永不暗淡、以及按 `nodeAddr` 隔离的有界窗口日志表与 `O(1)` 增量流三栏终端）；
    - `router.ts` 双向绑定 `/runs/{run_id}?node={canonical_addr}` 深链平滑居中聚焦；工作台顶栏左侧整合紧凑 `Pause (Planned / Immediate) / Resume / Delete`，右侧配备按需懒加载的 `Input Variables | Run Outputs` 双标签可折叠抽屉（详见 [run-ui-dag-and-vars-design.md](./run-ui-dag-and-vars-design.md)）；移动端全链路适配 `viewport-fit=cover`、`100dvh`/`16px` 防自动缩放底座、`RunsView` 表格转卡片、`WorkersView` 触屏两段式分段详情条、`DagCanvas` 双指捏合缩放与窄屏 `78dvh` 底部节点抽屉。
15. **受管基线防 GC 锚点分支（`sofa/base`）与基于 Terraform HCL Override 的节点分叉演进（`sofa diverge`）**：
    - `rerun`（纯原地重试，不改配置）与 `fork`（改顶层 `variable` 重编译从头跑新 Run）及 `diverge`（复用原 `.sofaplan`，从上游已就绪的指定节点派生自包含新 Run 并叠加节点级 HCL Override）三者职责严格正交；
    - 节点首次锁定 `BaseSHA` 时同步在远端锚定 `sofa/base/<run>/<node>` 分支防外部 `source` rebase 后 Git GC；`diverge` 支持默认从初始 `BaseSHA` 重跑或 `--from-head` 继承节点最新提交，并将非重跑子图中已完成节点的制品、胜出轮次日志与分支指针完整克隆至新 `run_id`（删除原 Run 后新 Run 仍 100% 独立可用）；
    - Override 遵循 Terraform Override Files 合并语义（CLI 默认 `merge` 且 `qc`/`retry` 按属性合并，Web UI 默认整块 `replace`），注入只读 `self.*` 原属性上下文（动态块敏感属性导出时以 `self.<attr>` 零明文占位），锁定 `upstream`/`depends_on`/`for_each`/`terminate_tool_id`/`artifact` 契约，Web UI 采用按需懒加载的 CodeMirror 6 + `codemirror-lang-hcl`（预置 CSS 变量 `dark/light` 双主题 `Compartment` 架构）。
16. **节点看板双向对话流（`jjc` 卡片聊天模型）、全局 `TimelineSeq` 跨机器穿插恢复、智能唤醒与决策卡自定义回答（`060b`–`060e`，P0 最高优先级）**：
    - 双轨职责解耦：`sofa_checkpoint` 专注代码/制品快照与技术进度摘要；新增非阻塞宿主协议工具 `sofa_post_message` 与人类留言、`request_decision` / `pause_for_human` 问答合并为 `NodeActor` 上共享单调 `TimelineSeq` 的持久化**看板对话流（`Conversation`）**，且 `GateController` 对未回复的人类留言物理拦截 `sofa_complete_work`（强制有问必答）；
    - 跨机器/新 Epoch 恢复时按 `TimelineSeq` 严格穿插渲染历史 Checkpoint 与看板对话（标明恢复工作区水位线，首轮合一投递，彻底消除孤立 Pre-turn 与重复重发原始 `Prompt` 的缺陷），并将生效轮次看板对话只读共享给 QC 审计会话；
    - `WAITING_HUMAN`（非 `trap`）与 `FAILED` 节点收到人类留言时自动递增 `Epoch` 定向唤醒（满血恢复单轮 QC/Gatekeeper/Tool 配额并保留 `QCLedger`，仅唤醒目标节点并将 Run 切回 `RUNNING`）；`Rerun` 修复丢弃 `reason` 缺陷并支持可选 `--clear-chat` / `clear_conversation`；`GET .../logs` 默认按序拼接 `1..CurrentEpoch` 已归档日志避免切换瞬间 `404`，在现有 `NodeInspectorDrawer.vue` 立即落地看板聊天流，并在 `DecisionCardItem.vue` 为非 `trap` 决策卡提供 `Other (Custom answer)` 自定义回答单选项与已答复回显（`060e`）。
17. **作战中心级人工决策平台（Decision Command Center，`080a`–`081b`）**：
    - `sofa_request_decision` 强制要求必填 `context`（触发事实）、受控 5 值 `category` 枚举（宿主 `trap` 固定注入 `release-gate`）与规范化 `tags`（`<= 3`），通过 `DecisionRequest.Scrub` 全字段接入 `068` 脱敏；`NodeActor` 将最高 `256 KiB` 的 `WidgetHTML` 卸载至 `BlobStore`（零 Actor 状态膨胀）并自动注入不含原始 `Prompt` 的客观 `DecisionContextSnapshot`，支持多题多选 `Answers` 与 `<human_decision_response>` 围栏唤醒；
    - 控制面结合 `DependsOn` 与 `ParentDynamicAddr` 动态分片汇聚边客观计算 `P0 / P1 / P2` 爆炸半径，提供真 `O(1)` 独立分享寻址 `GET /api/v1/decisions/{id}?run=&node=` 以及携带 `ArtifactPreviewCSP`（`connect-src 'none'`）+ `Origin-Agent-Cluster: ?1` 的短效 HMAC 票据 `/widget` 零外联端点；
    - `DecisionsView.vue` 重构为「顶部项目/级别/受控标签漏斗 + 左栏 `shallowRef` 紧凑分诊队列（WebSocket 新 `P0` 入列不抢焦点、不丢草稿）+ 右栏单焦点自包含拍板舱（全页最多 `1` 个节流沙盒 `iframe`、`J/K` 切卡、`Submit & Next`、复制决策链接与跳转 DAG 节点）」，并对已抢答/已失效外部分享深链提供 `pinnedCard` 只读归档兜底（详见 [decision-command-center-design.md](./decision-command-center-design.md)）。

---

## 2. 阶段六微切片索引（`056`–`081b`）

| 编号 | 设计文档 | 核心交付物（单切片严格控制在 4～6 个核心文件） | 前置依赖 |
| :--- | :--- | :--- | :--- |
| **056** | [056-remove-qc-sandbox-schema.md](./056-remove-qc-sandbox-schema.md) | 从 `worker.qc`（含列表对象解码）、`.sofaplan` 导出与契约文档中彻底移除 `qc.sandbox` | Stage 5（`055`） |
| **056b** | [056b-remove-merge-target-branch.md](./056b-remove-merge-target-branch.md) | 从 `merge` HCL、`.sofaplan`、`MergeActor` 与 `RunActor` 中彻底移除 `target_branch` 及 `rerun` 共享分支 `409` 拦截 | `056` |
| **057** | [057-shared-epoch-container-and-exec-runner.md](./057-shared-epoch-container-and-exec-runner.md) | 单节点 Epoch 共享唯一长驻容器、`exec` 串行驱动 `Work`/`Gatekeeper`/`QC`、残留进程清理与容器 QC 快照防篡改 | `056` |
| **058** | [058-wontonsched-constraints-and-scoring.md](./058-wontonsched-constraints-and-scoring.md) | `internal/third_party/wontonsched`（MPL-2.0）：`CPUSet`、约束/偏好求值器、容量判定与 `BinPack`/`Spread`/GPU 软保护打分 | Stage 5（可与 `056`–`057` 独立演进） |
| **059** | [059-wontonsched-device-accounter.md](./059-wontonsched-device-accounter.md) | `wontonsched` 设备账本 `DeviceAccounter`：物理卡/MIG 租约防重借、型号/显存过滤打分与坏卡过滤 | `058` |
| **060** | [060-sandbox-resources-devices-constraints-hcl.md](./060-sandbox-resources-devices-constraints-hcl.md) | `sandbox` 新增 `constraint`、`affinity`、`resources.device` HCL 解析校验，并解禁 `runtime = "host"` 声明资源与约束 | `058`, `059` |
| **060f** | [060f-merge-strategy-option.md](./060f-merge-strategy-option.md) | `merge` 块 `strategy` 扩展支持 `"rebase"`（默认）/ `"merge"`（`--no-ff`）/ `"squash"` 三种合入策略及冲突返工闭环 | `056b` |
| **060b** | [060b-session-board-reply-tool-and-timeline-replay.md](./060b-session-board-reply-tool-and-timeline-replay.md) | **[P0 最高优]** `session` 新增 `sofa_post_message` 看板回帖工具、未回复人类留言硬门禁、日志事件与单轮统一时间线重放 | `057`, `068` |
| **060c** | [060c-node-actor-conversation-wakeup-and-recovery.md](./060c-node-actor-conversation-wakeup-and-recovery.md) | **[P0 最高优]** `NodeActor` 全局 `TimelineSeq` 对话持久化、`WAITING_HUMAN`/`FAILED` 留言定向唤醒、`Rerun` 修复与 QC 对话共享 | `060b` |
| **060d** | [060d-server-cli-and-drawer-board-conversation.md](./060d-server-cli-and-drawer-board-conversation.md) | **[P0 最高优]** REST `/messages`、跨 Epoch 拼接与 `?tail_lines=` 倒序窗口、CLI `--clear-chat` 及现有界面无拷贝流缓冲/看板聊天落地 | `060c` |
| **060e** | [060e-webui-decision-card-custom-answer.md](./060e-webui-decision-card-custom-answer.md) | **[P0 最高优]** `DecisionCardItem.vue` 支持非 `trap` 卡片 `Other (Custom answer)` 纯自定义答案提交与 `ANSWERED` 只读回显 | Stage 5（`055`，可与 `060b` 并行） |
| **061** | [061-distributed-host-sandbox-dual-guard.md](./061-distributed-host-sandbox-dual-guard.md) | `sofa server` 与 `sofa worker` 新增 `--allow-host-sandbox` 双端显式门禁与节点能力标签同步 | `060` |
| **062** | [062-host-cpu-memory-probe-and-reserves.md](./062-host-cpu-memory-probe-and-reserves.md) | `internal/sysinfo` 零 CGo CPU/内存探测、`--memory-reserve`（默认 `1g`/10% 封顶）、`--cpu-reserve` 与 `--meta` 标签 | `060` |
| **063** | [063-gpu-device-probe-nvidia-mig-and-apple.md](./063-gpu-device-probe-nvidia-mig-and-apple.md) | 零 CGo 显卡探测：Linux/WSL2 `nvidia-smi`（整卡 + MIG + `--ignored-gpu-ids`）与 macOS `apple/gpu` 解析器 | `062` |
| **064** | [064-cdi-startup-check-and-heartbeat-gpu-health.md](./064-cdi-startup-check-and-heartbeat-gpu-health.md) | `sofa worker` 启动期容器 CDI 强自检（配 `--disable-gpu` 降级）与 30 秒周期显卡健康复查心跳同步 | `063` |
| **065** | [065-device-isolation-cdi-and-host-env.md](./065-device-isolation-cdi-and-host-env.md) | 容器引擎逐卡追加 `--device nvidia.com/gpu=<id>` 与 Linux `host` 引擎注入 `CUDA_VISIBLE_DEVICES` | `057`, `060` |
| **066** | [066-registry-multidim-scheduler-and-drain.md](./066-registry-multidim-scheduler-and-drain.md) | `ProcessRegistryActor` 多维账本（显式 `run_id`/`node_addr` 归属、6 维淘汰漏斗计数、`DEAD` 有界淘汰）与队首预留防饿死 | `059`, `061`, `064`, `065` |
| **067** | [067-workers-api-cli-and-webui-observability.md](./067-workers-api-cli-and-webui-observability.md) | `GET /api/v1/workers`、`sofa workers list` 与 `WorkersView.vue`（比例分段条、斜纹预留水位、阻塞漏斗诊断与同 Run 高亮深链） | `066` |
| **068** | [068-streaming-and-persisted-log-secret-redaction.md](./068-streaming-and-persisted-log-secret-redaction.md) | `ConfigActor` 返回 `SecretKeys`、`internal/redact` 最长匹配优先脱敏器与实时 PubSub/落盘 `.jsonl`/报错回报统一脱敏 | Stage 5（`055`） |
| **069** | [069-s3-presigner-and-scoped-url-minting.md](./069-s3-presigner-and-scoped-url-minting.md) | 控制面 `blob.Presigner`（S3 SigV4 强绑定 `x-amz-meta-sofa-sha256`）、派发期只读预签与 `NodeActor.MintScopedBlobURL` 轮次/前缀守卫 | Stage 5（`055`） |
| **070** | [070-worker-presigned-http-blobstore-and-zero-cred-mode.md](./070-worker-presigned-http-blobstore-and-zero-cred-mode.md) | 算力面 `PresignedHTTPBlobStore`（禁枚举删除、流式验签与自动续签）及 `sofa worker` 零全局凭证启动模式 | `069` |
| **071** | [071-execution-logs-resizable-table-webui.md](./071-execution-logs-resizable-table-webui.md) | ~~WebUI `Execution Logs` 表格重构~~（**已过时 / SUPERSEDED — 跳过**，能力已合并入 `078a`） | Stage 5（`055`） |
| **072** | [072-sofaplan-sofavars-exclusion-and-full-modules.md](./072-sofaplan-sofavars-exclusion-and-full-modules.md) | `.sofaplan` 过滤全部本地 `*.sofavars*` 文件并打包全部 `.sofa.hcl` 静态声明的子模块 | Stage 5（`055`） |
| **073** | [073-planner-scan-variable-schemas.md](./073-planner-scan-variable-schemas.md) | `internal/planner.ScanVariableSchemas` 顶层 `variable` 类型分类与敏感默认值零线索封锁 | `072` |
| **074** | [074-config-actor-tiered-input-vars-store.md](./074-config-actor-tiered-input-vars-store.md) | `ConfigActor` 独立 `vars_store_v1` 三级输入变量存储、防降级守卫与只写遮盖保护 | Stage 5（`055`） |
| **075** | [075-server-vars-and-run-fork-endpoints.md](./075-server-vars-and-run-fork-endpoints.md) | REST `/api/v1/vars`、`/api/v1/runs/{run_id}/vars`（含 `PlanSHA256` 归档缓存）、`/fork` 离线重编译与 `068` 脱敏联动 | `068`, `072`, `073`, `074` |
| **075b** | [075b-base-branch-anchor-and-seeded-run-clone.md](./075b-base-branch-anchor-and-seeded-run-clone.md) | `git.KindBaseBranch`（含单连接多 refspec 批量 `AnchorBranchesAtCommits`）与 `RunActor` / `NodeActor` 自包含 `SeededNodes` 并发克隆 | `056b`, `075` |
| **075c** | [075c-hcl-block-override-merger-and-self-eval.md](./075c-hcl-block-override-merger-and-self-eval.md) | `internal/diverge`：节点 HCL 导出/动态分片 `self.<attr>` 零明文逆向渲染、`hclwrite` Terraform `merge`/`replace` 引擎与契约守卫 | `056`, `056b` |
| **075d** | [075d-server-and-cli-diverge-workflow.md](./075d-server-and-cli-diverge-workflow.md) | REST `/nodes/{node_id}/hcl`（归档缓存）与 `/diverge`（并行拷 Blob + 批量 `git push`）、`RunActor` 覆盖派发及 `sofa diverge` CLI | `061`, `068`, `075b`, `075c` |
| **076a** | [076a-actor-dag-topology-and-state-cache.md](./076a-actor-dag-topology-and-state-cache.md) | `RunActor` 导出 `depends_on`/`parent_dynamic_addr`/`trap_decisions`、`daprhost` 单次读取状态缓存、`ListDecisions` 剪枝与无锁快照 | Stage 5（`055`） |
| **076b** | [076b-server-ws-topic-filter-and-read-perf.md](./076b-server-ws-topic-filter-and-read-perf.md) | REST `/decisions` 活跃剪枝与 `?count_only`、`/nodes/{id}` 自包含决策卡与 `SessionRuntime` 缓存、`/logs?tail_lines=`、WS `?topics=` 防踢断与静态资源缓存压缩 | `076a` |
| **076** | [076-webui-router-deeplink-and-dag-layout-engine.md](./076-webui-router-deeplink-and-dag-layout-engine.md) | 前端 `router.ts` `?node=` 深链双向同步与纯函数分层防重叠布局引擎 `dagLayout.ts`（含 `buildDagGeometryKey` 与 `O(V+E)` 邻接表） | `076a` |
| **077** | [077-webui-dag-infinite-canvas-and-minimap.md](./077-webui-dag-infinite-canvas-and-minimap.md) | `DagCanvas.vue` 无极缩放画布、`v-memo`/几何缓存、动静分层有向边、可折叠可拖动鹰眼小窗、LOD 与因果追光 | `076` |
| **078a** | [078a-webui-log-table-and-node-inline-panel.md](./078a-webui-log-table-and-node-inline-panel.md) | `LogTable.vue` 有界窗口化日志表、`O(1)` 分片流聚合、大文本制品流式截断与零全表扫描 `NodeInlinePanel.vue` | `060d`, `076b`, `077` |
| **078b** | [078b-webui-run-workspace-and-active-beacons.md](./078b-webui-run-workspace-and-active-beacons.md) | `App.vue`/`DecisionsView.vue` 话题过滤重连与路由懒加载、`RunDetailView.vue` `shallowRef`/微任务无拷贝分桶与方案 A 工作台 | `076b`, `077`, `078a` |
| **079** | [079-webui-vars-outputs-drawer-and-fork-flow.md](./079-webui-vars-outputs-drawer-and-fork-flow.md) | `RunSideDrawer.vue` 右侧按需懒加载 `Input Variables \| Run Outputs` 双标签抽屉、零线索遮盖与一键 `fork` 闭环 | `075`, `078b` |
| **079b** | [079b-webui-node-diverge-hcl-editor-modal.md](./079b-webui-node-diverge-hcl-editor-modal.md) | `NodeDivergeModal.vue` 懒加载 CodeMirror 6（`codemirror-lang-hcl` + CSS 变量 `dark/light` 主题层 + 自动补全 + `422` 标红）与血缘徽标 | `075d`, `078a`, `078b`, `079` |
| **080a** | [080a-decision-protocol-tags-context-and-snapshot.md](./080a-decision-protocol-tags-context-and-snapshot.md) | `sofa_request_decision` 受控 `category`/`tags`/必填 `context`/全字段 `068` 脱敏、`WidgetHTML` Blob 卸载、客观微快照与多题围栏唤醒 | `060c`, `068` |
| **080b** | [080b-server-decision-blast-radius-and-deeplink-api.md](./080b-server-decision-blast-radius-and-deeplink-api.md) | 修复 `/respond` 透传 `answers`、含 `ParentDynamicAddr` 的 `P0/P1/P2` 爆炸半径定级、真 `O(1)` 单卡深链查询与 HMAC 票据 `ArtifactPreviewCSP` `/widget` 端点 | `076a`, `076b`, `080a` |
| **081a** | [081a-webui-decision-card-brief-widget-and-forms.md](./081a-webui-decision-card-brief-widget-and-forms.md) | `DecisionCardItem.vue` 现场简报、票据零外联按需/休眠沙盒 `iframe`（含 resize 节流与越权拦截）、多选多题表单、`option_hints` 与快车道 | `060e`, `080b` |
| **081b** | [081b-webui-decision-command-center-and-deeplink.md](./081b-webui-decision-command-center-and-deeplink.md) | `router.ts` `/decisions/{id}?run=&node=` 深链与 `DecisionsView.vue` 左队列右单舱作战分诊台（防抢焦点、`J/K`、`Submit & Next`、`pinnedCard` 兜底） | `076`, `078b`, `081a` |
