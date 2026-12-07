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
| Create | `tools/linters/hookspurity/testdata/src/sofa/internal/actor/valid/domain/valid.go` | `domain` | 正例夹具：构造期只读配置、`*slog.Logger`、纯算法计算、`time.Time` 纯值运算、哨兵 `errors.New`、接口断言 `var _ I = (*T)(nil)` |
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

#### 规则 `HP002`：禁止外部 I/O、系统调用与 Dapr SDK 导入
1. **黑名单判定函数 `isForbiddenImport(impPath string) bool`**：
   - 精确匹配：`context`、`os`、`syscall`、`unsafe`、`reflect`、`net`、`io/ioutil`、`database/sql`
   - 前缀匹配（等于该包或以 `<pkg>/` 开头）：
     - `github.com/dapr/`
     - `os/`（如 `os/exec`、`os/signal`）
     - `io/fs`
     - `path/filepath`
     - `net/` —— **唯一白名单豁免**：若 `impPath == "net/url"` 或 `impPath == "net/netip"` 返回 `false`（允许纯值解析）！其余如 `net/http`、`net/rpc` 一律拦截。
     - `database/`
     - `github.com/lonegunmanb/sofa/internal/actorrt`、`github.com/lonegunmanb/sofa/internal/daprhost`、`github.com/lonegunmanb/sofa/internal/actor/relay`
   - **明确放行**：`log/slog`、`time`（但具体函数受 `HP004` 管控）、`errors`、`fmt`、`slices`、`maps`、`math`、`sort`、`strings`、`bytes`、`encoding/json`、`crypto/sha256`、`github.com/lonegunmanb/sofa/internal/third_party/wontonsched` 等纯计算包。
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
1. 在 `ast.Inspect` 中检查每个 `*ast.Ident`（或 `*ast.SelectorExpr` 的 `Sel`），通过 `obj := pass.TypesInfo.Uses[ident]` 获取 `*types.Func`：
   - 若 `fn.Pkg() == nil` 跳过；
   - 若 `fn.Pkg().Path() == "time"` 且 `fn.Name()` 属于集合 `{"Now", "Since", "Until", "Sleep", "After", "Tick", "NewTimer", "NewTicker", "AfterFunc"}` → 拦截！（注意：`fn.Receiver() != nil` 的方法如 `t.Add(...)`、`t.Before(...)`、`t.Sub(...)` 天然不在此集合内，正常放行！）
   - 若 `fn.Pkg().Path()` 属于 `{"math/rand", "math/rand/v2", "crypto/rand"}` → 拦截该包下一切函数/方法调用！
2. **固定报错格式**：
   ```text
   [HP004] non-deterministic call %s.%s breaks state-machine replayability | FIX: pass logical timestamps or epochs via request parameters rather than reading wall-clock time or random generators.
   ```

#### 规则 `HP005`：允许构造期只读配置，严禁接收者含可变容器或方法内修改接收者字段
1. **第一步：收集所有“方法接收者结构体”并检查字段类型**：
   - 遍历包内所有带接收者（`fnDecl.Recv != nil && len(fnDecl.Recv.List) > 0`）的 `*ast.FuncDecl`：
     - 取出接收者底层命名类型 `*types.Named`（解引用指针 `*T` -> `T`）；
     - **豁免纯值状态结构体自身的 `Clone` 方法**：若方法名为 `"Clone"` 且接收者为值接收者（非指针），不将该类型视为服务实现接收者；对于其余方法接收者结构体，检查其底层 `*types.Struct` 的所有字段：若某字段底层类型 `field.Type().Underlying()` 为 `*types.Map` 或 `*types.Chan`（注：指针字段仅豁免 `*slog.Logger`），在字段定义处报 `HP005`。
