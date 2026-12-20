# 分片 255：工具链与 CI 发现范围扩展（`hookspurity`、`sofa-spec-gen`、`verify-tla` 与质量门禁覆盖 `nib/worker` & `nib/contracts/*`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md)（尤其是 §4.1）。
> **所属阶段**：阶段 B（工具链小步扩展 & `TaskWorker` 接单/Fencing/去重纯状态机）
> **前置依赖**：无。
> **工作量预算**：`C=3, B=3, L=1 (≈1,221 LOC core Go tooling: analyzer.go 600 + main.go 621 + surgical script/CI edits), S=1, G=0 => SWU=8`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在不改动任何业务 Actor/Worker 运行时行为、不改动任何 TLA+ 模型或 `proofs.lock.json` 的前提下，先铺平 Stage 15 后续分片（`256`–`263`）所需的 5 处工具链、脚本与 CI 发现盲区：
  1. **`hookspurity` 纯度门禁扩域**：将 `"/nib/worker/"` 加入 `targetDomainScopes`（使 `nib/worker/**/domain` 自动受 `HP001`–`HP005` 门禁保护），并将 `"github.com/lonegunmanb/sofa/nib/turnrt"` 加入 `forbiddenImportPrefixes`（杜绝纯域包直接耦合内存状态机运行时）；
  2. **`cmd/sofa-spec-gen` 自动发现与防漂移扫描扩域**：
     - `discoverContracts` 从硬编码扫描 `nib/contracts/turngate` 升级为按字节序（`sort.Strings`）确定性扫描 `contracts/actors` 与 `nib/contracts/*` 下所有一级子目录（统一跳过 `.` 开头、`_` 开头与 `testdata` 三类目录）；
     - `scanGeneratedPackages` 的 `roots` 列表新增 `nib/worker/gen`（使 `--check-lock` 能自动检测 `nib/worker/gen/workerstate/*.gen.go` 漂移并将其纳入增量触发图）；
  3. **`scripts/verify-tla.sh` 与 `scripts/verify-tla.ps1` 三方过滤/排序 100% 对齐**：
     - 两个脚本均按与 `discoverContracts` 完全一致的三规则过滤（跳过 `.` 开头、`_` 开头、`testdata` 目录）与 ASCII/Ordinal 排序自动发现 `contracts/actors/*_{spec,compose}.go` 与 `nib/contracts/*/*_{spec,compose}.go`；
     - 两个脚本均补跑 `go test -tags formal ./verification/tla/... -run TestFormal -count=1 -v -timeout 180m`（与 `.github/workflows/formal-actor-specs.yml:133` 100% 对齐）；
     - 补齐 `scripts/verify-tla.ps1` 的 host `java` fallback 检测、`-timeout 180m` 及 `$Force/$All` 时用 `try/finally` 透传并恢复 `SOFA_TLA_FORCE=1`；
  4. **CI 与质量脚本路径对齐**：
     - `.github/workflows/formal-actor-specs.yml` 在 `push.paths` 与 `pull_request.paths` 两处均追加 `'nib/worker/**'`；
     - `scripts/check-go-quality.go` 的 `computeScope` 增加 `strings.HasPrefix(f, "nib/contracts/")` 分支，自动拉起 `nib/specgen`、`internal/specgen` 与 `cmd/sofa-spec-gen` 增量测试。
- **严禁触碰的禁区**：
  - 严禁创建 `nib/contracts/workerstate/` 或 `nib/worker/gen/` 生产代码（分别属于分片 `256` 与 `257`）；
  - 严禁修改任何既有 `*_spec.go`、`*_compose.go`、`*.gen.go` 或 `verification/tla/generated/proofs.lock.json`；
  - 严禁放宽 `hookspurity` 的任何既有规则或修改 `nibboundary`；
  - 严禁让 `discoverContracts` / `verify-tla.{sh,ps1}` 扫描 `testdata/`、`.` 开头或 `_` 开头目录；
  - 严禁改变 `scripts/verify-tla.{sh,ps1}` 的默认 `--check-lock`（非 `--force`）语义。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `tools/linters/hookspurity/analyzer.go` | `targetDomainScopes` 追加 `"/nib/worker/"`；`forbiddenImportPrefixes` 追加 `"github.com/lonegunmanb/sofa/nib/turnrt"`；更新 `Analyzer.Doc` 注释 |
