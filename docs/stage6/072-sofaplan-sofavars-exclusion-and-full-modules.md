# 分片 072：`.sofaplan` 归档包排除本地 `*.sofavars*` 并打包全部静态声明子模块

## 1. 目标与边界

1. **彻底过滤本地变量赋值文件防泄漏/防污染**：在 `internal/plan/archive.go` 的 `walkCleanBundleDir` 中过滤所有后缀为 `.sofavars` 或 `.sofavars.json`（不区分大小写）的常规文件（涵盖 `sofa.sofavars`、`sofa.sofavars.json`、`*.auto.sofavars`、`*.auto.sofavars.json` 及手动命名的 `dev.sofavars` 等），确保开发者本机的敏感变量明文绝不随 `bundle/config/` 或 `bundle/modules/` 打入 `.sofaplan`，且不会在后续服务端 `fork` 重编译时污染服务端托管的三级变量优先级。
2. **打包全部静态声明的已初始化子模块以支撑 `fork` 开关切换**：扩展 `internal/plan/archive.go` 的模块收集逻辑——在保留排除未声明孤儿缓存目录（保证既有 `TestSaveArchiveExcludesOrphanedModulesAndOverwritesExistingArchive` 100% 不退化）的前提下，静态扫描 `source.ConfigDir/*.sofa.hcl`（及递归子模块 `*.sofa.hcl`）中声明的所有 `module "<label>"` 块，即使某模块在首次 `sofa plan` 时因 `for_each = []` 未产出运行期实例，只要其在 `source.ModulesDir` 中已初始化存在，就将其一并打入 `bundle/modules/`。

**前置依赖**：Stage 5（`055`；可独立于 `056`–`071` 演进）。

---

## 2. 涉及包与文件清单（严格限定 2 个文件）

- `internal/plan/archive.go`
- `internal/plan/plan_test.go`

> **严禁越界修改**：本分片不修改 `internal/planner`、`internal/actor` 或 `internal/server`。

---

## 3. 保姆级实现细则与防坑约束

### 3.1 过滤 `.sofavars` / `.sofavars.json`（`internal/plan/archive.go`）

1. 新增纯辅助函数：
   ```go
   func isSofaVarsFile(fileName string) bool {
       lower := strings.ToLower(strings.TrimSpace(fileName))
       return strings.HasSuffix(lower, ".sofavars") || strings.HasSuffix(lower, ".sofavars.json")
   }
   ```
2. 在 `walkCleanBundleDir` 处理普通文件分支（原第 780 行附近）：
   ```go
   name := d.Name()
   if name == ".git" ||
       strings.HasSuffix(name, ".sofaplan") ||
       isSofaVarsFile(name) ||
       (skipInitializedMarker && name == ".initialized.json") {
       return nil
   }
   ```
   - **防坑说明**：不要对目录调用 `isSofaVarsFile`（仅对普通文件跳过）；其余静态文件（如 `*.sofa.hcl`、`skills/**/SKILL.md`、脚本等）保持原样打入归档。

### 3.2 静态扫描已声明 `module` 块并入 `activePrefixes`（`internal/plan/archive.go`）

1. **为什么不能粗暴打包整个 `source.ModulesDir`？**
   - `source.ModulesDir` 指向 `.sofa/modules` 缓存目录，其中可能残留用户早已从 `.sofa.hcl` 删除的旧模块目录（如 `orphan/`）。既有单测 `TestSaveArchiveExcludesOrphanedModulesAndOverwritesExistingArchive` 明确断言未声明的 `orphan/` 绝不能打入归档包。