2. **第二步：检查方法体内是否修改了接收者 `recvVar`**：
   - 若 `len(fnDecl.Recv.List[0].Names) == 0`（匿名接收者 `func (*Logic) Foo()`），无法引用接收者，跳过方法体检查；
   - 否则取出 `recvVar := pass.TypesInfo.Defs[fnDecl.Recv.List[0].Names[0]]`；
   - 编写辅助函数 `rootIdent(expr ast.Expr) (*ast.Ident, string)`：剥离括号 `*ast.ParenExpr`、解引用 `*ast.StarExpr`、索引 `*ast.IndexExpr`（`x[i]` -> 递归 `x`）与选择器链 `*ast.SelectorExpr`（`l.cfg. count` -> 根 `l`，首个字段名 `"cfg"`）；
   - 在 `fnDecl.Body` 中检查三类写入/逃逸动作：
     1. `*ast.AssignStmt`：遍历所有左侧表达式 `lhs`（`l.x = 1`、`l.arr[0] = 1`），若 `rootIdent(lhs)` 的根 `ident` 满足 `pass.TypesInfo.Uses[ident] == recvVar` → 报 `HP005`！
     2. `*ast.IncDecStmt`（`l.count++`）：检查 `n.X` 根是否为 `recvVar` → 报 `HP005`！
     3. `*ast.UnaryExpr` 且 `n.Op == token.AND`（`&l.field` 或 `&l` 取址可能被下游修改）：若 `n.X` 是对 `recvVar` 字段的选择器或索引（如 `&l.x`、`&l.slice[0]`）→ 报 `HP005`！
3. **固定报错格式**：
   ```text
   [HP005] mutating receiver field %q inside domain method creates unpersisted state lost on Actor deactivation | FIX: keep receiver fields strictly read-only; store all mutable business data in the Domain state parameter returned to the caller.
   ```

---

## 4. 必测 TDD 用例清单（Red → Green）

在 `tools/linters/hookspurity/analyzer_test.go` 中编写：
1. **`TestHooksPurity_ValidDomainPackageZeroDiagnostics`**：扫描 `sofa/internal/actor/valid/domain`，包含：
   - `var ErrInvalid = errors.New("invalid")` 与 `var _ Handler = (*Logic)(nil)`；
   - `type Config struct { MaxBatch int }`、`type Logic struct { cfg Config; logger *slog.Logger }`、`func NewLogic(...) *Logic`（在构造函数内赋值 `l.cfg = cfg` 合法！）；
   - 方法 `(l *Logic) Eval(now time.Time, st State) State`：读取 `l.cfg.MaxBatch`、调用 `now.Add(5 * time.Second)`、修改值拷贝参数 `st.Count++` 并返回 `st` —— **断言 0 告警**。
2. **`TestHooksPurity_AllFiveRulesTriggered`**：扫描 `sofa/internal/actor/bad/domain`，断言精确命中：
   - `HP001`：`import "sync"`、`go func() {}()`、`ch := make(chan int)`、`ch <- 1`、`<-ch`；
   - `HP002`：`import "context"`、`import "os"`、`import "net/http"`（同时包含 `import "net/url"` 断言 `net/url` **不报错**）；
   - `HP003`：`var globalCache = map[string]int{}`、`var counter int`；
   - `HP004`：`time.Now()`、`time.Sleep(time.Second)`、`rand.Int()`；
   - `HP005`：接收者结构体含 `cache map[string]string` 字段、方法内写 `l.lastID = "x"`、`l.hits++`、`p := &l.lastID`。
3. **`TestHooksPurity_IgnoresNonDomainPackages`**：扫描 `sofa/internal/actor/other`，断言即使含 `sync.Mutex` 与 `time.Now()` 也 **0 告警**。

---

## 5. 强制验收门禁命令

提交本切片前必须依次跑通以下命令且退出码全为 `0`（`git status` 干净）：

```powershell
gofmt -w ./tools/linters/hookspurity ./cmd/hookspurity
go vet ./tools/linters/hookspurity/... ./cmd/hookspurity/...
go test -v ./tools/linters/hookspurity/... -count=1
go build ./cmd/hookspurity
go test ./... -count=1
```