| Modify | `tools/linters/hookspurity/analyzer_test.go` | 沿用内存 `runScratchAt`（**不新增 `testdata/` 目录**）新增 `/nib/worker/*/domain` 的 `HP001`–`HP005` 及近邻路径放行单测，并在 `TestHooksPurity_ImportMatrices` 追加 `nib/turnrt` 矩阵条目 |
| Modify | `cmd/sofa-spec-gen/main.go` | `discoverContracts` 扫描 `contracts/actors` 与 `nib/contracts/*`（排除 `.` / `_` 前缀与 `testdata`）；`scanGeneratedPackages` 的 `roots` 追加 `nib/worker/gen` |
| Modify | `cmd/sofa-spec-gen/main_test.go` | 新增 `discoverContracts` 多子目录发现/排除规则/容错测试，及基于真实 `nib/specgen/testdata/memoryvalid` 夹具的 `nib/worker/gen/memoryvalid` 发现、冲突拒止与篡改漂移检测测试 |
| Modify | `scripts/verify-tla.sh` | 更新第 102–103 行发现逻辑（`LC_ALL=C` + 跳过 `testdata`/`.`/`_` 目录）；更新第 9–10/15–16/105 行注释文案；末尾补跑 `./verification/tla/...` |
| Modify | `scripts/verify-tla.ps1` | 更新第 41–44 行补 `java` fallback；更新第 51–53 行发现逻辑（显式过滤 `.`/`_`/`testdata` + `-File` + Ordinal 排序）；末尾补 `./verification/tla/...`、`-timeout 180m` 与 `try/finally` `SOFA_TLA_FORCE` 透传 |
| Modify | `.github/workflows/formal-actor-specs.yml` | 在第 36 行（`push.paths`）与第 64 行（`pull_request.paths`）紧邻 `'nib/turnrt/**'` 下方分别追加 `'nib/worker/**'` |
| Modify | `scripts/check-go-quality.go` | 第 516 行 `case strings.HasPrefix(f, "contracts/"):` 扩展为 `case strings.HasPrefix(f, "contracts/") || strings.HasPrefix(f, "nib/contracts/"):` |

---

## 3. 保姆级实施步骤与精确契约

### 步骤 3.1：`tools/linters/hookspurity/analyzer.go`

1. 更新 `Analyzer.Doc` 与包注释，明确同时涵盖 `nib/worker/*/domain`；
2. 在 `targetDomainScopes` 追加 `"/nib/worker/"`：
   ```go
   var targetDomainScopes = []string{
       "/internal/actor/",
       "/nib/actor/",
       "/nib/session/",
       "/nib/harness/",
       "/nib/worker/",
   }
   ```
3. 在 `forbiddenImportPrefixes` 追加 `"github.com/lonegunmanb/sofa/nib/turnrt"`（保持 `nib/actorrt` 与 `nib/turnrt` 同等禁导）。
4. **兼容性确认**：当前仓库 `nib/worker/` 下尚无 `*/domain` 子包，因此对现存全仓包 100% 绿色零误报。

### 步骤 3.2：`cmd/sofa-spec-gen/main.go`

1. 改造 `discoverContracts(specs, composes *stringList) error`：
   - 保留扫描 `filepath.Join(root, "contracts", "actors")`；
   - 新增辅助函数 `discoverNibContractDirs(root string) ([]string, error)`（保持 `funlen <= 80`, `gocognit <= 30`）：
     - 读取 `filepath.Join(root, "nib", "contracts")`；若 `errors.Is(err, fs.ErrNotExist)` 返回 `nil, nil`；
     - 仅收集满足 `entry.IsDir()`、名称不以 `"."` 开头、不以 `"_"` 开头且 `entry.Name() != "testdata"` 的子目录完整路径；
     - 用 `sort.Strings` 排好确定性 ASCII 字节序后返回；
   - 对每个返回子目录依次调用 `discoverContractsInDir(dir, specs, composes)`；
   - 保持全为空时的明确错误信息（提及 `contracts/actors` 与 `nib/contracts/*`）。
