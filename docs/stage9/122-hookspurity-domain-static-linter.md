# 分片 122：`hookspurity` 领域逻辑静态纯度检查器（`HP001`–`HP005`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §2。
> **前置依赖**：无（阶段九首个独立切片，不依赖任何其他新包）。

---

## 1. 目标与严格边界（给开发 Agent 的明确指令）

本分片**只做一件事**：基于 `golang.org/x/tools/go/analysis` 实现静态纯度检查器 `tools/linters/hookspurity` 与独立命令行入口 `cmd/hookspurity`，用于在编译期锁死 `internal/actor/<name>/domain` 包的纯函数/只读接收者边界。

- **本分片严禁触碰的文件**：严禁修改 `internal/` 下任何现有业务代码！仅允许新建 `tools/linters/hookspurity/...`、`cmd/hookspurity/main.go`，以及执行 `go mod tidy` 将 `go.mod` 中已有的 `golang.org/x/tools` 从 `// indirect` 提升为直接依赖。

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `tools/linters/hookspurity/analyzer.go` | `hookspurity` | 导出 `var Analyzer = &analysis.Analyzer{...}`，实现 `HP001`–`HP005` 五条检查规则 |
| Create | `tools/linters/hookspurity/analyzer_test.go` | `hookspurity_test` | 使用 `golang.org/x/tools/go/analysis/analysistest` 运行正反例全覆盖单测 |
| Create | `tools/linters/hookspurity/testdata/src/sofa/internal/actor/valid/domain/valid.go` | `domain` | 正例夹具：纯值状态结构体含 `map`/`slice`/指针字段与值接收者 `Clone()`、服务接收者持有纯标量只读配置与 `*slog.Logger`、`time.Time` 纯值运算、哨兵 `errors.New`、接口断言 `var _ I = (*T)(nil)` |
| Create | `tools/linters/hookspurity/testdata/src/sofa/internal/actor/bad/domain/bad.go` | `domain` | 反例夹具：逐行携带 `// want "\[HP00X\] ..."` 断言 `HP001`–`HP005` 全部违规模式 |
| Create | `tools/linters/hookspurity/testdata/src/sofa/internal/actor/other/nondomain.go` | `other` | 非 `domain` 包夹具：包含 `sync.Mutex` 与 `time.Now()`，断言检查器自动跳过不误报 |
| Create | `cmd/hookspurity/main.go` | `main` | `func main() { singlechecker.Main(hookspurity.Analyzer) }`（不超过 15 行） |
| Modify | `go.mod` / `go.sum` | — | 运行 `go mod tidy` 将仓库已缓存的 `golang.org/x/tools` 升级为直接依赖 |

---

## 3. 保姆级实现细则（逐条照做，不要自由发挥）

### 3.1 目标包过滤逻辑（防 `analysistest` 静默跳过大坑！）

> **[!IMPORTANT] 防踩坑必读**：
> `analysistest.Run(t, testdata, hookspurity.Analyzer, "sofa/internal/actor/...")` 加载夹具时的包导入路径是 `sofa/internal/actor/bad/domain`，而真实仓库路径是 `github.com/lonegunmanb/sofa/internal/actor/merge/domain`。
> 因此在 `run(pass *analysis.Pass) (any, error)` 开头判断“当前包是否需要扫描”时，**必须写成**：
> ```go
> func isTargetDomainPkg(pkg *types.Package) bool {
>     if pkg == nil || pkg.Name() != "domain" {
>         return false
>     }
>     p := filepath.ToSlash(pkg.Path())
>     return strings.Contains(p, "/internal/actor/") && strings.HasSuffix(p, "/domain")
> }
> ```
> 不满足 `isTargetDomainPkg(pass.Pkg)` 时直接 `return nil, nil`！千万不要硬编码 `strings.HasPrefix(p, "github.com/lonegunmanb/sofa/")`，否则 `analysistest` 会静默跳过所有 `testdata` 夹具导致假绿！

### 3.2 五条检查规则精确 AST / `go/types` 判定与固定报错模板

所有诊断必须调用 `pass.Reportf(pos, ...)`，且文案严格遵循固定前缀与 `| FIX:` 格式：

#### 规则 `HP001`：禁止并发原语与锁
1. **检查导入（`file.Imports`）**：去掉引号得到 `impPath`，若 `impPath == "sync"`、`impPath == "sync/atomic"`、`impPath == "golang.org/x/sync"` 或 `strings.HasPrefix(impPath, "golang.org/x/sync/")`，在 `impSpec.Pos()` 报错。
2. **检查 AST 节点（`ast.Inspect`）**：
   - `*ast.GoStmt` → 描述词传 `"goroutine (go statement)"`
   - `*ast.ChanType` → 描述词传 `"channel type"`
   - `*ast.SendStmt` → 描述词传 `"channel send"`
   - `*ast.UnaryExpr` 且 `n.Op == token.ARROW` → 描述词传 `"channel receive"`
