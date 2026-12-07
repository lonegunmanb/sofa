# 分片 126：`internal/specgen` TLA+ 生成器、容器化官方 TLC 执行器与负向对照门禁

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §3.3、§5。
> **前置依赖**：`124`（`specgen.ActorSpecIR`）。

---

## 1. 目标与严格边界

本分片完成单 Actor 形式化验证闭环的另一翼：
1. **`internal/specgen/gen_tla.go`**：从与分片 `125` **完全同一份 `ActorSpecIR`** 生成标准 TLA+ 模型 `<Module>.tla` 与模型检验配置 `<Module>.cfg`，并接入 `cmd/sofa-spec-gen --tla-out <prefix>`。
2. **容器化无头官方 TLC 执行器（`internal/tlcrunner` + `scripts/verify-tla.*`）**：本地无需安装 Java，自动通过 `podman` 或 `docker` 启动 `eclipse-temurin:21-jre-alpine` 挂载 `tools/tla/tla2tools.jar` 执行官方 `tlc2.TLC`；所有调用容器 TLC 的 Go 测试一律带 `//go:build formal` 标签，确保日常 `go test ./...` 零外部依赖、毫秒级跑完！
3. **必做负向对照测试（Negative Control）**：在 `formal` 测试中证明故意删掉世代守卫（`rem.Epoch == ctrl.Epoch`）的坏规格生成的 `.tla` 必定被 TLC 抓出脑裂反例并以非零退出码拦截。

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `internal/specgen/gen_tla.go` | `specgen` | 从 `ActorSpecIR` 生成 `<Module>.tla` 与 `<Module>.cfg`（纯 Go 字符串/AST 渲染，零外部进程） |
| Create | `internal/specgen/gen_tla_test.go` | `specgen_test` | Tier 1 纯单元测试（无 `formal` 标签）：校验生成的 `.tla`/`.cfg` 语法结构、`EXCEPT`、`UNCHANGED`、`SingleFlight` PC 拆分与 `WF_vars` |
| Create | `internal/tlcrunner/runner.go` | `tlcrunner` | 查找 `podman`/`docker`、校验 `tools/tla/tla2tools.jar` SHA-256、运行容器化 `tlc2.TLC` 并解析状态数与反例输出 |
| Create | `internal/specgen/formal_negative_control_test.go` | `specgen_test` | **首行必须写 `//go:build formal`**：正例全绿检验 + 故意漏守卫的负向对照拦截测试 |
| Create | `scripts/fetch-tla2tools.ps1`、`scripts/fetch-tla2tools.sh` | 脚本 | 按固定版本号（如 TLA+ `v1.8.0` 官方 GitHub Release）下载并校验 `tools/tla/tla2tools.jar` SHA-256（将 `tools/tla/*.jar` 加入 `.gitignore` 避免二进制大文件入库） |
| Create | `scripts/verify-tla.ps1`、`scripts/verify-tla.sh` | 脚本 | 本地与 CI 一键容器化运行 TLC 检验 `verification/tla/generated/*.tla` |
| Modify | `cmd/sofa-spec-gen/main.go`、`.gitignore` | — | 接入 `--tla-out <path_prefix>` 写出 `<prefix>.tla` 与 `<prefix>.cfg`；忽略 `tools/tla/*.jar` 与 TLC 临时目录 `states/` |

---

## 3. 保姆级实现细则

### 3.1 生成的 `<Module>.tla` 精确结构（`gen_tla.go`）

生成的 `.tla` 模块必须包含以下 7 个标准段落：

1. **模块头与有界辅助算子**：
   ```tla
   ---- MODULE <ModuleName> ----
   EXTENDS Naturals, Integers, Sequences, FiniteSets, TLC

   BoundedSeq(S, maxLen) == UNION {[1..n -> S] : n \in 0..maxLen}
   SeqRemoveItem(seq, x) == SelectSeq(seq, LAMBDA e : e # x)
   SeqContains(seq, x)   == \E i \in 1..Len(seq) : seq[i] = x
   ```
2. **常量与顶层状态变量**：
   - 输出所有 `//tla:model_set` 与顶层整数 `const` 为 `CONSTANTS ...`；
   - 输出 `VARIABLES state, outbox, network, reminders`（若存在 `s.SingleFlight()` 多阶段动作 `<Act>`，额外生成 `sf_<act>_pc` 及跨阶段绑定主键变量 `sf_<act>_arg`，归入 `vars == <<state, outbox, network, reminders, ...>>`）。