2. 改造 `scanGeneratedPackages(root string, names []string, anchor, pkg string)`：
   - 在 `roots` 切片末尾追加 `filepath.Join(root, "nib", "worker", "gen")`：
     ```go
     roots := []string{
         filepath.Join(root, "internal", "actor"),
         filepath.Join(root, "internal", "actor", "gen"),
         filepath.Join(root, "nib", "actor"),
         filepath.Join(root, "nib", "actor", "gen"),
         filepath.Join(root, "nib", "session", "gen"),
         filepath.Join(root, "nib", "worker", "gen"),
     }
     ```
   - 保持既有 `len(candidates) > 1` fail-closed 报错逻辑不变。

### 步骤 3.3：`scripts/verify-tla.sh` 与 `scripts/verify-tla.ps1`（精确行号与可直接照抄代码）

1. **`scripts/verify-tla.sh`**（同步更新第 9–10、15–16、105 行注释/文案中的 `nib/contracts/turngate` -> `nib/contracts/*`）：
   - 保留第 101 行 `shopt -s nullglob`，**将第 102–103 行**替换为（显式锁定 `LC_ALL=C` 保证与 Go `sort.Strings` 字节序一致，且严格过滤 `testdata`/`.`/`_` 三类目录）：
     ```bash
     specs=()
     composes=()
     while IFS= read -r f; do
       [ -n "${f}" ] && specs+=("${f}")
     done < <(
       for f in contracts/actors/*_spec.go nib/contracts/*/*_spec.go; do
         case "${f}" in
           nib/contracts/testdata/*|nib/contracts/.*/*|nib/contracts/_*/*) continue ;;
         esac
         printf '%s\n' "${f}"
       done | LC_ALL=C sort
     )
     while IFS= read -r f; do
       [ -n "${f}" ] && composes+=("${f}")
     done < <(
       for f in contracts/actors/*_compose.go nib/contracts/*/*_compose.go; do
         case "${f}" in
           nib/contracts/testdata/*|nib/contracts/.*/*|nib/contracts/_*/*) continue ;;
         esac
         printf '%s\n' "${f}"
       done | LC_ALL=C sort
     )
     ```
   - 在脚本末尾第 129 行之后追加：
     ```bash
     go test -tags formal ./verification/tla/... -run TestFormal -count=1 -v -timeout 180m
     ```