3. **固定报错格式**：
   ```text
   [HP001] concurrency primitive (%s) is forbidden in actor domain logic | FIX: keep domain calculation single-threaded; declare async coordination via Outcome branches and s.Emit in contracts/actors/*_spec.go.
   ```

#### 规则 `HP002`：禁止外部 I/O、非确定性标准库与运行时 SDK 导入
1. **黑名单判定函数 `isForbiddenImport(impPath string) bool`**：
   - 精确匹配：
     - 系统与反射：`context`、`os`、`syscall`、`unsafe`、`reflect`、`net`、`io/ioutil`、`database/sql`、`plugin`、`runtime`
     - 非确定性/全局副作用标准库：`hash/maphash`（进程随机种子破坏确定性重放！）、`log`（写全局 `os.Stderr` 与物理时钟；注意 **`log/slog` 明确放行**！）
   - 前缀匹配（等于该包或以 `<pkg>/` 开头）：
     - `github.com/dapr/`
     - `os/`（如 `os/exec`、`os/signal`）
     - `runtime/`（如 `runtime/debug`、`runtime/cgo`）
     - `io/fs`、`path/filepath`、`database/`
     - `net/` —— **唯一白名单豁免**：若 `impPath == "net/url"` 或 `impPath == "net/netip"` 返回 `false`（允许纯值解析）！其余如 `net/http`、`net/rpc` 一律拦截。
     - `github.com/lonegunmanb/sofa/internal/actorrt`、`github.com/lonegunmanb/sofa/internal/daprhost`、`github.com/lonegunmanb/sofa/internal/actor/relay`
   - **明确放行**：`log/slog`、`time`（具体非确定性函数受 `HP004` 管控）、`cmp`、`errors`、`fmt`、`slices`、`maps`、`math`、`sort`、`strings`、`bytes`、`encoding/json`、`crypto/sha256`、`encoding/hex`、`github.com/lonegunmanb/sofa/internal/third_party/wontonsched`、`internal/protocol`、`internal/sandbox/spec`、`internal/worker/...` 等纯数据/纯算法包。
2. **固定报错格式**：
   ```text
   [HP002] forbidden I/O or runtime SDK import %q in actor domain package | FIX: strip direct Dapr/network/OS calls; return updated Domain state and Outcome enum so generated actor code executes persistence and messaging.
   ```

#### 规则 `HP003`：禁止包级可变全局变量
1. 遍历每个 `file.Decls` 中的顶层 `*ast.GenDecl`（仅当 `decl.Tok == token.VAR`）：
2. 遍历 `decl.Specs` 中的每个 `*ast.ValueSpec` 与每个 `ident`（`spec.Names`）：
   - **豁免条件 1（接口编译期断言）**：`ident.Name == "_"`；
   - **豁免条件 2（标准哨兵错误）**：`len(spec.Names) == 1 && len(spec.Values) == 1`，且 `spec.Values[0]` 是对标准库 `errors.New`（通过 `pass.TypesInfo.Uses` 校验被调 `*types.Func` 的 `Pkg().Path() == "errors" && Name() == "New"`）的直接调用，且参数为字符串字面量 `*ast.BasicLit`；
   - 不满足以上两条豁免的任何包级 `var` 在 `ident.Pos()` 报错。
3. **固定报错格式**：
   ```text
   [HP003] package-level mutable variable %q creates unpersisted shadow state | FIX: move persistent business data into the Domain state struct, or declare static constants as const.
   ```

#### 规则 `HP004`：禁止读取物理时钟、阻塞睡眠与随机源
1. 在 `ast.Inspect` 中检查每个 `*ast.Ident`，通过 `obj := pass.TypesInfo.Uses[ident]` 获取 `*types.Func`：
   - 若 `fn.Pkg() == nil` 跳过；
   - 若 `fn.Pkg().Path() == "time"` 且 `fn.Name()` 属于集合 `{"Now", "Since", "Until", "Sleep", "After", "Tick", "NewTimer", "NewTicker", "AfterFunc"}` → 拦截！（`t.Add(...)`、`t.Before(...)`、`t.Sub(...)` 等带接收者的纯值方法天然不在此集合内，正常放行！）
   - 若 `fn.Pkg().Path()` 属于 `{"math/rand", "math/rand/v2", "crypto/rand"}` → 拦截该包下一切函数/方法调用！
2. **固定报错格式**：
   ```text
   [HP004] non-deterministic call %s.%s breaks state-machine replayability | FIX: pass logical timestamps or epochs via request parameters rather than reading wall-clock time or random generators.
   ```