3. **`TypeOK` 类型不变量（自动生成并加入 `.cfg` 的 `INVARIANT TypeOK`！）**：
   - 根据每个 `*Ctrl` 字段的 `tla:"domain=..."` 自动生成 `state.<field> \in <domain>`（有界序列生成 `state.<q> \in BoundedSeq(<elemDomain>, <maxLen>)`），能第一时间抓出越界算术 Bug（例如 `UsedSlots - 1` 变成 `-1` 不属于 `0..MaxSlots`！）。
4. **`Init` 初始谓词**：
   - `state = [f1 |-> <init1>, f2 |-> <init2>, ...]`、`outbox = <<>>`、`network = {}`、`reminders = {}`（及 `sf_<act>_pc = "IDLE"`）。
5. **自动推导 `EXCEPT` 与 `UNCHANGED` 的动作生成算法（严禁漏写任何变量导致 TLC 报 `variable X is not assigned`！）**：
   - 维护固定全集 `allTopVars := []string{"state", "outbox", "network", "reminders", ...}`；
   - 对每个子动作分支（例如 `OnAcquire_Granted(m)`）：
     - 前置合取项：`/\\ <Require_tla>` + `/\\ <BranchRequire_tla>`；
     - 若修改了任何 `ctrl` 字段：生成 `state' = [state EXCEPT !.f1 = <expr1>, !.f2 = <expr2>]`，并标记 `"state"` 已赋值；若未修改任何 `ctrl` 字段，则 `"state"` 归入 `unchangedVars`！
     - 若调用了 `s.Emit(...)`：要求 `Len(outbox) < MaxOutboxMsgs`，生成 `outbox' = Append(outbox, [...])`，标记 `"outbox"` 已赋值；
     - 若调用了 `s.ScheduleReminder` / `s.CancelReminder`：更新集合 `reminders' = (reminders \ {r \in reminders : r.name = "X"}) \cup {[name |-> "X", ...]}`；
     - 收集所有未标记赋值的顶层变量，在动作末尾生成一行 `/\\ UNCHANGED <<v1, v2, ...>>`！
6. **`s.SingleFlight()` 跨切点动作在 TLA+ 中的拆分规则**：
   - `Stage 0`（从 `"IDLE"` 启动到第 1 个 `Effects` 调用前）：前置条件 `sf_pc = "IDLE" /\ <Require>`，若有脏修改则更新 `state'`，并将 `sf_pc' = "WAIT_1"`、绑定主键存入 `sf_arg'`；
   - `Stage 1`（`Effects` 返回枚举常量 `C_i`）：为 `Effects` 返回枚举的每个常量生成非确定性并列分支 `Act_Stage1_C1 \/ Act_Stage1_C2`（模拟外部世界可能返回成功或失败！），前置条件 `sf_pc = "WAIT_1"`，直接读取**当前** `state`（这正是松锁期间可能已被并发 `Cancel` 改过的状态！），执行后续分支直至 `sf_pc' = "IDLE"`。
7. **环境动作、公平性与 `.cfg` 文件**：
   - 自动合成 `FlushOutbox`（当 `Len(outbox) > 0 /\ Cardinality(network) < MaxNetworkMsgs` 时，将 `Head(outbox)` 并入集合 `network` 并 `outbox' = Tail(outbox)`，使 `network` 作为无序 Set 天然覆盖乱序与重复投递！）；
   - 为每个外部请求类型 `<Req>` 合成有界非确定性调用 `\E req \in <ReqDomain> : On<Action>(req)`；
   - 若规格定义了 `Live_*` 活性函数：生成 `Spec == Init /\ [][Next]_vars /\ WF_vars(InternalProgress)`（对内部消费、Reminder 触发、`SingleFlight` 推进与 `FlushOutbox` 施加弱公平性，不对外部故障注入加公平性！），并在 `.cfg` 中使用 `SPECIFICATION Spec` + `PROPERTY Live_<Name>`；若无 `Live_*` 则使用 `INIT Init` + `NEXT Next`。

### 3.2 容器化 TLC 执行器（`internal/tlcrunner/runner.go`）