2. **`scripts/verify-tla.ps1`**（同步更新第 3–4、9–10、54、76 行注释/文案）：
   - **第 41–44 行**运行时检查补齐宿主机 `java` fallback：
     ```powershell
     if (-not (Get-Command podman -ErrorAction SilentlyContinue) -and
         -not (Get-Command docker -ErrorAction SilentlyContinue) -and
         -not (Get-Command java -ErrorAction SilentlyContinue)) {
         throw "none of podman, docker, or java is available on PATH"
     }
     ```
   - **第 51–53 行**发现逻辑替换为以下 PowerShell 5.1 完整安全代码（**注意 Windows 上 `Get-ChildItem` 不会按 `.` 前缀隐藏目录，必须显式用 `-notlike '.*'` 与 `-notlike '_*'` 过滤，并先转 `/` 相对路径再用 `[System.StringComparer]::Ordinal` 排序**）：
     ```powershell
     $specRoots = @("contracts/actors")
     if (Test-Path "nib/contracts") {
         $nibDirs = @(Get-ChildItem -Path "nib/contracts" -Directory -ErrorAction SilentlyContinue |
             Where-Object { $_.Name -notlike '.*' -and $_.Name -notlike '_*' -and $_.Name -ne 'testdata' } |
             ForEach-Object { "nib/contracts/" + $_.Name })
         $specRoots += $nibDirs
     }
     $collectSortedRel = {
         param([string[]]$roots, [string]$filter)
         $paths = New-Object System.Collections.Generic.List[string]
         foreach ($r in $roots) {
             foreach ($item in @(Get-ChildItem -Path $r -File -Filter $filter -ErrorAction SilentlyContinue)) {
                 $paths.Add($item.FullName.Substring($repoRoot.Length + 1).Replace('\', '/'))
             }
         }
         $paths.Sort([System.StringComparer]::Ordinal)
         return ,$paths.ToArray()
     }
     $specs = & $collectSortedRel $specRoots "*_spec.go"
     $composes = & $collectSortedRel $specRoots "*_compose.go"
     ```
     下方循环直接使用 `$specPath`（因 `$specs`/`$composes` 已是 `/` 相对路径，直接 `@("--spec", $spec)` / `@("--compose", $compose)` 即可）。
   - 末尾三条 `go test -tags formal` 统一带 `-timeout 180m`、补齐 `./verification/tla/...`，并在 `$Force -or $All` 时用 `try/finally` 透传并恢复 `SOFA_TLA_FORCE`：
     ```powershell
     $prevForce = $env:SOFA_TLA_FORCE
     try {
         if ($Force -or $All) { $env:SOFA_TLA_FORCE = "1" }
         & go test -tags formal ./internal/specgen/... -run TestFormal -count=1 -v -timeout 180m
         if ($LASTEXITCODE -ne 0) { throw "formal TLC tests failed with exit code $LASTEXITCODE" }
         & go test -tags formal ./nib/specgen/... -run TestFormal -count=1 -v -timeout 180m
         if ($LASTEXITCODE -ne 0) { throw "nib formal TLC tests failed with exit code $LASTEXITCODE" }
         & go test -tags formal ./verification/tla/... -run TestFormal -count=1 -v -timeout 180m
         if ($LASTEXITCODE -ne 0) { throw "verification/tla formal TLC tests failed with exit code $LASTEXITCODE" }
     } finally {
         if ($null -eq $prevForce) { Remove-Item Env:SOFA_TLA_FORCE -ErrorAction SilentlyContinue }
         else { $env:SOFA_TLA_FORCE = $prevForce }
     }
     ```

### 步骤 3.4：`.github/workflows/formal-actor-specs.yml` 与 `scripts/check-go-quality.go`

1. `.github/workflows/formal-actor-specs.yml`：在**第 36 行**（`on.push.paths` 的 `'nib/turnrt/**'` 下方）与**第 64 行**（`on.pull_request.paths` 的 `'nib/turnrt/**'` 下方）分别追加 `'nib/worker/**'`；
2. `scripts/check-go-quality.go`：将**第 516 行** `case strings.HasPrefix(f, "contracts/"):` 改为：
   ```go
   case strings.HasPrefix(f, "contracts/") || strings.HasPrefix(f, "nib/contracts/"):
   ```
   > **正常现象提示**：因为 `scripts/check-go-quality.go:498` 对自身改动自动回退为全量 `full: true` 检查，本片运行门禁 #5 时会跑全仓检查（耗时比普通增量片稍长），属预期行为，绝不是脚本故障。

---

## 4. 绵密四维测试用例设计（全部必写，缺一不可）

### 4.1 `tools/linters/hookspurity/analyzer_test.go`（严格沿用 `runScratchAt`，不新增 `testdata/`）

> **重要导入器避坑提醒（弱开发 Agent 必读）**：
> - `runScratchAt` 中 **`importer.Default()`** 只能解析 Go 标准库（`sync`、`os`、`time`、`crypto/rand`、`unsafe`、`reflect`、`net/http`），**不能**解析本模块内 `github.com/lonegunmanb/sofa/nib/turnrt`；
> - **`fakeImporter{}`** 用于测试模块内导入路径（如 `_ "github.com/lonegunmanb/sofa/nib/turnrt"`），但**不能**同时在同一测试源码中引用 `sync.Mutex`/`time.Now()` 等 stdlib 类型！
> - 因此下面所有用例严格拆分两类导入器，确保 100% 一次编译跑通！