#### 规则 `HP005`：允许构造期纯标量只读配置，严禁服务接收者含可变引用字段或方法内修改接收者
1. **第一步：精确识别“服务接收者结构体” vs “纯数据状态结构体”（防误伤 `MergeDomain` / `RegistryDomain`！）**：
   - **判定规则**：遍历包内所有带接收者的 `*ast.FuncDecl`：
     - **纯数据状态结构体**：仅定义了值接收者辅助方法（如 `func (d MergeDomain) Clone() MergeDomain`）而未定义任何指针接收者方法的结构体，属于随 `PersistedEnvelope` 落盘的纯数据状态（本身就需要持有 `Tickets map[...]`、`History []...` 等业务字段），**豁免字段类型拦截**（但其值接收者方法内仍禁止修改外部不可变状态）！
     - **服务实现接收者结构体**：凡定义了至少一个指针接收者方法（如 `func (l *Logic) DecideEnqueue(...)`）的结构体，均归入 `serviceStructs` 集合！
   - 对每个 `serviceStructs` 中的结构体递归检查其所有字段类型（穿透嵌套值结构体）：
     - **禁止字段底层类型**：`*types.Map`、`*types.Chan`、`*types.Slice`（防止通过 `copy(l.buf, ...)` 或 `l.buf[0] = x` 原地篡改底层数组绕过赋值检查！）、`*types.Signature`（禁止注入闭包函数字段夹带外部时钟或可变状态！）、以及除 `*log/slog.Logger` 以外的一切 `*types.Pointer` 或 `*types.Interface`！
     - 仅允许基础标量类型（`bool`、整数、浮点、`string`、`time.Duration`、纯命名枚举）、只含上述标量的嵌套纯值配置结构体、以及 `*slog.Logger`。违者在字段定义处报 `HP005`。
2. **第二步：检查所有带命名接收者 `recv` 的指针接收者方法体（构造函数 `New*` 无接收者，不受影响）**：
   - 取出 `recvVar := pass.TypesInfo.Defs[fnDecl.Recv.List[0].Names[0]]`；
   - 编写辅助函数 `rootIdent(expr ast.Expr) (*ast.Ident, string)`：剥离括号 `*ast.ParenExpr`、解引用 `*ast.StarExpr`、索引 `*ast.IndexExpr` 与选择器链 `*ast.SelectorExpr`；
   - 拦截三类写入/取址逃逸：
     1. `*ast.AssignStmt` 左侧表达式根为 `recvVar`（如 `l.x = 1`）；
     2. `*ast.IncDecStmt` 目标根为 `recvVar`（如 `l.count++`）；
     3. `*ast.UnaryExpr` 且 `n.Op == token.AND` 对 `recvVar` 或其字段取址（如 `&l.cfg`）。
3. **固定报错格式**：
   ```text
   [HP005] mutating or holding mutable receiver field %q in domain service creates unpersisted state lost on Actor deactivation | FIX: keep service receiver fields strictly read-only scalars (or *slog.Logger); store all mutable maps/slices/pointers in the Domain state struct.
   ```

---

## 4. 必测 TDD 用例清单（Red → Green）

在 `tools/linters/hookspurity/analyzer_test.go` 中编写：
1. **`TestHooksPurity_ValidDomainPackageZeroDiagnostics`**：扫描 `sofa/internal/actor/valid/domain`，同时包含：
   - 纯数据状态结构体 `type DomainState struct { Items map[string]int; Queue []string; Flag *bool }` + `func (s DomainState) Clone() DomainState` —— **断言纯数据结构体持 `map`/`slice`/指针 0 告警**；
   - 服务结构体 `type Logic struct { cfg Config; logger *slog.Logger }`（`Config` 仅含标量与 `time.Duration`）+ `NewLogic` + `(l *Logic) Eval(now time.Time, st DomainState) DomainState` —— **断言 0 告警**。
2. **`TestHooksPurity_AllFiveRulesTriggered`**：扫描 `sofa/internal/actor/bad/domain`，断言精确命中：
   - `HP001`：`import "sync"`、`go func() {}()`、`make(chan int)`、`ch <- 1`、`<-ch`；
   - `HP002`：`import "context"`、`import "os"`、`import "net/http"`、`import "hash/maphash"`、`import "log"`、`import "runtime"`（同时包含 `import "net/url"` 与 `import "log/slog"` 断言两者 **不报错**）；
   - `HP003`：`var globalCache = map[string]int{}`、`var counter int`；
   - `HP004`：`time.Now()`、`time.Sleep(time.Second)`、`rand.Int()`；
   - `HP005`：指针接收者服务结构体含 `cache map[string]string`、`buf []byte`、`ptr *int`、`clockFn func() int64` 字段，以及方法内写 `l.maxBatch = 2`、`l.maxBatch++`、`p := &l.maxBatch`。
3. **`TestHooksPurity_IgnoresNonDomainPackages`**：扫描 `sofa/internal/actor/other`，断言 0 告警。

---

## 5. 强制验收门禁命令

```powershell
gofmt -w ./tools/linters/hookspurity ./cmd/hookspurity
go vet ./tools/linters/hookspurity/... ./cmd/hookspurity/...
go test -v ./tools/linters/hookspurity/... -count=1
go build ./cmd/hookspurity
go test ./... -count=1
```