2. **精确算法 `collectDeclaredModuleRelDirs(planned *Plan, configDir, modulesDir string) map[string]struct{}`**：
   - 先调用原有的 `collectActiveModuleRelDirs(planned)` 得到基础集合 `active`；
   - 若 `strings.TrimSpace(configDir) == ""` 或 `strings.TrimSpace(modulesDir) == ""`，直接返回 `active`；
   - 使用轻量 HCL 语法扫描函数 `scanDeclaredModuleLabels(dir string) []string`：
     - 读取 `dir` 下所有直接子项中后缀为 `.sofa.hcl` 的常规文件；
     - 用 `hclsyntax.ParseConfig(src, filename, hcl.Pos{Line: 1, Column: 1})` 解析顶层 `Body.Blocks`（若文件语法损坏或读取失败则静默跳过，不阻塞仅用合成 `plan.New` 构造空 `.sofa.hcl` 的单元测试）；
     - 收集所有 `block.Type == "module" && len(block.Labels) == 1`（注意：原生 `hclsyntax.Block` 中 `module "foo" {}` 的 `Labels` 长度为 `1`，`Labels[0]` 即为 `"foo"`；与 `golden` 包装后的 `Labels == ["module", "foo"]` 不同，**切勿搞混 `len(block.Labels)`！**）的模块名 `label`；
   - 从根前缀 `""` 与 `configDir` 出发广度优先递归：
     - 对每个扫描出的 `label`，构造静态地址 `staticAddr`（根层为 `"module." + label`，嵌套层为 `parentStaticAddr + ".module." + label`）；
     - 调用 `module.Directory(modulesDir, staticAddr)` 计算其在 `modulesDir` 下的候选绝对路径 `candDir`；
     - 若 `candDir` 在磁盘上存在且为目录，计算其相对 `modulesDir` 的斜杠路径 `rel`（`filepath.ToSlash(relPath)`），将 `rel` 加入 `active`（去重防环），并继续递归扫描 `candDir` 下的 `.sofa.hcl` 子模块声明！
3. 在 `collectBundleEntries` 中将 `activePrefixes := collectActiveModuleRelDirs(planned)` 替换为 `activePrefixes := collectDeclaredModuleRelDirs(planned, source.ConfigDir, source.ModulesDir)`。
4. 同时在 `internal/plan/skills.go` 若有对 `bundle/modules` 存在性的校验，因 `bundleDirs` 由 `collectBundleEntries` 统一产出，会自动识别新纳入的模块目录，无需改动 `skills.go`。

---

## 4. 必测 TDD Red → Green 用例清单（`internal/plan/plan_test.go`）

1. **`TestSaveArchiveExcludesSofaVarsFilesFromConfigAndModules`**：
   - 在 `configDir` 中创建 `main.sofa.hcl`、`sofa.sofavars`、`sofa.sofavars.json`、`prod.auto.sofavars`、`secrets.auto.sofavars.json`、`custom.sofavars`，在子目录 `configDir/sub/` 与 `modulesDir/active/` 中也放入 `leak.auto.sofavars`；
   - 执行 `plan.SaveArchive` 后再 `plan.LoadArchive` 解压到临时目录；
   - 断言 `main.sofa.hcl` 存在，而上述所有 `*.sofavars` / `*.sofavars.json` 在解压目录及原始 ZIP 条目列表中**均不存在**（零泄漏）。
2. **`TestSaveArchiveBundlesConditionalInactiveDeclaredModulesWhileExcludingOrphans`**：
   - 在 `configDir/main.sofa.hcl` 写入包含 `module "inactive_feature" { for_each = toset([]) ... }` 的合法 HCL；
   - 在 `modulesDir` 下通过 `module.Directory(modulesDir, "module.inactive_feature")` 创建 `main.sofa.hcl`，同时在 `modulesDir/orphan/stale.txt` 创建未声明孤儿目录；
   - 构造 `Nodes` 中不含 `module.inactive_feature` 实例的 `Plan` 调用 `SaveArchive` + `LoadArchive`；
   - 断言 `loaded.ModulesDir` 下包含 `module.inactive_feature` 的 `main.sofa.hcl`，且**不包含** `orphan/stale.txt`。
3. 既有 `go test ./internal/plan/... -count=1`（尤其 `TestSaveArchiveExcludesOrphanedModulesAndOverwritesExistingArchive`）全部通过。