#### A. 主流程（Happy Path）
1. **`TestHooksPurity_NibWorkerDomainPurePasses`**：用 `runScratchAt`（`importer.Default()`，`pkgPath: "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"`）编写纯值结构体与 `strings`/`slices`/`time.Time` 值方法，断言零诊断通过。
2. **`TestHooksPurity_NibWorkerDomainRejectsHP001ToHP005`**：按导入器拆分子测试均在 `pkgPath: "github.com/lonegunmanb/sofa/nib/worker/gen/bad/domain"` 下运行：
   - `importer.Default()` 子用例：分别触发 `HP001`（`sync.Mutex`/`go func()`）、`HP002`（`os`）、`HP003`（包级可变 `var`）、`HP004`（`time.Now()` 与 `crypto/rand.Reader.Read`）、`HP005`（指针 receiver 可变 `map` 字段）；
   - `fakeImporter{}` 子用例：导入 `_ "github.com/lonegunmanb/sofa/nib/turnrt"`，断言精确触发 `HP002`；
   - 同步在既有 **`TestHooksPurity_ImportMatrices`**（L180–285）追加 3 项：`github.com/lonegunmanb/sofa/nib/turnrt`（want `HP002`）、`github.com/lonegunmanb/sofa/nib/turnrt/sub`（want `HP002`）、`github.com/lonegunmanb/sofa/nib/turnrtx`（allowed，防前缀误伤）。

#### B. 典型错误流程（Typical Error Flows）
3. **`TestHooksPurity_NonDomainNibWorkerPackagesIgnored`**：参照 `TestHooksPurity_TurnGateDomainPackages`（L894–943），验证以下 5 个非目标包均零误报：
   - `github.com/lonegunmanb/sofa/nib/worker`（`importer.Default()` 用 `sync.Mutex`）；
   - `github.com/lonegunmanb/sofa/nib/worker/gen/workerstate`（`fakeImporter{}` 导入 `_ "github.com/lonegunmanb/sofa/nib/turnrt"`）；
   - 近邻路径 `github.com/lonegunmanb/sofa/nib/workerx/domain`（`importer.Default()`）；
   - 近邻后缀 `github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domainish`（`importer.Default()`）；
   - 路径匹配但 `package impl`（非 `domain` 包名，`importer.Default()`）。

#### C. 对抗性边缘情况（Adversarial Edge Cases）
4. **`TestHooksPurity_NibWorkerNestedDomainAndTurnrtSubpkg`**：验证深层嵌套 `github.com/lonegunmanb/sofa/nib/worker/sub/deep/domain` 仍命中 `isTargetDomainPkg`，且以 `fakeImporter{}` 导入 `_ "github.com/lonegunmanb/sofa/nib/turnrt/sub"` 触发 `HP002`。

#### D. 安全与隔离场景（Security & Isolation）
5. **`TestHooksPurity_NibWorkerDomainBlocksUnsafeReflectAndNet`**：在 `github.com/lonegunmanb/sofa/nib/worker/gen/sec/domain` 下用 `importer.Default()` 分别测试导入 `unsafe`、`reflect`、`net/http`、`os/exec`，断言全部精确触发 `HP002` 阻断逃逸逻辑。

### 4.2 `cmd/sofa-spec-gen/main_test.go`

> **重要夹具避坑提醒（弱开发 Agent 必读）**：
> - `discoverContracts` 内部调用 `tlcrunner.FindRepoRoot()`，故用例 #6/#8/#10 必须在 `t.TempDir()` 写入最小 `go.mod`（如 `module example.com/test`）并调用 `t.Chdir(root)`（参照 `main_test.go:668-672`）；
> - 本片严禁创建 `nib/contracts/workerstate/`，故用例 #7/#9/#11/#12 **统一复用仓库真实 `runtime=memory` 夹具** `filepath.Join("..", "..", "nib", "specgen", "testdata", "memoryvalid")`（其 `ir.Package == "memoryvalid"`，生成 `domain_iface.gen.go` 与 `turn_gate_machine.gen.go`），在临时仓库中放置于 **`nib/worker/gen/memoryvalid/`**；且写入基线文件前必须按 `main_test.go:602-606` 传入 `ModuleImports: nibModuleImports(root, nibDir)`，避免 `internal/` vs `nib/` import 差异误报漂移！

