# 分片 282：`nib/specgen` 组合模板去 `MergeActor` 硬编码泛化与可扩展模式注册

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2、§7）。
> **所属阶段**：Stage 17 Track A（`nib` 去 `sofa` 领域化清理 —— 供 `nerv`/`sofa`/`r42` 共用双代码生成工具链）
> **前置依赖**：无。
> **工作量预算**：`C=3, B=1, L=3 (nib/specgen/{compose.go(571), gen_compose.go(1108), gen_compose_template.go(1168)} ≈ 2,847 LOC), S=2, G=2 (verify-tla.sh + proofs.lock.json 回归校验) => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **彻底消除 `nib/specgen` 中的 `"MergeActor"` / `"merge_registry"` / `"MergeRegistryCluster"` / `"merge_outbox"` / `"MergeResult"` / 12 个 `Merge*` TLA+ 操作符硬编码，升级为 `%PLACEHOLDER%` 角色参数化的 `owner_registry` 通用模式**（注：本片以 `ComposePatternSpec` + `RegisterComposePattern` + `$owner` 占位符落地总体设计 §2 中的可扩展组合设计）：
     - 在 `nib/specgen/gen_compose.go` 中将 `ComposePatternMergeRegistry = "merge_registry"` 替换为领域中立的 **`ComposePatternOwnerRegistry = "owner_registry"`**，移除 `composePatternNames` 中硬编码的 `"MergeRegistryCluster": ComposePatternMergeRegistry`（仅保留 `nib` 自身三大核心集群模式：`TaskRegistryCluster`、`ControllerTask`、`TaskWorkerCluster`），并同步更新 `compose.go:47` 及 `gen_compose.go:14, 378, 384` 的注释与报错文案；
     - 在 `nib/specgen/gen_compose_template.go`（使用既有 `strings.NewReplacer` `%PLACEHOLDER%` 机制，**严禁引入 `text/template` `{{...}}`**）中：
       - 将 `L11, L26, L179` 的 `MergeActor` / `merge-result` 替换为 `%OWNER_ACTOR%` / `%RESULT_OP%`；
       - 将 `L177-317` 的全部 **12 个 `Merge*` TLA+ 动作名**（`MergeTryDispatch`、`MergeLaunchAccepted`、`MergeLaunchRejected`、`MergeClaimSaturated`、`MergeCompleteCandidate`、`MergeReleaseResponse`、`MergeReleaseFailed`、`MergeRetryPendingReleases`、`MergeSuspectResponse`、`MergeConsumeNotice`、`MergeConsumeNoticeInFlight`、`MergeSettleAckOutbox`）全部替换为 `%OWNER_PREFIX%TryDispatch` 等占位符；
       - 为 `ComposePatternOwnerRegistry` 设置 100% 领域中立默认值：`OwnerOutbox: "owner_outbox"`、`ResultOp: "OwnerResult"`、`OwnerPrefix: "Owner"`；
     - **精确 `$owner` 参与者角色解析算法**：将 `compose.go:108-113`（`composeRequiredOutbox.To`）与 `gen_compose.go:159-184`（`requiredDirections`）中的 `"MergeActor"` 替换为哨兵角色 `composeRoleOwner = "$owner"`：
       1. 收集模式中除 `$owner` 外引用的全部固定参与者名集合 `fixedPeers`（对 `owner_registry` 为 `{"ProcessRegistryActor"}`）；
       2. 校验每个 `fixedPeer` 均存在于 `t.Participants`（缺失则 fail-closed 报错）；
       3. 计算候选集合 `candidates = Participants \ fixedPeers`；
       4. 若显式提供 `Owner != ""`，校验 `Owner ∈ candidates`（传入未知 Actor 或 `fixedPeer` 如 `"ProcessRegistryActor"` 一律 fail-closed 拒绝）；否则要求 `len(candidates) == 1`（`0` 或 `> 1` 均 fail-closed 拒绝）；
     - **指令扩展、防 TLA+ 注入与 `templateSymbols` 冲突关闭**：
       - 在 `ComposeUnit` 与 `ComposeTopology` 新增 `Owner`、`OwnerOutbox`、`ResultOp`、`OwnerPrefix`（均带 `json:"...,omitempty"` tag）；
       - `nib/specgen/compose.go` 同时支持中性指令前缀 `//nib:compose` 与历史兼容前缀 `//sofa:compose`（同文件同时出现多个 compose 指令时 fail-closed 拒绝；缺失时报错文案保留 `"no //sofa:compose directive (or //nib:compose) found"` 以兼容 `internal/specgen/gen_compose_test.go:282`）；显式白名单允许的指令键（`name`, `pattern`, `specs`, `owner`, `owner_outbox`, `result_op`, `owner_prefix`），拒绝未知键；当所选模式模板不含对应占位符时拒绝传入 `owner_outbox` / `result_op` / `owner_prefix`；
       - 严格防注入与防遮蔽校验：`owner_outbox` 与 `owner_prefix` 必须匹配 `tlaIdentifier` 且不在 `tlaModuleKeywords` 中（`owner_outbox` 还须满足 `!= t.Name` 且 `!= registryOutbox`）；`result_op` 必须匹配 `tlaIdentifier`（彻底杜绝引号/换行 TLA+ 注入）；在 `gen_compose.go:467-487` 计算 `templateSymbols`（供 `validateProjectionSymbols` 与 `validateClock` 检查）时**先完成 `%OWNER_OUTBOX%` / `%REGISTRY_OUTBOX%` / `%OWNER_PREFIX%` 标识符占位符替换再提取符号**，防止 `//tla:bound` 或 `//tla:model_set` 与解析后的状态变量/动作名冲突；
     - 更新 `contracts/actors/merge_registry_compose.go` 与 `nib/specgen/testdata/merge_registry/merge_registry_compose.go` 顶部显式声明 `pattern=owner_registry owner_outbox=merge_outbox result_op=MergeResult owner_prefix=Merge`，确保生成的 **`verification/tla/generated/MergeRegistryCluster.tla`、`nib/specgen/testdata/merge_registry/MergeRegistryCluster.tla` 黄金文件与 `proofs.lock.json` 保持逐字节完全一致**；同步清理 `nib/specgen/gen_go.go:109-110` 与 `nib/specgen/ir.go:474` 注释。
  2. **导出可扩展组合模式注册 API（支持 `nerv` 等多 Actor 自定义集群）**：
     - 在 `nib/specgen/gen_compose.go` 导出以下精确类型与并发安全注册函数（取代私有 `composePatternSpec`/`composeEdge`/`composeClockPolicy`）：
       ```go
       type ComposeEdge struct { From, To string }
       type ComposeClockPolicy int
       const (
           ComposeClockForbidden ComposeClockPolicy = iota
           ComposeClockRequired
       )
       type ComposePatternSpec struct {
           Template           string
           ParticipantCount   int // <=0 时默认 2，支持 nerv 等 >=3 Actor 集群
           OwnerActorDefault  string
           OwnerPrefix        string
           OwnerOutbox        string
           RegistryOutbox     string
           ResultOp           string
           NoticeOp           string
           RequiredOps        []string
           AllowedOps         []string
           RequiredDirections map[string]ComposeEdge
           TransientPolicy    map[string]bool
           RequiredReplies    map[string][]string
           RequiredSets       []string
           ExactSets          map[string][]string
           RequiredBounds     []string
           RequiresTickets    bool
           RequiresTicketSet  bool
           RequiredOutbox     *ComposeOutbox
           ExactOutbox        bool
           ClockPolicy        ComposeClockPolicy
           Invariants         []string
           Properties         []string
       }
       func RegisterComposePattern(pattern ComposePattern, spec ComposePatternSpec) error
       ```
     - **`RegisterComposePattern` 强校验与并发安全**：
       - 校验 `pattern` 匹配 `^[a-z][a-z0-9_]*$`、`Template != ""`、`ClockPolicy` 合法、`RequiredOps ⊆ AllowedOps`（`AllowedOps` 为空默认等于 `RequiredOps`）、`RequiredDirections` 覆盖每项 `AllowedOps`；
       - 同时拒绝覆盖内置模式与已注册的自定义模式；写入前**深拷贝**所有 slice/map/`*ComposeOutbox` 防止调用方后续修改引发数据竞争；
       - 全部 4 处 `composePatternSpecs` 读路径（`GenerateCompose:323`、`Topology:344`、`resolveComposePattern:376`、`validate:391`）统一通过 `sync.RWMutex` 封装函数加锁读取并检查 `ok`；`validate`（`L395`）改按 `expectedCount := spec.ParticipantCount; if expectedCount <= 0 { expectedCount = 2 }` 校验参与者数量；报错列举支持模式时按字典序稳定排序。
  3. **黄金文件、多包单测与 TLA+ 锁闭环验收**：
     - 更新 `nib/specgen/gen_compose_test.go`：保留 `TestGenerateCompose_MergeRegistryClusterGolden` 逐字节校验（断言无残余 `%`），新增自定义 `OrderOwnerActor` 走 `pattern=owner_registry`（使用中性默认 `owner_outbox`/`OwnerResult`/`Owner*`）、`//nib:compose`、TLA+ 标识符注入/符号冲突拦截、`$owner` 歧义/非法覆盖拒绝，以及 `RegisterComposePattern`（含 `ParticipantCount: 3`、重复注册拦截、`t.Parallel()` 唯一模式名隔离）单测；
     - 验证 `internal/specgen/gen_compose_test.go` 与 `cmd/sofa-spec-gen/main_test.go`（含 `TestCommittedLedgerCoversTheComposeModel`）全绿，确认 `bash scripts/verify-tla.sh` 默认 `--check-lock` 零漂移通过（若确有 `.tla` 变更则通过 `bash scripts/verify-tla.sh --update-lock` 刷新后再跑 `bash scripts/verify-tla.sh` 复核）。