```go
type Result struct {
    ExitCode       int
    DistinctStates int64
    Stdout         string
    Stderr         string
}

func RunTLC(ctx context.Context, tlaFile, cfgFile string) (Result, error)
```
- **容器命令构造**：
  1. 优先查找 `podman`，不存在则查找 `docker`（均不存在时返回明确错误指引）；
  2. 挂载宿主机 `tools/tla/tla2tools.jar` 到 `/opt/tla/tla2tools.jar:ro`，挂载 `.tla` 所在目录到 `/work:ro`，容器内工作目录设为 `/tmp/tlc-work`（把 TLC 产生的临时 `states/` 留在容器内存/临时目录，绝不污染宿主机 Git 工作区！）；
  3. 执行镜像 `eclipse-temurin:21-jre-alpine`，参数：
     `java -XX:+UseParallelGC -cp /opt/tla/tla2tools.jar tlc2.TLC -deadlock -cleanup -workers auto -metadir /tmp/tlc-states -config /work/<base>.cfg /work/<base>.tla`。

---

## 4. 下游 Agent 防踩坑清单

1. **TLA+ 语法细节防错**：
   - TLA+ 不等于号是 `#`（或 `/=`），**绝对不是 `!=`**！取反是 `~`，合取是 `/\`，析取是 `\/`，赋值是 `=`（在 `Init` 中）或 `x' = ...`（在动作中）！
   - TLA+ 标识符不能含下划线开头，结构体字段转 TLA+ 记录键名统一转为 `lower_snake_case`；
   - `.cfg` 中对称模型集（如 `Workers = {w1, w2}`）声明为 `CONSTANTS w1 = w1  w2 = w2  Workers = {w1, w2}`（Model Values）。
2. **`formal` 构建标签隔离红线**：`formal_negative_control_test.go` 文件第一行必须是 `//go:build formal`（空一行再写 `package specgen_test`），确保无容器环境跑 `go test ./...` 绝对不调 `podman`/`docker`！

---

## 5. 必测 TDD 用例与验收门禁命令

1. **Tier 1 纯 Go 单测（`gen_tla_test.go`，日常必跑）**：
   - `TestGenTLA_ValidLeaseSpecStructure`：验证生成的 `.tla` 含 `TypeOK`、完整 `UNCHANGED`、无 `!=`/`&&`/`||` 等 Go 残留运算符；
   - `TestGenTLA_SingleFlightEffectsSplitsIntoPCStages`：验证含 `s.SingleFlight()` + `Effects` 的动作正确拆出 `IDLE -> WAIT_1 -> IDLE` 子动作；
   - `TestGenTLA_LivenessGeneratesWeakFairnessSpec`：验证含 `Live_*` 时自动生成 `WF_vars` 与 `.cfg` `PROPERTY`。
2. **Formal 容器化 TLC 检验单测（`formal_negative_control_test.go`，`//go:build formal`）**：
   - `TestFormal_PositiveLeaseSpecPassesTLC`：正例规格跑通容器化 TLC，`ExitCode == 0` 且 `DistinctStates > 0`；
   - **`TestFormal_NegativeControlMissingEpochGuardCaughtByTLC`（硬性必做！）**：构造一份故意去掉 `OnReminder_LeaseTTL` 中 `rem.Epoch == ctrl.Epoch` 守卫并带防脑裂不变量的坏规格 → 生成 `.tla` → 调 `tlcrunner.RunTLC` → **断言 `ExitCode != 0` 且输出包含 `"Error: Invariant"` 反例轨迹**！

```powershell
# 日常零依赖快速门禁（必须秒级全绿）
gofmt -w ./internal/specgen ./internal/tlcrunner ./cmd/sofa-spec-gen
go vet ./internal/specgen/... ./internal/tlcrunner/... ./cmd/sofa-spec-gen/...
go test -v ./internal/specgen/... ./internal/tlcrunner/... ./cmd/sofa-spec-gen/... -count=1
go test ./... -count=1

# 容器化形式化验证门禁（需本地已拉取 tla2tools.jar 且运行 Podman/Docker）
powershell -ExecutionPolicy Bypass -File ./scripts/fetch-tla2tools.ps1
go test -v -tags formal ./internal/specgen/... -count=1
```