#### A. 主流程（Happy Path）
6. **`TestDiscoverContracts_FindsMultipleNibContractSubdirsDeterministically`**：临时仓库写入 `go.mod` + `t.Chdir(root)`，创建 `contracts/actors/a_spec.go`、`nib/contracts/turngate/turn_gate_spec.go`、`nib/contracts/workerstate/worker_state_spec.go`、`nib/contracts/workerstate/pair_compose.go`，断言 `discoverContracts` 返回严格按 ASCII 排序的 3 个 spec 与 1 个 compose。
7. **`TestScanGeneratedPackages_FindsNibWorkerGen`**：加载 `memoryvalid` 夹具 `specUnit`，用 `ModuleImports: nibModuleImports(root, target)` 将生成文件写入临时仓库 `nib/worker/gen/memoryvalid/`，断言 `resolveActorGoPackage` 精确返回 `nib/worker/gen/memoryvalid` 且 `buildGoBackends(root, units, "", false, true)` 零漂移通过，同时确认 `nibModuleImports` 把 `turnrt` 覆写为 `github.com/lonegunmanb/sofa/nib/turnrt`。

#### B. 典型错误流程（Typical Error Flows）
8. **`TestDiscoverContracts_MissingNibContractsDirAndAllEmptyError`**：子用例 (a) 仅含 `contracts/actors/a_spec.go`（无 `nib/contracts` 目录）正常发现 `a_spec.go`；子用例 (b) 两目录皆空/不存在时返回明确非空错误。
9. **`TestScanGeneratedPackages_RejectsPartialMissingGeneratedFile`**：在临时仓库 `nib/worker/gen/memoryvalid/` 仅写入 `domain_iface.gen.go` 而省略 `turn_gate_machine.gen.go`，断言 `buildGoBackends(root, units, "", false, true)` 报错且错误信息含 `(missing)`。

#### C. 对抗性边缘情况（Adversarial Edge Cases）
10. **`TestDiscoverContracts_IgnoresTestdataHiddenAndUnderscoreDirs`**：在 `nib/contracts/` 下放置 `testdata/bad_spec.go`、`.hidden/x_spec.go`、`_draft/y_spec.go` 及顶层文件 `doc.go`：子用例 (a) 无合法 spec 时返回“未找到任何 spec”错误；子用例 (b) 混入合法 `nib/contracts/alpha/ok_spec.go` 时仅返回 `ok_spec.go`。
11. **`TestScanGeneratedPackages_RejectsCrossTreeDuplicateAmbiguity`**：同时在 `nib/actor/gen/memoryvalid/` 与 `nib/worker/gen/memoryvalid/` 写入 `memoryvalid` 的生成文件，断言 `resolveActorGoPackage` fail-closed 报错 `more than one package`。

#### D. 安全与隔离场景（Security & Isolation）
12. **`TestBuildGoBackends_DetectsHandEditedNibWorkerGenFile`**：先用 `nibModuleImports` 生成基线文件到 `nib/worker/gen/memoryvalid/`，随后篡改 `turn_gate_machine.gen.go` 单行内容并运行 `buildGoBackends(root, units, "", false, true)`，断言立即报错阻断（防止绕过 TLA+ 证明直接手改生产状态机代码！）。

---

## 5. 验收门禁清单（全部全绿方可提交本片）

1. `go test -race -count=1 ./tools/linters/hookspurity/... ./cmd/sofa-spec-gen/...` 全绿；
2. `go run ./cmd/hookspurity ./internal/actor/... ./nib/...` 全绿；
3. `go run ./cmd/nibboundary ./nib/...` 全绿；
4. 若环境具备 `bash`，执行 `bash -n scripts/verify-tla.sh` 验证 bash 语法零错误；
5. `./scripts/verify-tla.ps1`（默认 `--check-lock`，**不加 `-Force`**；应毫秒级跳过未变模型并跑通含 `./verification/tla/...` 在内的既有 formal 测试）全绿；
6. `go run ./scripts/check-go-quality.go` 全绿（因改动自身会触发全量质量门禁，请耐心等待其全绿通过）。