- **严禁触碰的禁区**：
  - 严禁在本片改动 `nib/specgen` 的单 Actor AST 校验规则 `[SPEC001]`–`[SPEC007]` 或 Go `*_actor.gen.go` 生成格式；
  - 严禁触碰 `TaskRegistryCluster`、`ControllerTask`、`TaskWorkerCluster` 的状态机语义；
  - 严禁手改 `verification/tla/generated/*.{tla,cfg}` 或 `proofs.lock.json`；严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/specgen/compose.go` | 移除 `composeRequiredOutbox` 的 `"MergeActor"` 硬编码并清理 `L47` 注释；支持 `//nib:compose` 双前缀、键白名单与 `Owner`/`OwnerOutbox`/`ResultOp`/`OwnerPrefix` 解析 |
| Modify | `nib/specgen/gen_compose.go` | `ComposePatternOwnerRegistry` + `$owner` 算法 + 标识符/符号遮蔽校验；导出 `ComposePatternSpec`/`ComposeEdge`/`ComposeClockPolicy`/`RegisterComposePattern` 及 `RWMutex` 全读路径保护 |
| Modify | `nib/specgen/gen_compose_template.go` | 将 `MergeActor`、`merge-result` 与 12 个 `Merge*` 动作名全部替换为 `%OWNER_ACTOR%`/`%RESULT_OP%`/`%OWNER_PREFIX%` |
| Modify | `nib/specgen/gen_go.go` | 清理 `L109-110` 注释中的 `MergeActor` / `merge_actor.gen.go` 示例名改为中性 `OrderActor` |
| Modify | `nib/specgen/ir.go` | 清理 `L474` 注释中的 `MergeActor` 示例名改为中性表述 |
| Modify | `contracts/actors/merge_registry_compose.go` | 显式声明 `pattern=owner_registry owner_outbox=merge_outbox result_op=MergeResult owner_prefix=Merge`（保持生成 `.tla` 逐字节不变） |
| Modify | `nib/specgen/testdata/merge_registry/merge_registry_compose.go` | 同步声明 `pattern=owner_registry owner_outbox=merge_outbox result_op=MergeResult owner_prefix=Merge` |
| Modify | `nib/specgen/gen_compose_test.go` | 适配 `owner_registry` 并新增 `OrderOwnerActor`、`//nib:compose`、注入/遮蔽拒绝、`$owner` 异常及 `RegisterComposePattern`（含 3-Actor 集群）单测 |

---

## 3. 实施要点与验收门禁

1. **复杂度与并发确定性**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`RegisterComposePattern` 深拷贝入参、禁止覆盖内置与已注册模式、`RWMutex` 覆盖所有读写路径；生成 `.tla` 严禁残留 `%` 占位符。
2. **残留审计**：完成后 `nib/specgen/*.go`（非测试）中 `MergeActor`、`ComposePatternMergeRegistry`、`"merge_registry"`、`"MergeRegistryCluster"`、`"merge_outbox"`、`"MergeResult"`、`MergeTryDispatch` 命中数均为 **`0`**。
3. **验收命令**：
   - `go test -race ./nib/specgen/... ./internal/specgen/... ./cmd/sofa-spec-gen/...`
   - `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB bash scripts/verify-tla.sh`（默认 `--check-lock` 验证 `MergeRegistryCluster.tla` 与 `proofs.lock.json` 零漂移）
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
