# sofa HCL 语言块契约（Frozen Draft）

本文档记录经设计与访谈确认的 **sofa** HCL 语言块契约，作为后续 `specs/<###-feature>/` 细化规范的统一基线。配置文件后缀为 `*.sofa.hcl`，变量文件为 `sofa.sofavars` / `*.auto.sofavars`，环境变量前缀为 `SOFA_VAR_`，所有块名与字段名严格使用 `lower_snake_case`。

---

## 1. 全局解析与默认推导规则

1. **直接复用 `github.com/lonegunmanb/golden`**：
   - 目录内所有 `*.sofa.hcl` 共享配置作用域，无顶层 `workflow {}` 包裹块。
   - 块注册、解码、`variable` / `locals` / `for_each` / `depends_on` / `precondition` 求值以及无环 DAG 构建全部委托给 `golden`（`AsHclBlocks`、`InitConfig`、`BaseBlock`、`PlanBlock`）。
2. **Root Module 单例自动默认（0 / 1 / ≥2 正交规则）**：
   - 不设显式 `defaults {}` 块；`sandbox`、`harness`、`model_provider` 三个运行维度**完全正交**，按 Root Module 中的声明数量各自独立推导：
     - **`sandbox`**（容器环境）：`0` 个在 Plan 期报错（所有会话必须在沙箱容器内运行）；`1` 个自动绑定给省略 `sandbox` 的消费块；`≥ 2` 个要求显式指定 `sandbox = sandbox.<name>`。
     - **`harness`**（Agent 驱动插件，基于 `hashicorp/go-plugin`，**无任何内置特例**）：与 `sandbox` 规则完全一致——`0` 个在 Plan 期报错（所有 Agent 会话必须绑定显式声明的 `harness` 插件，包括 `sofa-harness-copilot`、`sofa-harness-agy` 等全部走统一外部插件机制）；`1` 个自动绑定给省略 `harness` 的消费块；`≥ 2` 个要求显式指定 `harness = harness.<name>`。
     - **`model_provider`**（模型推理端点与凭据）：`0` 个传空（由所选 `harness` 使用其自身默认提供方/认证）；`1` 个自动绑定给省略 `model_provider` 的消费块（**显式写 `model_provider = null` 可豁免继承**，便于同一配置中异构 `harness` 走各自原生认证）；`≥ 2` 个要求显式指定或写 `null`。
     - 凡触发 `1` 个自动绑定的引用，均在 `InitConfig` 阶段自动注入遍历属性以补齐隐式 DAG 依赖边；未覆盖的子 `module` 自动继承 Root 单例。
   - `worker.upstream` 与 `merge.upstream` **始终必填**（不参与默认推导，防止漏写静默断开前序工序链路）；`preserve.url` 在 Root 仅有 1 个 `source` 时可省略并自动关联。`upstream` 的取值契约见 §3 第 2.2.3 节「`upstream` 引用契约」。`upstream` 是唯一的工序链上游声明方式，不提供任何兼容别名。
3. **结构化输出与非 Git 产物交接（对齐 `r42`）**：
   - 机械校验与结构化终止输出通过 `go_tool` / `external_tool` + `terminate_tool_id`（或 `tool_use { terminate = true }`）完成，结果暴露在 `worker.<name>.result`（HCL 内消费结构时配合 `jsondecode` 或保类型的 `jsondecodewithtype`）。
   - 跨工序、跨机器供下游读取的非 Git 文件或目录，必须由流程作者通过 `artifact "<name>"` 显式声明，下游通过 `import_artifact "<name>"` 导入授权后读取。

---

## 2. 顶层块清单

### 2.1 与 `r42` 1:1 对齐复用的块

- `variable "<name>"`：必填 `type`，可选 `description`、`default`、`sensitive`、`validation`。
- `locals`：局部派生值（`local.<name>`）。
- `output "<name>"`：`value`、可选 `description`、`sensitive`。
- `module "<name>"`：`source`（本地相对目录或 `go-getter` 地址）、可选 `parallelism`、`timeout` 及子模块输入变量。
- `model_provider "<name>"`：`type`（`openai` | `azure` | `anthropic`）、`endpoint`、可选 `wire_api`、`transport`、`headers`、`api_key` / `api_key_ref` / `bearer_token` / `bearer_token_ref`（至多其一）、可选嵌套 `retry`。
- `mcp_server "<name>"`：`tools`、可选 `resources`、`timeout`，以及必选其一的 `http` 或 `stdio` 嵌套块；对外暴露 `.tool_ids` 与 `.resource_ids`。
- `go_tool "<name>"`：`description`、`source`、可选 `dependencies`、`postcondition`；对外暴露确定性 `.id`。
- `external_tool "<name>"`：`description`、`program`、`input_type`、`output_type`、可选 `working_dir`、`postcondition`；对外暴露确定性 `.id`。

---

### 2.2 `sofa` 专属顶层块

#### 1) `source "<name>"` 与 `preserve "<name>"`

```hcl
source "project" {
  url         = var.repository_url
  branch      = var.source_branch
  token_ref   = "GITHUB_TOKEN" # 可选：Apply 期由宿主机 sofa-worker 读取，绝不注入容器
  ssh_key_ref = null           # 可选：与 token_ref 互斥
}

preserve "final_implementation" {
  # `branch` 与 `upstream` 互斥（必须且只能声明其一）。
  branch = worker.implement.work_branch
}

# 推荐写法：直接引用产出分支的块，`url` 自动由 `upstream` 推导（多 source 的 Root 模块也无需重复写 url）。
preserve "reviewed_slice" {
  upstream = worker.review
}

preserve "pre_merge" {
  upstream = merge.pre # 接受的块类型：worker / merge / serialized_worker
}
```

`preserve` 的分支来源契约：

- `branch` 与 `upstream` 至多其一：同时声明 → `preserve %q cannot set both branch and upstream`；都不声明 → `preserve %q MUST declare branch or upstream`。
- `upstream` 只接受 `worker` / `merge` / `serialized_worker` 块对象；`upstream = source.project` → `preserve "x".upstream must not reference a source block; source branches are protected by the source block itself`；`{ source = source.project, ref = "..." }` 回退字面量 → `preserve "x".upstream must not use a { source, ref } fallback literal; reference worker.<name>, merge.<name>, or serialized_worker.<name> directly`。
- 省略 `url` 时：声明 `upstream` 则自动注入 `<upstream>.url`（**不要求 Root 恰好 1 个 source**）；仅声明 `branch` 时保持旧行为，需 Root 恰好 1 个 `source`，否则报 `preserve %q omits url, but no source block is declared in %s` 或 `preserve %q omits url, but multiple source blocks are declared in %s (%s); set url explicitly`。
- 显式 `url` 与 `upstream` 的仓库不一致时报 `preserve %q url %q must match upstream url %q`。
- `branch` 字符串形态的 `branch_expr` 行为完全不变（Apply 期按原表达式重算）。

字符串形态（字面量与表达式均可，`branch` 形态要求 Root 模块恰好 1 个 `source`，或用 `url` 显式指定仓库）示例如下：

```hcl
# 表达式形态：Apply 期按指定实例（如 dynamic_worker 展开实例）的 `work_branch` 重算。
preserve "reviewed" {
  branch = worker.review.work_branch
}
```

#### 2) `sandbox "<name>"` 与 `harness "<name>"`

```hcl
sandbox "go_env" {
  runtime = "podman" # "podman" | "docker" | "nerdctl" | "katacontainer" | "kirk" | "host"
  # driver 仅 runtime = "katacontainer" 可配置："nerdctl"（默认） | "docker"
  image   = "ghcr.io/lonegunmanb/sofa-go:1.27"
  network = "bridge" # 默认 "bridge"；可配置 "bridge" | "none" | "host"

  mount {
    source    = "/var/cache/sofa/gomod"
    target    = "/go/pkg/mod"
    read_only = true
  }

  # 可选：仅 Podman 支持的 overlay 挂载；等价于 `podman run -v <source>:<target>:O`。
  # 源目录作为只读 lower layer，容器内写入进入临时 overlay upper layer，容器销毁后丢弃。
  mount {
    source  = "/var/cache/sofa/toolchain"
    target  = "/opt/toolchain"
    overlay = true
  }

  resources {
    cpus   = "4"
    memory = "8g"
  }
}

# 宿主直跑：不启动任何容器运行时，worker 直接在 sofa-worker 进程所在宿主机上执行。
# 仅允许单节点 `sofa server --dev`；分布式服务端与非 dev worker 会拒绝该配置。
sandbox "host_dev" {
  runtime = "host" # 唯一可省略 image 的 runtime
  network = "host" # 可省略，默认且唯一允许值 "host"
}

# 对齐 tflint 插件声明机制，基于 hashicorp/go-plugin (gRPC) 接入任意语言 Agent Harness（无内置特例），与 model_provider 完全正交
harness "agy" {
  source      = "github.com/lonegunmanb/sofa-harness-agy" # 可选：与 version 成对出现（两者均省略时走本地 <plugin_dir>/sofa-harness-<name>）
  version     = "0.1.0"                                   # 精确语义化版本号，不带前缀 "v"
  signature   = "auto"                                    # "auto"(默认) | "attestation" | "pgp" | "none"
  signing_key = null                                      # signature = "pgp" 时必填

  # 可选：省略时默认走本机已登录的 `agy acp`（OAuth 模式）；传入 GEMINI_API_KEY 时走 key/SDK 模式
  env_refs = {
    GEMINI_API_KEY = "GEMINI_API_KEY"
  }

  options = {
    mode = "auto" # "auto"(默认) | "acp" | "key"
  }
}

# OpenAI Codex CLI 插件（Stage 9 Track B，自带 rust-v 系列静态 CLI，无需宿主预装）
harness "codex" {
  options = {
    auth_mode   = "host" # "host"(复用本机 `codex login` 的 CODEX_HOME/Keyring) | "provider"(注入 model_provider 凭据)
    codex_home  = null   # 可选：覆盖宿主 CODEX_HOME 探测（仅 auth_mode = "host" 生效）
    wire_api    = "responses" # "responses"(默认) | "completions"；"completions" 会被明确拒绝并返回 400
  }
}

# Anthropic Claude Code 插件（Stage 9 Track B，自带 CPython + claude-agent-sdk + `_bundled/claude`）
harness "claude" {
  options = {
    auth_mode = "host" # "host"(复用本机 `~/.claude` / OS Keychain 登录) | "provider"(经 loopback 认证代理注入凭据)
  }
}
```

`harness "codex"` / `harness "claude"` 凭据矩阵（Stage 9 Track B 冻结契约）：

- `auth_mode = "provider"`：只从 `provider` 块读取凭据，**不**触碰宿主 `~/.codex` / `~/.claude`；`harness.env_refs` 出现任何 provider 凭据键即报错，避免双重凭据来源。
- `auth_mode = "host"`：**强制** `sandbox { runtime = "host" }`（`docs/stage9/codex-and-claude-harness-plugins-design.md` §凭据矩阵）。容器内会话直接 `401`，且 `harness options` 无法覆盖该判定（不存在 options 测试后门）。
- Codex 宿主模式以**只读**方式复用原 `CODEX_HOME`：会话设置全部通过 `-c key=value` 传给 `codex app-server`，并对宿主 `config.toml` 中已存在的 `[mcp_servers.<name>]` 逐个追加 `-c mcp_servers.<name>.enabled=false` 做反污染；`<CODEX_HOME>/config.toml` 字节级不变。
- Claude 插件自带 CPython 与 `_bundled/claude`（`manylinux_2_17`），因此容器基础镜像必须 **glibc**（文档/Tier 2 固定 `docker.io/library/golang:1.27`，禁止 alpine）；安装产物保证无符号链接、入口 `0755`。

`runtime = "host"` 契约（宿主直跑）：

| 项 | 规则 |
| --- | --- |
| `image` | 必须省略；显式写出（即使 `""`）报错 `sandbox with runtime "host" must not set image` |
| `mount {}` | 不允许，报错 `sandbox with runtime "host" must not declare mount blocks` |
| `resources {}` | 允许；与容器 sandbox 复用同一套 `cpus` / `memory` / `device` 与 `constraint` / `affinity` 校验（见下方「sandbox 调度契约」），至多 1 个 |
| `network` | 可省略，默认 `"host"`；显式非 `"host"` 值报错 `sandbox with runtime "host" only supports network = "host"` |
| 工件路径 | `artifact("<name>").path` 为相对路径 `.sofa/artifacts/<rel_path>`，其中 `<rel_path>` 是 `artifact` 的 `path`（如 `path = "logs/summary.md"` → `.sofa/artifacts/logs/summary.md`）；`import_artifact("<name>").path` 为 `.sofa/imports/<rel_path>`，`<rel_path>` 是 `import_artifact` 的 `path`，省略时默认取导入名 `<name>`。容器 runtime 的规范绝对路径为 `/.sofa/rw/artifacts/<rel_path>` 与 `/.sofa/ro/imports/<rel_path>`（Hybrid `2+K` 双安全域：`/.sofa/ro:ro` + `/.sofa/rw:rw` + 按 `HostDir` 去重的 `/.sofa/harness/h<i>:ro`）；历史 `/.sofa/artifacts/<rel_path>`、`/.sofa/imports/<rel_path>` 路径保持向后兼容（校验器双前缀放行；root 镜像启动时 best-effort 创建 `/.sofa/{artifacts,imports,bundle,qc-repros,prev_epoch}` 兼容软链，`USER nonroot` 镜像静默跳过并由规范路径兜底） |
| 允许范围（双侧闸门） | 需要**控制面**与**执行 worker** 双侧显式授权。<br>**控制面**：`sofa server --dev` 恒为允许（单节点行为 100% 向后兼容，`--dev` 最后生效、覆盖 `--allow-host-sandbox` 与环境变量）；分布式服务端必须 `--allow-host-sandbox` 或 `SOFA_ALLOW_HOST_SANDBOX=true`，否则 `POST /api/v1/runs`（含 `fork` 派生运行）返回 `422 sandbox runtime "host" requires "sofa server --dev" or "--allow-host-sandbox"`。取值优先级：`--dev` > `--allow-host-sandbox` > `SOFA_ALLOW_HOST_SANDBOX` > `false`（fail closed；环境变量非法值直接报错并指明变量名）。<br>**Worker**：`sofa worker --allow-host-sandbox`（或 dev worker）才允许执行宿主 sandbox，否则 `start_node` / `run_merge_candidate` / `execute_action` 工具 / `poll_trap` 探测一致拒绝。`sofa worker` **不读取** `SOFA_ALLOW_HOST_SANDBOX`：每台机器的授权必须由该机器操作者显式给出。 |
| 能力广播 | 仅当 worker 被授权时才在注册的 `runtime` 属性中附带 `host`（例如 `docker,host,podman`）；registry 持久化该 `allow_host_sandbox` 能力，`RequireHostSandbox` 的槽位申领只匹配具备该能力的 worker，若池内无此类 worker 则返回 `Granted:false` 与 `no healthy worker allows host sandbox execution (requires --allow-host-sandbox)`（保持 `QUEUED_SLOT` 重试，绝不回退到仅容器 worker） |
| 平台匹配 | 宿主 sandbox 的槽位申领会清空容器 `RequiredArch`：任务直接跑在 worker 机器上，起决定作用的是该 worker 自身的 `GOOS/GOARCH`（如 `darwin/arm64` 原生 worker），而非容器平台；非宿主申领的 `RequiredArch` 语义不变 |
| 临时目录 | `sofa server --dev --temp-dir <path>` 覆盖 worker 临时根（默认 `<state-dir>/worker-tmp`） |
| 执行引擎 | `sandbox.runtime = "host"` 的 `Exec` 与 `gatekeeper` 由宿主引擎执行（无容器、`detect` 返回宿主 `GOOS`/`GOARCH`）；`gatekeeper.working_dir` 相对宿主工作目录解析，绝对路径与 `..` 越界一律拒绝；参数中指向仅存在于 bundle 的 `config/...` / `modules/...` 路径会重写为宿主 bundle 路径 |
| 宿主工作区 | 宿主 phase 的工作区为 `<execRoot>/workspace`；`imports` / `artifacts` 位于工作区内 `.sofa/imports`、`.sofa/artifacts`（均 `0700`）；初始化后幂等写入 `<workspace>/.git/info/exclude` 的 `/.sofa/` 行（保留既有行、去重、按 CRLF 归一化、临时文件 + rename 原子写入、`0644`，绝不改 `.gitignore`），使 `.sofa/**` 永不可提交 |
| `.sofa/**` 授权 | 宿主 phase 的每次 `StatusPaths` 校验（`post-freeze`、`ValidateWorkspaceForHandoff`、`rollbackUnauthorizedIfPresent`）都额外传入 `.sofa/` 禁用前缀：即使 `writable_paths = ["**"]` 或 agent 使用 `git add -f`，进入索引的 `.sofa/**` 仍判定为未授权并被回滚。同一个禁用前缀闸门也在**每一次 checkpoint 写入之前**执行（`CheckpointFn` 的常规摘要、等待人类决策的暂停 checkpoint、以及升级 checkpoint）：`writable_paths` 省略（`nil`，即不限制）时同样生效，因此 `.sofa` 不会进入 `sofa/ckpt/*` 或 `sofa/work/*` |
| QC 隔离（宿主） | QC 在 `<execRoot>/qc-workspace-r<n>` 中执行：`git clone --depth=1 --no-local <file://...>`（必须存在 `.git/shallow`，否则报错；路径按段 `url.PathEscape` 转义后再拼成 `file://` URL），再同步未提交的增/改/删；随后把**本 phase Work 实际使用的 artifact / import 目录**复制进克隆（宿主 Work 为 `<workspace>/.sofa/{artifacts,imports}`，容器 Work 为 `<execRoot>/sofa-rw/artifacts` 与 `<execRoot>/sofa-ro/imports`，源目录缺失直接报错而不是当作空目录）；宿主机权限链固定为 `<execRoot>` `0700`、`<execRoot>/sofa-ro` 与 `<execRoot>/sofa-rw` `0755`（严禁 `0700` 导致非 root 容器 UID 无法 traverse，也严禁 `0777`）、`<execRoot>/sofa-rw/tool-ipc` 及各角色子目录 `0711`、`<execRoot>/sofa-rw/qc-repros` `0777`、`<execRoot>/sofa-ro/engine-tls` `0711`（仅 `ca.pem`/`cert.pem`/`key.pem`），并把 `/.sofa/` 追加到克隆的 `.git/info/exclude`；`qc.gatekeeper` 与只读 LLM QC 都只看到克隆，主工作区从不交给 QC |
| QC 快照 | 克隆基线快照在 **gatekeeper 之前**采集，并在 `RunGatekeepers` 返回后**立刻**校验（先于 `error` / `failure` / `rework` / gatekeeper 耗尽的 `fallback` 任一出路被处理），以及每轮只读 LLM QC 之后再次校验，因此 gatekeeper 对克隆的任何改动同样判定为篡改；快照覆盖常规文件（SHA-256 + 权限位）、目录（存在性与权限位）、符号链接（记录链接目标字符串，不解引用、不拒绝）与其他类型，仅排除克隆根下的 `.git` 元数据目录（嵌套 `.git` 目录仍在覆盖范围）；任一新增加/修改/删除/改权限/链接重定向都导致 `worker runner: qc workspace tampered during read-only QC round <n>: <path>`（按路径字典序取首个）并判定本轮失败 |
| QC 不可回写（宿主） | `git clone` 会原样检出被跟踪的符号链接，而宿主 QC 克隆与主工作区是 `<execRoot>` 下的兄弟目录，故形如 `../workspace/...` 的链接可以解析回被发布的工作区；宿主模式不使用 jail，因此改为**双重基线**：克隆之前先用同一快照规则记录 `<workspace>`、artifact 目录与 import 目录（去重、固定 `workspace`→`artifacts`→`imports` 顺序）的基线，在 gatekeeper 之后、每轮 LLM QC 之后以及无 gatekeeper 的轮次中与克隆基线一起校验；任何写入都导致 `worker runner: qc mutated the work workspace during read-only QC round <n>: <label>: <path>`，在写 checkpoint 或发布 artifact 之前失败 |
| skill 目录（宿主） | `hostMode` 下 `config/...`、`modules/...`、`external_skills/...` 解析为 `<BundleDir>/...` 绝对路径，`.sofa/imports/...`、`/.sofa/imports/...`（历史）与 `/.sofa/ro/imports/...`（规范双安全域前缀）解析为 `<ImportsDir>/...` 绝对路径，其余相对路径解析为 `<workspace>/...`；`disabled_skills` 裁剪后仍复制到 `<StageRootDir>/dir-<n>`（保留 `+x`），宿主模式把该绝对目录放入 `SkillDirectories`（不加 `/.sofa/skills/` 前缀），容器模式行为不变；兼容路径重定位之后，仍然落在所有允许根（`BundleDir`、工作区、`imports`、或某个 sandbox mount 源目录）之外的**绝对** skill 目录直接报错 `worker runner: skill_directories entry %q is outside the permitted host roots (bundle, workspace, imports, or a sandbox mount source)`，不会被当作宽容缺失 |
| 引用路径校验（宿主） | 宿主模式 `QuotePaths` 接受工作区相对路径、`.sofa/imports/<rel>`、`.sofa/artifacts/<rel>`，以及位于 `BundleDir` 或任一宿主 skill 目录内的绝对路径（`filepath.Rel` 判定不越界）；其余绝对路径、`..`、`.git` 段、符号链接、目录、以及容器前缀 `/workspace/`、`/.sofa/bundle/`、`/.sofa/ro/bundle/`、`/.sofa/ro/imports/`、`/.sofa/imports/` 一律拒绝；容器模式同时接受规范 `/.sofa/ro/{imports,bundle}/...` 与历史 `/.sofa/{imports,bundle}/...` 前缀，并拒绝前缀边界逃逸（如 `/.sofa/ro/imports-evil/...`、`/.sofa/rw/artifacts-evil/...`） |
| 宿主环境 | harness 子进程与宿主命令继承净化后的宿主环境：精确剔除 `APP_API_TOKEN`、`SOFA_API_TOKEN`、`SOFA_HARNESS_PLUGIN`、`PLUGIN_*`、`GIT_DIR`、`GIT_WORK_TREE`、`GIT_INDEX_FILE`、`GIT_TERMINAL_PROMPT`（键名大小写不敏感），再叠加显式 `env` / `env_refs` / `api_key_ref`；`PATH`、`SYSTEMROOT`、`USERPROFILE`、`HOME` 永不剔除 |
| Windows 入口 | Windows 宿主插件按 `sofa-harness-<name>.exe` → `.cmd` → 裸名 顺序探测（必须为常规文件，拒绝符号链接）；安装布局为 `<plugin-dir>/sofa-harness-<name>/<os>_<arch>/`，共享节点容器内插件入口按宿主机 `HostDir` 去重为 `/.sofa/harness/h<i>/<file>`（`i ∈ [0, K-1]`，`1 <= K <= 4`，全部 `:ro`；保留 `/.sofa/harness` 前缀以维持 `sofa-harness-codex` / `sofa-harness-claude` 在无 `/.dockerenv` 的 containerd 运行时下的容器检测守卫），宿主路径为解析出的绝对路径 |

`runtime` 为容器 runtime（`podman` / `docker` / `nerdctl` / `katacontainer` / `kirk`）时，`image` 必填、非空且不含空白字符，`network` 默认 `"bridge"`。

##### `sandbox { mount { overlay = true } }`（Issue #206）

`mount` 块支持可选布尔属性 `overlay`（默认 `false`）。该能力仅用于 `runtime = "podman"`：Plan 期保留 `mounts[].overlay` 到 `.sofaplan`，执行期由 `nib/sandbox/runtime` 渲染为精确的 `-v <source>:<target>:O`（不会影响同一 sandbox 中普通挂载的 `:ro`/`:rw` 模式）；`sofa diverge` 导出 HCL 时原样保留 `overlay = true`。由于 Podman 只在 `-v` 冒号分隔语法中解析 `:O`，overlay 挂载的 `source` 与 `target` 均不得包含 `:`；不满足该约束时在 Plan/启动前显式报错，绝不会回退为 Podman 拒绝的 `--mount ...,O` 参数。普通只读挂载的 `--mount type=bind,...,readonly` 冒号路径兼容性保持不变。

| 配置 | 结果 |
| --- | --- |
| `overlay = true`（省略 `read_only`） | 合法；`read_only` 有效值为 `false`，Podman 参数为 `-v <source>:<target>:O` |
| `overlay = true` + `read_only = false` | 合法；同上 |
| `overlay = true` + `read_only = true` | Plan 期拒绝：`sandbox mount "<target>" cannot combine overlay = true with read_only = true` |
| `overlay = true` + `runtime != "podman"` | Plan 期拒绝：`sandbox mount "<target>": overlay = true is only supported with runtime = "podman"`（`host` 本就禁止任何 `mount` 块） |
| `overlay = true` + `source` 或 `target` 含 `:` | Plan/启动前拒绝：`sandbox mount "<target>": overlay = true requires colon-free source and target paths because Podman renders overlay mounts as -v <source>:<target>:O` |
| `overlay = false`（默认） | 保持既有契约：`read_only` 默认 `true`，且显式 `read_only = false` 仍被拒绝 |

`overlay = true` 的挂载在容器停止后不会把写入回写宿主机源目录，适合 Go module cache、工具链等“容器内可写、宿主机只读共享”的缓存目录。普通只读挂载仍应使用 `read_only = true`。

隔离内核 runtime（`katacontainer`）额外强制 `network = "bridge"`：主沙箱运行在独立内核（Kata L1 MicroVM）中，只有 `bridge` 才能承载 harness 插件所需的 `-p 127.0.0.1::19500` 回环端口转发，任何其它取值在 Plan 期报错：

```text
sandbox with runtime "katacontainer" only supports network = "bridge" (got "none"): isolated-kernel runtimes require loopback port forwarding for harness plugins
```

隔离内核 runtime 直接映射到对应 OCI runtime handler（`katacontainer` → `--runtime io.containerd.kata.v2`），并且**永不**接受 `--privileged`（Kata 4.4.0 下 `--privileged` 注入宿主机全部 `/dev/*` 会触发 `containerd-shim-kata-v2` 的 VFIO `get_host_path` 崩溃）。

##### `sandbox { driver = "nerdctl" | "docker" }` 隔离内核容器驱动选择

可选属性 `driver` 只对 `runtime = "katacontainer"` 生效，用于选择实际调用哪个容器 CLI 启动 Kata L1 MicroVM：

| `runtime` | `driver` | 生效 CLI（`CLIBin`） | 判定 |
| --- | --- | --- | --- |
| `katacontainer` | 省略 / `""` / `"nerdctl"` | `nerdctl` | 通过（向后兼容，默认行为不变） |
| `katacontainer` | `"docker"` | `docker` | 通过（Docker Engine 23+ 从 `PATH` 解析 `containerd-shim-kata-v2`） |
| `katacontainer` | 其它任意值 | — | Plan 期拒绝：`sandbox driver must be "nerdctl" or "docker" for runtime = "katacontainer" (got "<value>")` |
| `podman` / `docker` / `nerdctl` / `kirk` / `host` | 非空 | — | Plan 期拒绝：`sandbox attribute driver is only supported when runtime = "katacontainer" (got runtime = "<runtime>")` |

`driver` 取值在解码后做 `trim` + 小写归一化，全空白字符串等同于省略（默认 `nerdctl`）。两种驱动都保持 `OCIRuntime = "io.containerd.kata.v2"` 与 `IsolatedKernel = true`，因此 `container_nesting` 的 `sofa-net-<hash>` CNI 网桥、RSA-4096 mTLS Sidecar、`docker.ext4` loop 挂载与 `-p 127.0.0.1::19500` 插件端口发布行为完全一致；唯一差异是 `CLIBin`，以及 `nerdctlPortAllocMu` 只在 `CLIBin == "nerdctl"` 时参与端口分配互斥。

`driver` 会随 `.sofaplan` 序列化（节点 `sandbox` 配置的 `driver` 键）被 `applyeval` 与 `sofa diverge` 的 HCL 导出原样保留；旧计划缺失该键时按 `""` 解码并回落到 `nerdctl`。

**调度契约**：worker 除广播 `runtime` 集合外，还广播 `kata.driver` 集合（升序去重、逗号连接，如 `docker` / `nerdctl` / `docker,nerdctl`）。`SchedulerDemandFor` 对 `katacontainer` 沙箱隐式注入两条约束——`{runtime, set_contains, katacontainer}` 与 `{kata.driver, set_contains, <生效 driver>}`——保证 `driver = "docker"` 的任务绝不会被调度到仅支持 `nerdctl` 的 worker（反之亦然）。非隔离内核 runtime 不注入 `kata.driver`。

**探测契约**：Docker + Kata 能力**不再**只依赖 `docker info` 的 `.Runtimes` 注册表（Docker Engine 23+ 会直接从 `PATH` 调用 `io.containerd.kata-v2` 而无需 `daemon.json` 注册）。`internal/sysinfo` 独立探测两条链路：`nerdctl` CLI + 宿主机/VM 内 `containerd-shim-kata-v2` + `/dev/kvm`（与 `internal/sysinfo/nested_virt.go` 一致）判定 `nerdctl` 驱动；`docker` CLI + 上述 shim/KVM 证据，或 `docker info` 中显式的 Kata runtime 注册（`daemon.json`），判定 `docker` 驱动。两条链路互不依赖。

**Mount 预算**：Issue #40 的 `nerdctl/mounts` label 4,096 字节上限只在该沙箱生效驱动为 `nerdctl` 时校验；`driver = "docker"` 时跳过（Docker 不使用该 label 序列化 mount）。

##### `sandbox { container_nesting { ... } }` 嵌套容器引擎契约

`sandbox` 块至多声明 1 个可选 `container_nesting` 块，用于为 Workspace 内启动的隔离 Sidecar 声明嵌套容器引擎（sidecar 引擎本体由 Stage 5 后续切片实现，本切片只冻结 HCL 契约、计划序列化与系统提示词）。

```hcl
sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/lonegunmanb/sofa-go:1.27"

  container_nesting {
    runtime         = "docker"                     # 可选："podman"(默认) | "docker"
    image           = "docker:27-dind-rootless"    # 可选：默认见下表
    privileged      = false                        # 可选：默认 true
    startup_timeout = "1m"                         # 可选：默认 "45s"，必须是 > 0 的 Go duration
    registry_mirror = "https://mirror.example.com" # 可选：必须是绝对 http(s) URL

    env = {                                        # 可选：仅转发给嵌套引擎 Sidecar 的非敏感字面量环境变量
      HTTP_PROXY = "http://proxy.internal:8080"
    }
    env_refs = {                                   # 可选：目标环境变量名 -> 宿主托管 secret/env 名称
      HTTPS_PROXY = "HOST_HTTPS_PROXY"
    }

    resources {
      cpus   = "2"
      memory = "4g"
    }
  }
}
```

确定性的默认值推导（`internal/sandbox/spec` 单一纯函数实现，Plan 期与 `SandboxConfig()` 共用）：

| 字段 | 省略时 | 说明 |
| --- | --- | --- |
| `runtime` | 隔离内核 runtime（`katacontainer`）→ `"docker"`；外层 `runtime = "docker"` → `"docker"`；其余容器 runtime → `"podman"` | 内层仅允许 `"podman"` / `"docker"`，`nerdctl` 一律拒绝；隔离内核 runtime 只允许 `"docker"` |
| `image` | 隔离内核 runtime → `docker:27-dind`；有效内层 runtime 为 `docker` → `docker:27-dind-rootless`；否则 `quay.io/podman/stable:v5.4` | 必须非空且不含任何 `unicode.IsSpace` 字符。隔离内核 runtime 使用带 `dind` 包装器的 `docker:27-dind`（需要 Guest 内 `losetup`/`iptables` 完整能力） |
| `privileged` | `true` | 仅 UDS 路径的隔离 Sidecar 可 privileged；**隔离内核 runtime 一律忽略该字段**，Sidecar 固定 `--cap-add all --security-opt seccomp=unconfined` 且永不 `--privileged` |
| `startup_timeout` | `"45s"` | `time.ParseDuration` 可解析且 `> 0`；隔离内核 runtime 用它推导 Sidecar 内部等待 mTLS 证书的轮询次数 |

显式书写的 `runtime` / `image` / `startup_timeout` / `registry_mirror` **按原样使用，不裁剪空白**：前后空白不会被 `TrimSpace` 悄悄规范化，而是由 `SandboxConfig.Validate()` 直接拒绝（例如 `image = " bad-image "` 报 `sandbox container_nesting image must not contain whitespace`，`registry_mirror = " https://mirror.example.com "` 报 `sandbox container_nesting registry_mirror must be a valid http(s) URL`）。只有省略字段才取默认值。

兼容矩阵与 Plan 期拒绝（全部在 `sandbox` 块 `ExecuteDuringPlan` 阶段报错，`plan` 失败）：

| 外层 `runtime` | `container_nesting` | 结果 |
| --- | --- | --- |
| `podman` / `docker` / `nerdctl` | 允许 | 通过（UDS Sidecar 路径） |
| `katacontainer` | 允许，但内层 `runtime` 只能是 `"docker"` | 通过（专属 CNI 网桥 + RSA-4096 mTLS Sidecar 路径，见下节） |
| `kirk` | 拒绝 | `sandbox container_nesting is only supported with runtime podman, docker, nerdctl, or katacontainer (got "kirk")` |
| `host` | 拒绝 | `sandbox container_nesting is only supported with runtime podman, docker, nerdctl, or katacontainer (got "host")` |
| `katacontainer` + 内层 `podman` | 拒绝 | `sandbox with runtime "katacontainer" only supports container_nesting runtime "docker" (got "podman")` |

即使 `runtime = "host"` 在 `ExecuteDuringPlan` 中先走宿主直跑分支，声明 `container_nesting` 仍以同一条消息拒绝。其余精确报错：

| 场景 | 报错 |
| --- | --- |
| 超过 1 个 `container_nesting` 块 | `sandbox must have at most one container_nesting block` |
| `container_nesting` 内超过 1 个 `resources` 块 | `sandbox container_nesting must have at most one resources block` |
| 内层 `runtime` 非 `podman` / `docker` | `sandbox container_nesting runtime must be podman or docker` |
| 内层 `image` 为空 | `sandbox container_nesting image is required` |
| 内层 `image` 含空白字符 | `sandbox container_nesting image must not contain whitespace` |
| `startup_timeout` 无法解析或 `<= 0` | `sandbox container_nesting startup_timeout must be a positive duration` |
| `registry_mirror` 非绝对 http(s) URL | `sandbox container_nesting registry_mirror must be a valid http(s) URL` |
| `registry_mirror` 含 `user:pass@` 用户信息 | `sandbox container_nesting registry_mirror must not include credentials` |
| `env` / `env_refs` 键不满足 `^[A-Za-z_][A-Za-z0-9_]*$` | `sandbox container_nesting env key %q is not a valid environment variable name` / `sandbox container_nesting env_refs key %q is not a valid environment variable name` |
| `env` 值为空或仅空白 | `sandbox container_nesting env value for key %q must not be empty` |
| `env` 值包含换行或 NUL | `sandbox container_nesting env value for key %q must not contain newlines or NUL bytes` |
| `env_refs` 值为空或仅空白 | `sandbox container_nesting env_refs value for key %q must not be empty` |
| `env_refs` 值非合法环境变量名 | `sandbox container_nesting env_refs value %q for key %q is not a valid environment variable name` |
| 同一键同时出现在 `env` 与 `env_refs` | `sandbox container_nesting env and env_refs must not both set %q` |
| `env` / `env_refs` 元素非字符串或为 null | `sandbox container_nesting env value for %q must be a string` / `must not be null`（`env_refs` 同形） |

`registry_mirror` 约束：`net/url.Parse` 必须成功，`Scheme` 仅为 `http` 或 `https`，`Host` 非空，不含空白字符，且**严禁**出现 userinfo（永不支持在 HCL 中明文硬编码镜像仓密码；凭证必须走 `env_refs` 等宿主注入通道）。

`env` / `env_refs` 语义：两者均省略时保持历史行为不变；`env` 是只属于嵌套引擎 Sidecar 的非敏感字面量，`env_refs` 沿用 `harness.env_refs` 约定（目标环境变量名 → 宿主托管秘密名）。`.sofaplan` 只保存 `env` 字面量与 `env_refs` 的名称映射，**永不**写入解析后的秘密值。`ExtractPlanEnvRefs` / `ExtractNodeEnvRefs` 为 `worker`（含 `dynamic_worker` / `serialized_worker`）与 `merge` 节点收集被引用的托管秘密名（不返回目标键名），派发期按请求范围解析并进入 `ResolvedEnv` / `SecretKeys`，由既有日志与报告脱敏链路清除秘密值。运行时将 `env` 字面量与解析后的 `env_refs` 合并（解析值覆盖同名项），按字典序以 `-e KEY=VALUE` 转发给 UDS 与隔离内核两条路径的 Sidecar 容器；外层 Podman 仍保持 `--http-proxy=false` 以防止 Podman 将宿主代理改写为不可达的网关地址。Worker / QC / Gatekeeper 主容器永不下发 `container_nesting` 的 `env` / `env_refs` 值；旧计划缺少这两个属性时解码为空映射。

嵌套 `resources` 复用与外层 `resources` 完全一致的 `cpus` / `memory` 校验（`cpus` 为正有限浮点数，`memory` 匹配容器内存尺寸模式），报错文本同外层（`sandbox resources cpus must be a positive number` / `sandbox resources memory must use a container memory size`）。

权限不变量：Worker / Gatekeeper / QC 主容器**始终非特权**；只有隔离 Sidecar（承载嵌套 `podman` / `docker` 引擎）可以 `privileged = true`，且该特权边界不向主容器扩散。`container_nesting` 不进入 `sandbox.<name>.Value()` 的 `cty.ObjectVal` 形状（保持 `address` / `kind` / `name` / `runtime` / `image` / `network` 六个属性的稳定兼容），计划序列化通过 `SandboxConfig.ContainerNesting` 的 `container_nesting` 属性无损往返。

##### 隔离内核双沙箱契约：`sofa-net-<hash>` CNI 网桥与 RSA-4096 mTLS Sidecar（`:2376`）

外层 `runtime = "katacontainer"` 且声明 `container_nesting` 时，`katacontainer` 的两个平级 L1 MicroVM（非特权主 MicroVM + 独立 Docker Sidecar MicroVM）收敛到**同一套**编排引擎（`internal/sandbox/runtime`）：

```hcl
sandbox "kata_nested" {
  runtime = "katacontainer"
  image   = "ghcr.io/lonegunmanb/sofa-go:1.27"
  network = "bridge"        # 隔离内核 runtime 的唯一合法取值

  container_nesting {
    runtime         = "docker"       # 唯一合法内层 runtime
    image           = "docker:27-dind" # 默认值（带 dind 包装器）
    startup_timeout = "45s"
  }
}
```

| 项 | 冻结契约 |
| --- | --- |
| 网桥 | 每个主容器独占一个 CNI 网桥 `sofa-net-<hash>`（`<hash>` 为主容器名派生的短哈希），Sidecar 与主容器同网桥、**不同**网络命名空间；UDS 路径（`podman` / `docker` / `nerdctl`）完全不变 |
| Sidecar 安全 | 只用 `--cap-add all --security-opt seccomp=unconfined`；`katacontainer` 的主容器与 Sidecar 参数中**永不出现** `--privileged` 与 `/dev/fuse` |
| Sidecar 存储 | Kata 无 `NestingStorageVolume` 时用 `--tmpfs /var/lib/docker:exec`，有 `NestingStorageVolume` 时挂到 `/.sofa/docker-backing:rw` 并在 Guest 内用 64G 稀疏 `ext4` loop 镜像挂到 `/var/lib/docker`（`/dev/loop-control`+`/dev/loop0..7` 按需 `mknod`，脏日志先 `e2fsck -pf`，loop 失败向 `stderr` 告警后回退 `tmpfs`）。**绝不允许**把宿主机卷直挂到 `/var/lib/docker`：Kata 的 virtiofs 会让 `overlay2` 报 `EINVAL` |
| TLS 材料 | `internal/sandbox/runtime` 两阶段 RSA-4096 PKI：`PrepareSidecarTLSBundle` 先在宿主机 `0700` 目录一次性生成 CA/服务端/0600 探针凭据，Sidecar IP 探测到后 `ActivateServerCert(ip)` 只做 `< 2ms` 的服务端证书落盘与 `ready` 标记（全仓零 ECDSA P-256） |
| dockerd | `--host=tcp://0.0.0.0:2376 --tlsverify`（`--tlscacert` / `--tlscert` / `--tlskey` 指向 `/.sofa/engine-tls-server`）；Kata 保留 Guest 内完整桥接网络 |
| 主容器注入 | 零特权、`--network sofa-net-<hash>`、保留 `-p 127.0.0.1::19500`，并注入 `DOCKER_HOST=tcp://<sidecarIP>:2376`、`DOCKER_TLS_VERIFY=1`、`DOCKER_CERT_PATH=/.sofa/ro/engine-tls`（只读挂载 `<execRoot>/sofa-ro/engine-tls`，`0711`，仅 `ca.pem`/`cert.pem`/`key.pem`；`server-key.pem`/`probe-key.pem` 严禁进入 `sofa-ro`）、`SOFA_NESTING_HOST=<sidecarIP>`、`TESTCONTAINERS_HOST_OVERRIDE=<sidecarIP>`、`TESTCONTAINERS_RYUK_DISABLED=true` |
| 端口路由 | `Port(ctx, <main>, 19500)` 只查主容器（Sidecar 不持有插件端口） |
| 清理 | 五步严格逆序：销毁主容器 → Sidecar 内 `chmod -R u+rwX,go+rX /workspace`（归还 UID 0 权限）后销毁 Sidecar → 删除 `sofa-tmp-*` 临时卷（过滤空卷名）→ `network rm sofa-net-<hash>` → 删除宿主机 `sofa-etls-*` PKI 目录；任一启动步骤失败都走同一条回滚，零残留 |

`ContainerNesting != nil` 时，Work 与 QC 的系统提示词在运行时契约章节内自动注入确定性的嵌套引擎说明：预连接的 `unix:///.sofa/engine/engine.sock`（`podman` 模式 `CONTAINER_HOST` 与 `DOCKER_HOST` 同时指向；`docker` 模式仅 `DOCKER_HOST`）、`/workspace` 与 `/tmp` 与嵌套引擎共享、以及嵌套引擎内服务可在 `127.0.0.1:<port>` 直通；同时明确禁止 agent 自行启动常驻后台容器引擎守护进程。

外层 `runtime` 为隔离内核 runtime（`katacontainer`）时，Work 与 QC 提示词统一改为硬件/内核隔离 Sidecar 契约：预连接的 `DOCKER_HOST=tcp://$SOFA_NESTING_HOST:2376`、`DOCKER_TLS_VERIFY=1`、`DOCKER_CERT_PATH=/.sofa/ro/engine-tls`、`TESTCONTAINERS_HOST_OVERRIDE=$SOFA_NESTING_HOST`，`/workspace` 与 `/tmp` 与嵌套引擎共享，嵌套引擎内服务需通过 `$SOFA_NESTING_HOST:<published_port>`（或内层容器 `--network=host` + `$SOFA_NESTING_HOST:<port>`）访问；提示词**不再**出现 `unix:///.sofa/engine/engine.sock`，因为 AF_UNIX `connect()` 无法跨越 Kata virtiofs 边界。

##### `sandbox` 调度契约：`constraint` / `affinity` / `resources.device`

`sandbox` 块（容器 runtime 与 `runtime = "host"` 一致）可声明 `0..N` 个无标签 `constraint {}`、`0..N` 个无标签 `affinity {}`，以及 OUTER `resources {}` 内 `0..N` 个带标签的 `device "<name>" {}`：

```hcl
sandbox "gpu_env" {
  runtime = "podman"
  image   = "ghcr.io/lonegunmanb/sofa-go:1.27"

  constraint {
    attribute = "os"          # 无标签块
    value     = "linux"
  }

  affinity {
    attribute = "meta.pool"
    value     = "gpu-ci"
    weight    = 50
  }

  resources {
    cpus   = "4"
    memory = "8g"

    device "nvidia/gpu" {     # 标签必填
      count = 2

      constraint {
        attribute = "memory"
        operator  = ">="
        value     = "40g"
      }

      affinity {
        attribute = "model"
        operator  = "regexp"
        value     = "H100"
        weight    = 80
      }
    }
  }
}
```

| 项 | 规则 |
| --- | --- |
| `constraint` / `affinity` 标签 | 均无标签；`dynamic "constraint"` / `dynamic "affinity"` 可正常使用 |
| `device` 标签 | **恰好 1 个**（`device "<name>"`）；`dynamic "device"` **不支持**——`golden` 原生展开会丢弃块标签，导致解码报错 `Missing  for device; All device blocks must have 1 labels ().`，请改用静态带标签 `device` 块 |
| `device` 嵌套块 | 仅 `constraint` / `affinity`（同样无标签）；不允许再嵌套 `device` |
| `operator` | 省略或空白 → `"="`；支持 `=` / `!=` / `>` / `>=` / `<` / `<=` / `regexp` / `set_contains` / `version` / `is_set` / `is_not_set` |
| 节点属性白名单 | `os` / `arch` / `hostname` / `cpu.model` / `cpu.cores` / `cpu.nested_virt` / `memory.total` / `runtime` / `kata.driver` / `meta.<非空键>`。`cpu.nested_virt` 是节点侧调度谓词：`SchedulerDemandFor` **绝不**为隔离内核 runtime 隐式注入该约束（Kata 双 L1 MicroVM 与 gVisor Sentry 直接跑在 hypervisor 上），需要嵌套虚拟化的任务必须显式声明 `constraint { attribute = "cpu.nested_virt" ... }`；节点未广播该属性时约束不成立。`runtime` 为升序去重、逗号连接的集合（如 `docker,podman`）；`kata.driver` 同样是升序去重、逗号连接的集合（如 `docker` / `nerdctl` / `docker,nerdctl`），只有具备对应驱动能力的 worker 才会广播，节点未广播该属性时 `kata.driver` 约束不成立（因此 Kata 任务不会被调度到无 Kata 驱动的节点）；`host` 只在 worker 被授权宿主执行时出现（`--allow-host-sandbox` 或 `sofa server --dev` 的内置 worker），因此 `constraint { runtime = "host" }` 天然只在被授权机器上成立 |
| 设备属性白名单 | `vendor` / `type` / `model` / `memory` / `is_mig` |
| `weight` | 必填，非 0 且位于 `[-100, 100]` |
| `count` | 可省略，默认 `1`；必须 `>= 1` |
| 设备名语法 | `gpu`、`<vendor>/gpu` 或 `<vendor>/gpu/<model>`；同一 `resources` 内设备名不得重复 |
| 嵌套 `container_nesting.resources` | 仅 `cpus` / `memory`，声明 `device` 报错 `sandbox container_nesting resources must not declare device blocks` |
| `runtime = "kirk"` | 声明任何 `device` 报错 `sandbox runtime "kirk" does not support resources.device blocks` |
| 属性值 | 禁止 `${...}` 插值；属性名不得为空或包含空白 |

校验在 Plan 期由 `SandboxConfig.Validate()` 与 `SandboxBlock.ExecuteDuringPlan` 共享同一套 helper 完成（`regexp` / `version` 编译委托 `wontonsched.Constraint.Validate`），因此程序化构造的 `SandboxConfig` 与 HCL 报错逐字一致。`.sofaplan` 在节点配置上无损往返 `constraints` / `affinities` / `resources.devices`（含设备级 `constraints` / `affinities`，空列表编码为 typed empty list）；旧计划缺少这些键时解码为空切片。`sandbox.<name>.Value()` 仍保持 `address` / `kind` / `name` / `runtime` / `image` / `network` 六个属性，**不**新增调度属性。

#### 3) `worker "<name>"`

支持 `for_each`、`depends_on`、`precondition`。`upstream` 必填（契约见下方「`upstream` 引用契约」）。对外只读暴露 `.address`、`.kind`（恒为 `"worker"`）、`.name`、`.url`、`.work_branch`、`.commit_sha`、`.result`（配置终止工具时）、`.artifact.<name>`。

> **旧版人工审批开关属性已移除**：`worker` 不再接受取值 `"optional" | "required" | "disabled"` 的人工审批属性。人工评审统一表达为 `after = [trap.human.<name>]`（见「`trap "<type>" "<name>"`」）；任何残留声明都会在 Plan 期由 schema 校验直接拒绝（`unsupported argument ... in worker block`），而不是静默忽略。

```hcl
worker "implement" {
  upstream       = worker.tasks
  sandbox        = sandbox.go_env            # Root 单例时可省略；>=2 个时必填
  harness        = harness.antigravity       # Root 单例时可省略；>=2 个时必填（不可为 null）
  writable_paths = ["cmd/**", "internal/**", "go.mod", "go.sum"]
  ephemeral_writable_paths = ["web/node_modules/**", ".cache/gcl/**"] # 可选：可写但不进入 Git/checkpoint 的临时路径

  model_provider          = model_provider.openrouter # Root 单例时可省略；显式写 null 可豁免继承、走 harness 原生认证
  model                   = var.model
  profile                 = null
  reasoning_effort        = "high"
  system_prompt           = "严格遵循 TDD Red-Green-Refactor 实现任务。"
  prompt                  = "读取 docs/tasks.md 与 ${import_artifact.design.path} 完成实现。"
  timeout                 = "2h"
  permission              = "approve_all"
  max_protocol_attempts   = 10
  checkpoint_every_tool_calls = 50
  checkpoint_interval         = "20m"
  checkpoint_every_rounds     = 5 # 旧字段保留兼容；新阈值任一启用时不再主导触发
  context_window             = 128000 # 可选：会话物理上下文窗口 Token 数（正整数；省略/null 表示 0 并交由运行时默认策略）
  auto_compact_token_limit   = 115200 # 可选：显式自动压缩触发线 Token 数（正整数，且不得大于 context_window）
  read_only_call_cap         = 35     # 可选：Work 阶段单快照只读探索额度（正整数；省略/null 表示 0 并取运行时默认 35）

  tool_ids          = [go_tool.verify_task_done.id]
  mcp_tool_ids      = []
  mcp_resource_ids  = []
  terminate_tool_id = go_tool.verify_task_done.id # 或使用嵌套 tool_use 块
  tool_call_quota   = { bash = 100 }
  allowed_tools     = null
  disallowed_tools  = null
  skill_directories = ["${path.module}/skills"]
  skills            = ["golang-tdd"]
  disabled_skills   = []

  retry {
    lifecycle_retries    = 10
    model_call_retries   = 5
    interval_seconds     = 10
    max_interval_seconds = 180
  }

  import_artifact "design" {
    desc    = "上游获批的技术设计方案"
    sources = [worker.plan.artifact.design]
    path    = "design.md" # 可选：挂载于 /.sofa/ro/imports/design.md（历史 /.sofa/imports/design.md 兼容；${import_artifact.design.path} 返回该容器内绝对路径）
  }

  artifact "test_report" {
    type        = "file"
    path        = "reports/test-summary.json" # 挂载于 /.sofa/rw/artifacts/reports/test-summary.json（历史 /.sofa/artifacts/reports/test-summary.json 兼容；${artifact("test_report").path} 返回该容器内绝对路径，.rel_path 返回相对路径）
    description = "测试摘要"
    required    = true
    non_empty   = true
  }

  # 独立容器 QC 阶段（包含确定性 gatekeeper 与可选 LLM QC Session；sandbox 固定为所属 worker 的 sandbox，不可覆盖；harness / model_provider / model / profile 默认继承并可独立覆盖）
  # 至少声明 1 个 gatekeeper 或非空 criteria；省略 criteria 时仅运行 gatekeeper（不启动 LLM QC Session）
  qc {
    harness                = null # 可选：覆盖为如 harness.antigravity 做跨模型/跨 Harness 独立质检
    model_provider         = null # 可选：显式写 null 可豁免继承父 worker 的 model_provider
    model                  = "claude-opus-4-6"
    profile                = null
    reasoning_effort       = "high"
    max_qc_rounds          = 3
    max_qc_negotiation_rounds = 10 # 可选：整数 >= 0，默认 10；0 表示禁用协商直通既有返工流
    max_gatekeeper_reworks = 3 # 可选：整数 >= 0，默认 3（独立于 max_qc_rounds 计数）
    context_window         = 400000 # 可选：QC 会话物理上下文窗口 Token 数（正整数；异构模型继承规则见下文）
    auto_compact_token_limit = 360000 # 可选：QC 显式自动压缩触发线 Token 数（正整数，且不得大于 context_window）

    # 确定性守门员：在 QC 沙箱内先于 LLM QC 执行命令，校验真实退出码与干净工作树（支持 dynamic "gatekeeper"）
    gatekeeper "unit_test" {
      command                = ["go", "test", "./...", "-count=1"]
      working_dir            = "."
      timeout                = "10m"
      expect_exit_code       = 0
      require_clean_worktree = true
    }

    # 可选：修订分诊（块存在即启用，省略即禁用；支持 dynamic "revise_triage"，for_each = [] 禁用、[1] 启用）
    revise_triage {
      model_provider    = model_provider.fast # 可选：覆盖 QC/worker 继承；显式 null 且未自带有效 provider 时报错
      model             = "gpt-5-mini"
      reasoning_effort  = "high"
      timeout           = "60s"  # 默认 60s，允许 [5s, 5m]
      max_output_tokens = 2048   # 默认 2048，允许 [256, 16384]
      max_consecutive_pedantic_rounds = 2 # 可选：整数 >= 0，默认 2；0 禁用电路熔断；负数报错
      guidance          = "仅当变更触及生产运行时才保留并发/凭据脱敏阻塞项" # 可选字符串；省略等价空串，按 4 KiB 截断并脱敏后注入 <operator_triage_guidance>
    }

    criteria = { # 可选：省略或为 null 时仅执行 gatekeeper，不启动 LLM QC
      both_directions = "验证关闭通知不发送且开启通知仍正常发送。"
    }
  }

  # 显式跨节点受控返工（target 必须为正向 DAG 中的祖先节点）
  fallback "rework_tasks" {
    on          = ["qc_exhausted", "gatekeeper_exhausted"]
    target      = worker.tasks
    max_reworks = 2
    artifacts   = [artifact("test_report")]
  }
}
```

`checkpoint_every_tool_calls` 是跨回合累计的业务工具调用阈值，默认 `50`，必须是正整数；`checkpoint_interval` 是距上次成功 `sofa_checkpoint` 的墙钟时间阈值，默认 `"20m"`，必须是正时长。两者先到先得，任一触发后锁住非 `sofa_checkpoint` 工具；成功写入日记后两个阈值同时重置。`checkpoint_every_rounds` 仅为存量配置向后兼容保留：仅当上述两个新阈值都为零时，才回退到旧的回合/单回合工具调用逻辑。

`ephemeral_writable_paths`（可选，`list(string)`，同样适用于 `dynamic_worker` / `serialized_worker` 元素对象）声明**尝试内临时可写**的工作区相对路径，用于依赖缓存、构建产物等不应提交的内容。它与 `writable_paths` 相互独立：省略时保持持久写作用域不变；声明后这些路径在 Work 沙箱中可写（deepest-literal-root 挂载），但严格排除在以下边界之外：

- **Git 提交与 checkpoint 暂存**：`CommitAllAndPush` / `CommitAllAndPushExcluding` 只暂存持久路径，既有已跟踪的临时路径修改与新生成的临时文件都不会进入 commit tree 或 `sofa/ckpt/*`、`sofa/work/*` 分支；基线无持久变更时 checkpoint 仍返回未提交。
- **未授权路径检查与 `require_clean_worktree`**：`post-freeze`、`ValidateWorkspaceForHandoff`、rollback、workspace probe、gatekeeper 与 gatekeeper `require_clean_worktree = true` 快照都会忽略 `ephemeral_writable_paths` 命中项，但普通越界改动仍会被拒绝并回滚。
- **入口安全（fail closed）**：条目必须是工作区相对 POSIX 路径，拒绝空值、NUL/控制字符、反斜杠、绝对路径、`..` 穿越以及 `.git` / `.sofa` / `.nib` 控制目录；沙箱挂载与会话写入前会逐级 `Lstat` 校验，任何已存在组件为符号链接或父级不是真实目录都会立即报错，绝不跟随到工作区之外。只读角色（`qc` / `qc-negotiation` / Sidecar Ask）不获得临时写权限。

`worker`（含 `dynamic_worker` / `serialized_worker` 元素对象，字段与顶层 `worker` 1:1 对齐）新增三个可选的上下文窗口与只读预算属性；三项均须为正整数，省略或显式 `null` 时计划值为 `0`（表示未显式覆盖、由运行时按平台默认策略决定），显式 `0`、负数、小数或非数字在 Plan/Apply 解码期报错 `<attr> must be a positive integer`：

- `context_window`（`int64 > 0`）：当前会话模型的物理上下文窗口 Token 数（例如 `128000`）。`0` 表示由运行时/插件使用底层上报窗口或平台默认值。
- `auto_compact_token_limit`（`int64 > 0`）：显式自动压缩触发阈值 Token 数（例如 Codex `context_window = 128000` 时的 `115200`）。当它与 `context_window` 同时为正值时必须满足 `auto_compact_token_limit <= context_window`，否则报错 `auto_compact_token_limit (%d) must not exceed context_window (%d)`；`0` 表示由运行时按平台提前压缩系数折算。
- `read_only_call_cap`（`int > 0`）：可写 `worker` Work 阶段单快照封顶只读探索额度（令牌桶容量），`0` 表示运行时默认 `35`。该上限仅作用于承担写职责的 `worker` 会话（含 `deny_feedback_mode = "blind"` 的宿主侧可控中断）；纯只读角色 `qc`、`qc-negotiation` 及 `permission_mode == "read_only"` 的 Sidecar Ask / 只读调研会话自动豁免只读总额上限，仅保留同快照完全等价查询的 3 次重复死循环防呆。因此 `qc` 块不接受 `read_only_call_cap`，声明将在 Plan/Apply 解码期报错 `unsupported argument "read_only_call_cap" in qc block`。

`qc` 块新增两个可选正整数属性：`context_window` 与 `auto_compact_token_limit`（语义与校验规则同上）。QC 的窗口继承执行**异构模型安全规则**：当 `qc.model` 为空（未覆盖）或与父 `worker.model` 相同（忽略首尾空白）时，未显式声明的 `qc.context_window` / `qc.auto_compact_token_limit` 继承父 `worker` 值；当 `qc.model` 切换到与父 `worker` 不同的模型时，默认不继承父窗口（初始置 `0`，再应用 `qc` 显式声明），避免 Work 小窗口（如 128K DeepSeek）误锁 QC 大窗口模型（如 400K GPT）；显式 `qc.context_window` / `qc.auto_compact_token_limit` 始终优先，且显式将窗口降到低于继承的压缩阈值时会自动清零未显式设置的压缩阈值。上述属性在 `.sofaplan`、`dynamic_worker` / `serialized_worker` Apply 期展开与 `sofa diverge` 覆盖导出中无损往返。

`qc` 块不允许声明 `sandbox`：QC 与 Gatekeeper **始终**在所属 worker 的 `sandbox` 中执行（`worker` 块内的 `qc {}`、`dynamic_worker` / `serialized_worker` 元素的对象式 `qc = { ... }` 皆同）。声明 `sandbox`（包括 `sandbox = null` 与 `sandbox = sandbox.<name>`）在 Plan/Apply 解码期报错 `unsupported argument "sandbox" in qc block`。`.sofaplan` 导出的 `qc` 对象同样不含 `sandbox` 键。

`qc.max_qc_negotiation_rounds` 是后续 Worker ↔ QC 商议阶段的轮次上限，默认 `10`，允许 `0` 表示禁用协商并保持既有直接返工语义；负数、浮点数和字符串在 Plan/Apply 解码期报错。`.sofaplan` 始终导出有效值；读取缺少该字段的旧归档时回退为 `10`。该字段也可用于 `dynamic_worker` 元素的对象式 `qc = { ... }`。

`qc.revise_triage` 采用块存在性语义，不提供 `enabled` 属性：块存在即启用，省略即禁用。声明 `revise_triage { enabled = true }` 或 `enabled = false` 会在 Plan/Apply 解码期以 `unsupported argument "enabled"` 报错；需要条件开关时使用 `dynamic "revise_triage" { for_each = ... content { ... } }`，0 元素（如 `for_each = []`）禁用，1 元素启用，展开超过 1 个块时报错 `qc supports at most one revise_triage block`。`for_each` 可以依赖 Apply 期才确定的上游值（如 `worker.<name>.work_branch` 条件表达式）：此类动态 `revise_triage` 会延迟到 Apply 求值，`revise_triage.key` / `revise_triage.value` 迭代器绑定也会保留到 Apply，与同一 `content` 中的其他延迟表达式一起求值；其他目标的动态块若 `for_each` 的**外层集合形状**在 Plan 期未知（未知集合/空值）则报错 `dynamic "<target>" block for_each must be known during planning`，不会触发 panic；若外层 map/list/tuple 形状与键已知、仅元素内某个未消费字段包含上游运行时未知值，则正常委托 `golden` 展开（已知字段照常求值）。若 `revise_triage` 的 `for_each` 是基数未知的 set（`Length()` 未知，未知成员可能与已有元素去重而改变基数），同样延迟到 Apply 解析，并在解析后的 set 上执行 0/1/大于 1 基数校验；若 set 的基数已知且集合本身未被 sensitivity mark 标记（例如仅含一个未知成员的单元素 set），则仍按 Golden 急切展开并在 Plan 期严格校验 `content` 字段；若 `for_each` 集合本身带有 sensitivity mark（例如来自含 `sensitive = true` 变量成员的 `toset(...)`，Golden 无法迭代带顶层 mark 的集合），则保留原始 `for_each` 表达式与敏感标记延迟到 Apply 求值，避免泄露敏感字面量，并在延迟回放时严格校验 `content` 字段。延迟到 Apply 的 `revise_triage` 求值同样严格校验 `timeout`/`model`/`reasoning_effort` 为字符串、`max_output_tokens` 为范围内的整数值，不会把数值型 `timeout` 静默回退为默认值或截断非整数 token 预算。`revise_triage` 还支持可选字符串属性 `guidance`：省略、显式 `null` 或空白串等价于空串（保持旧计划完全兼容），非字符串值在 Plan/Apply 解码期报错；非空时经 `nib/redact` 脱敏并截断至 4 KiB 后以 `<operator_triage_guidance>` 注入分诊提示词，作为操作者分诊策略（但绝不授权降级真实崩溃、数据损坏、安全/鉴权缺陷或可复现回归）。`max_consecutive_pedantic_rounds` 是 `revise_triage` 的可选整数属性，默认 `2`，必须 `>= 0`；负数、小数或非数字在 Plan/Apply 解码期报错，显式 `0` 禁用连续全 pedantic 轮次的 QC 电路熔断。旧归档计划若缺少该属性，回退为默认 `2`。当连续所有轮次的 blocker 均被 `revise_triage` 降级为 `nit`（且无剩余 blocker）达到阈值时，worker 在同一 epoch 内持久化熔断状态并跳过后续 QC 启动，在所有 gatekeeper（如 `scripts/check-go-quality.go`）成功并退出 0 后允许节点直接通过；熔断绝不绕过或豁免失败的 gatekeeper。熔断触发及后续 QC 跳过时，`sofa.qc.verdict` / `qc_verdict_summary` 会包含 `qc_circuit_broken` 与 `consecutive_pedantic_rounds` 字段。该属性同样在 `.sofaplan`、`dynamic_worker` / `serialized_worker` 应用期展开与 `sofa diverge` 导出（`self.qc.revise_triage`）中无损往返。`revise_triage` 配置（含 `guidance`）在 `.sofaplan`、`dynamic_worker` / `serialized_worker` 应用期展开、延迟表达式求值与 `sofa diverge` 导出（`self.qc.revise_triage`）中无损往返，且 0 元素展开等价于省略块（导出为 null / `nil`）。`guidance` 的 HCL 字面量模板标记（如 `$${HOME}`、`%%{if ...}`）在 `sofa diverge` 导出时按 HCL 字符串字面量转义，避免被重新解释为插值/指令；当 `guidance` 来自 `sensitive = true` 变量或其他带敏感标记的表达式时，敏感标记会贯穿 Plan 导出、Apply 解码、计划展示（显示为 `<sensitive>` 而非明文）与 `sofa diverge` 导出（导出为带 `# sensitive` 注释的 `self.qc.revise_triage.guidance`），不会在面向用户的输出中泄露明文；`dynamic_worker` / `serialized_worker` 对象式元素物化为 HCL 块时仅剥离容器顶层标记，嵌套在 `guidance` 等属性上的敏感标记保持完整。

QC 意见使用 `severity` 分级：`blocker` 仅用于真实工程缺陷（逻辑或契约错误、安全/隔离不变量违背、缺失测试、门禁失败、越界修改），`suggestion` 用于文档措辞和风格建议。只有未关闭的 `blocker` 阻止 `sofa_qc_submit_verdict` 选择 `pass` 或允许选择 `revise`；仍处于打开状态的 `suggestion` 不阻塞通过。省略 `severity` 的历史调用按 `blocker` 处理。

**`upstream` 引用契约**：
`upstream` 是 `worker` / `merge` / `serialized_worker` 的统一上游引用，取值必须是**代码生产块的块引用**或**显式回退对象**，绝不能是裸分支名字符串；Plan 期解析为 `{ URL, Ref, CommitSHA, SourceAddr }`，Apply 期按同一契约二次校验后固定起始 SHA。

| 形态 | 写法 | 语义 |
| --- | --- | --- |
| A（块引用） | `upstream = source.repo` / `upstream = worker.plan` / `upstream = merge.integrate` / `upstream = serialized_worker.impl` | 读取生产块暴露的 `{ kind, url, branch\|work_branch, commit_sha }`；`commit_sha` 已知时**直接**作为起算 SHA（不再按分支名反查），未知时用块的 `url` + 分支名解析 |
| B（显式回退） | `upstream = { source = source.repo, ref = "release/1.0" }`（或标签 `ref = "v1.2.0"`） | 对象必须**恰好**包含 `source` 与 `ref` 两个键；`source` 必须是 `source` 块引用，`ref` 必须是合法分支或标签名 |
| C（Apply 期延迟） | `upstream = module.front.out` / 受控组合（`module.*`、`local.*` 根） | Plan 期不整体已知时保留表达式文本，Apply 期求值后按 A / B 规则重新校验 |

只读暴露契约：`source.<name>` → `{ address, kind = "source", name, url, branch, commit_sha }`；`worker.<name>` → `{ address, kind = "worker", name, url, work_branch, commit_sha, artifact [, result] }`；`merge.<name>` → `{ address, kind = "merge", name, url, work_branch, commit_sha }`；`dynamic_worker.<name>.workers["<key>"]` 元素形如 `{ url, work_branch, commit_sha, artifact [, result] }`（不带 `kind`，按 worker 形态识别）。整块 `dynamic_worker.<name>` 不是合法 upstream，必须下沉到具体实例键。`serialized_worker.<name>` 整块是合法 upstream（与 `worker` / `merge` 同形态的代码生产块，只读暴露 `{ address, kind = "serialized_worker", name, url, work_branch, commit_sha, workers, work_branches }`），其工作是最后一片切片的最终提交。`source` / `harness` / `model_provider` / `preserve` / `tool` 等非代码生产块一律拒绝。

固定报错文本（子串稳定，便于断言）：`unsupported argument %q in worker block`（未声明的属性一律无兼容别名）、`upstream is required`、`upstream requires a block reference, not a branch name`（裸字符串，并提示改写为 `upstream = source.<name>`，而不是 `upstream = source.<name>.branch`）、`upstream fallback object must contain exactly "source" and "ref"`（键集不符）、`upstream deferred expression may only reference module or local roots`（Form C 根集合受限）。

计划文件键名：`upstream`、`upstream_expr`、`upstream_url`、`upstream_ref`、`upstream_commit_sha`（`source_url` 保持为最终解析出的仓库 URL）；展示视图隐藏 `upstream_expr`。内部 RPC 载荷字段 `BasedSource` 保持原名，语义已改为承载 `ResolvedUpstream.Ref`（分支溯源日志用），不再对应任何 HCL 属性。

**`skill_directories` 三类路径与 Plan/Archive 期 Fail-Fast 校验**：
`worker`、`dynamic_worker`（Plan 期已知时）与 `qc` 中的 `skill_directories` 在打包 `.sofaplan` 时按以下规则分类校验并改写：
1. **容器内路径**：以 `/workspace`（`/workspace` 或 `/workspace/...`）、`/.sofa/imports/`（历史）或 `/.sofa/ro/imports/`（规范双安全域前缀）开头的路径代表克隆仓库或导入产物中的运行时目录；客户端不打包、不校验是否存在，在导出计划中保持原样（`/.sofa/ro/imports/../...` 等前缀边界逃逸立即报错）。
2. **Bundle 内路径**：`${path.module}/...` 求值结果（`config/...`、`modules/<name>/...`）或相对当前模块源目录且解析后仍位于模块/根 Bundle 树内的路径（如 `./skills`、`skills`、`../shared-skills`）；校验对应目录在 Bundle 中真实存在，缺失则立即报错（包含节点地址与路径），并将计划内路径规范化为 `config/...` 或 `modules/<name>/...`。
3. **外部本地路径**：逃逸当前 Bundle 树的相对路径（如 `../agent-skills`）、`~/...`（展开用户主目录）及非 `/workspace` / `/.sofa/imports/` / `/.sofa/ro/imports/` 的宿主机绝对路径（如 `D:/x`、`C:\x`、`/home/u/x`）；打包前必须在客户端存在且为目录（不允许符号链接，缺失或非法则 Fail-Fast 报错并指明节点地址与原始路径），整个目录树按权限规则打包进归档 `bundle/external_skills/<hash>/`（`<hash>` 为规范化绝对路径 SHA-256 前 16 位十六进制），并将计划内条目改写为 `external_skills/<hash>`。

> 该块的 `after = [...]` 契约（元素类型、串行执行语义、Plan 期顺序与只读校验）见下方「#### 7) `worker` / `dynamic_worker` / `merge` 的 `after = [...]` 契约」。

#### 4) `dynamic_worker "<name>"`

`dynamic_worker` 的唯一语法是 `workers = list(object)`：`workers` 是列表/元组表达式（静态 `[{ ... }, { ... }]` 或 `[for ... : { ... }]`），每个元素就是一份完整的 `worker` 块体，用显式 `name` 命名，元素在列表中的**索引顺序**即派发顺序（绝不字典序）。Plan 期已知的列表逐元素解码并校验；引用 Apply 期才确定的未知值（如 `worker.<name>.result`）时保留表达式，延迟到 Apply 期按同一索引顺序求值。`parallelism`（正整数）在 `RunActor` 派发期强制执行：同一 `dynamic_worker` 下 `QUEUED_SLOT`、`RUNNING`、`WAITING_HUMAN` 状态的展开实例总数不得超过该值，剩余 `PENDING` 实例按 `workers` 列表索引顺序依次派发，任一在途实例进入 `SUCCEEDED`、`PAUSED` 或 `FALLBACK_TRIGGERED` 后立即补位；省略 `parallelism` 时保持无界并发。零实例（`workers = []`）不生成节点与分支，`RunActor` 立即以 `SUCCEEDED` 收敛。

块级只允许 `workers`、`parallelism` 与 `golden` 元属性（`golden.MetaAttributeNames`），唯一允许的嵌套块是元嵌套块（`golden.MetaNestedBlockNames`，即 `precondition`）。`serial`、`iterator`、`content`、`content_template`、`for_each` 均已移除，固定文案为：

- `<scope> no longer supports serial; declare workers = list(object) with parallelism instead`
- `<scope> no longer supports "for_each"; declare workers = [for ... : { ... }] instead`（`iterator` 同文案）
- `<scope> no longer supports "content"; every workers element is the worker body`（`content_template` 同文案）

`workers` 取值校验：缺失 → `<scope> workers is required`；`null` → `<scope> workers must not be null`；原始类型 / `map` / `set` → `<scope> workers must be a list of objects; use [...] or [for ... : { ... }]`；元素非对象 → `<scope> workers element %d must be an object`；`name` 缺失 / 空 / 重复 → `worker %q name is required`（元素未命名时 `<scope> workers element %d must declare a name`）、`<scope> workers element %d name must not be empty`、`<scope> declares duplicate worker name %q`。

每个元素字段与顶层 `worker` 块 1:1 对齐，但结构化成员一律是 OBJECT（或对象列表）而非嵌套块：`artifacts`、`imports`、`retry`、`qc` 为 object（`qc.gatekeepers` 为对象列表、`qc.criteria` 为 `map(string)`），`fallbacks` 为对象列表，`tool_uses` 为 `map(object)`；未知键一律报错。`upstream` 必填且复用顶层 `worker` 的引用语义（禁止引用整个 `dynamic_worker.<name>`）。

`sandbox` / `harness`：省略或 `null` 时取模块内唯一默认块；模块内 0 个候选 → `worker %q sandbox is required`，≥2 个候选未显式声明 → `worker %q must declare sandbox explicitly: the module declares %d sandbox blocks`（`harness` 同构）。`model_provider` 省略时取模块内唯一默认块，显式 `model_provider = null` 表示不使用（与顶层 `worker` 一致）。

`artifact("name")` / `import_artifact.<name>` 局部值仍在本元素作用域内解析（`system_prompt`、`prompt`、`qc.criteria` 等），故 `${artifact("summary").path}` 照旧生效；跨元素同名 `artifact` / `import_artifact` 必须一致，否则报 `<scope> declares conflicting artifact %q across workers elements`。

```hcl
dynamic_worker "verify_notifications" {
  parallelism = 4

  workers = [
    for check_key, check_value in jsondecodewithtype(
      worker.discover.result,
      object({ checks = map(string) })
    ).checks : {
      name          = check_key
      upstream      = worker.discover
      model         = var.model
      system_prompt = "完成单项邮件通知验证，输出 ${artifact(\"report\").path}。"
      prompt        = "验证 ${check_key} 满足：${check_value}。"

      artifacts = {
        report = { type = "file", path = "report.md", description = "验证报告", required = true }
      }

      qc = {
        max_qc_rounds = 2
        gatekeepers   = [{ name = "test", command = ["go", "test", "./..."] }]
        criteria      = { coverage = "覆盖全部断言" }
      }
    }
  ]
}
```

对外只读暴露 `dynamic_worker.<name>.workers`（`map`，键为元素 `name`）与 `.work_branches`（`list`，索引顺序），二者在 Plan 期均为 unknown，Apply 期确定后供 `merge.sources` 等下游按列表顺序消费。

> 该块的 `after = [...]` 契约（元素类型、串行执行语义、Plan 期顺序与只读校验）见下方「#### 7) `worker` / `dynamic_worker` / `merge` 的 `after = [...]` 契约」。

#### 4b) `serialized_worker "<name>"`

`serialized_worker` 是**严格串行切片**的声明式块：`workers` 列表的**索引顺序即切片顺序**，切片 `i` 的基线永远是切片 `i-1` 的最终提交（切片 0 的基线是本块 `upstream` 解析出的提交），因此天然不存在并发、`parallelism` 与 `serial` 的概念。本块当前只负责**可规划、可导出、可检视**；严格串行滚动派发（含重跑级联）由后续切片实现。

- `upstream` **必填**，与 §2.2.3「`upstream` 引用契约」完全一致（A / B / C 三形态），可引用 `source` / `worker` / `merge` / `serialized_worker`。
- `workers` **必填**，必须是 `list(object)` / `tuple`，元素即一份 `worker` 块体，用显式 `name` 命名；索引顺序即切片顺序。
- 块级只允许 `upstream`、`workers` 两个实参与 `golden` 元属性（`golden.MetaAttributeNames`，即 `for_each`、`depends_on`），唯一允许的嵌套块是元嵌套块（`golden.MetaNestedBlockNames`，即 `precondition`，以及原生展开用的 `dynamic`）。
- 单例继承与 `dynamic_worker` 完全一致：元素省略 `sandbox` / `harness` / `model_provider` 时按模块唯一默认块解析，报错文案与 `dynamic_worker` 逐字节一致。
- 元素**不得**声明 `upstream`（哪怕写 `upstream = null`）：切片之间的链路由块本身决定，报 `serialized_worker %q workers[%d] must not set upstream; slices automatically chain from the preceding slice`。元素省略 `upstream` 时不是"缺省"，而是把块级 `upstream` 的**原始表达式**注入该元素，故 `upstream = module.front.out` 这类 Apply 期延迟取值依然成立（不伪造任何 URL / 分支占位值）。

固定报错文本（子串稳定，便于断言）：

- `serialized_worker block must have exactly one name`
- `unsupported argument %q in serialized_worker block`
- `unsupported block type %q in serialized_worker block`
- `serialized_worker %q does not accept parallelism; slices always run strictly one after another`
- `serialized_worker %q does not accept serial; slices always run strictly one after another`
- `serialized_worker %q upstream is required`
- `serialized_worker %q workers is required`
- `serialized_worker %q workers must not be null`
- `serialized_worker %q workers[%d] must not set upstream; slices automatically chain from the preceding slice`
- `serialized_worker %q declares duplicate worker name %q`

对外只读暴露 `{ address, kind = "serialized_worker", name, url, work_branch, commit_sha, workers (map, 键为元素 name), work_branches (list, 索引顺序) }`；`work_branch` / `commit_sha` / `workers` / `work_branches` 在 Plan 期均为 unknown，Apply 期确定后 `work_branches` 按切片索引顺序供 `merge.sources` 等下游消费，`work_branch` / `commit_sha` 指向**最后一片**的最终提交。

```hcl
serialized_worker "slices" {
  upstream = source.project

  workers = [
    for slice_key in jsondecode(worker.discover.work_branch) : {
      name          = slice_key
      model         = var.model
      system_prompt = "实现切片 ${slice_key}。"
    }
  ]

  precondition {
    condition     = length(var.required_slices) > 0
    error_message = "至少需要一个切片。"
  }
}
```

计划文件键名：`name`、`upstream`、`upstream_expr`、`workers`、`workers_expr`；展示视图隐藏 `upstream_expr` / `workers_expr`，但保留 `workers`。

#### 5) `merge "<name>"`

纯确定性串行集成工序（不内置改业务代码的冲突修复 Agent，采用**严格源头负责制**）：若候选分支 rebase 冲突或未通过 `gatekeeper` 重测，丢弃临时树，将原上游 `worker` 新一轮基线升级至当前集成分支最新 SHA 并附带报错证据精准退回原 `worker` 修复；合入成功后禁止回滚，仅允许向前修复。

> **旧版人工审批开关属性已移除**：`merge` 不接受该属性，人工评审改为 `after = [trap.human.<name>]`；残留声明会在 Plan 期由 schema 校验直接拒绝（`unsupported argument %q in merge block`）。

`merge` 的 `upstream` 必填并与 `worker` 共用同一套「`upstream` 引用契约」（含 A / B / C 三形态、可引用 `source` / `worker` / `merge` / `serialized_worker`、只读 `{ address, kind = "merge", name, url, work_branch, commit_sha }` 暴露、未声明属性一律报 `unsupported argument %q in merge block`）。

`sources` 与 `upstream` 统一为**代码产出块引用**（不再接受分支名字符串）：可写单个 `dynamic_worker` 块引用，或由 `worker` / `merge` / `dynamic_worker` / `serialized_worker` 块引用组成的非空 `list` / `tuple` / `set`；Apply 期未知值（如 `values(worker.matrix)`、`concat(...)`、module 输出）会延迟到 Apply 期展开。

- 顺序语义：`sources` 按声明顺序展开；`dynamic_worker` 元素按其 `workers` 列表索引顺序逐实例展开为各自的 `work_branch`；`dynamic_worker` 零实例时立即在 `BaseSHA` 收敛（0 次 `EnqueueCandidate`）。
- 流式语义：每个候选完成即刻单独入队，绝不等待兄弟实例，也不等待仅出现在 `sources` 中的非 `upstream` 候选。
- Plan 期拒绝：`null`、空列表 `[]`、裸字符串、字符串列表（`dynamic_worker.x.work_branches`、`[worker.a.work_branch]`）→ `merge %q sources must reference worker, dynamic_worker, or merge blocks directly, not branch strings`。
- 仓库一致性：`upstream` 与任一已知 `sources` 元素的 `.url` 不同 → `merge %q references multiple distinct source repositories`；`upstream` 内部冲突仍沿用既有 `merge %q upstream references multiple distinct source repositories`。
- 独占集成分支契约（自 Stage 6 分片 `056b` 起）：`merge` 固定产出本 Run 独占的受管集成分支 `sofa/work/<run_id>/<merge_key>`（通过 `.work_branch` 暴露），**不接受 `target_branch` 属性**（声明时报 `unsupported argument "target_branch" in merge block`）；向外部共享主干交付统一通过 `after = [action.github_pr...]` 或 `preserve` 保护分支完成。
- `max_reworks`（可选非负整数）：单个上游源允许因冲突/门禁失败被退回重做的最大次数。省略时默认等于实际参与合并的上游分支数 `len(branches)`：静态 `sources` 在 Plan 期已知，直接取元素数量（如 2 个源 → `2`、5 个源 → `5`）；含 `dynamic_worker`、`concat(...)` 或 Apply 期才可求值的未知表达式时，保留「未显式设置」标记，待 Apply 期 `sources` 解析完成后按实际分支数计算。流式合并期间即使上游分支名尚未全部发布，只要静态计划基数或已展开 `dynamic_worker` 的 fan-out 基数已知，就立即按该基数执行默认预算，仅在基数仍无法确定时回退为 `2`。显式配置的值（包括 `max_reworks = 0` 和 `max_reworks = 1`）始终优先，绝不会被分支数覆盖。旧版已归档计划若已序列化数值 `max_reworks` 但缺少 `max_reworks_set`，该数值视为权威显式上限并保持不变；仅当旧计划同时缺少两者时才按已计划/已解析的上游分支数推导，无法取得分支数时回退为 `2`。`diverge` / HCL override 将 `max_reworks` 覆盖为 `null` 或省略时清除原显式标记，并在流式阶段仍按已知分支基数重新选择默认值。
- `strategy` 集成策略（自 Stage 6 分片 `060f` 起）：可选，取值 `"rebase"` | `"merge"` | `"squash"`，默认 `"rebase"`；其它值在 Plan 期直接拒绝：`merge %q strategy must be one of "rebase", "merge", or "squash"`。
  - `"rebase"`：线性重放候选分支到集成分支最新 SHA，集成分支始终线性（单父提交）。
  - `"merge"`：`git merge --no-ff`，一次集成产生一个两父合并提交，保留候选分支原有提交历史；候选提交已经是集成分支祖先（无净差异）时 Git 不产生任何提交，此为与 `"squash"` 一致的显式 no-op 例外：`.work_branch` 停留在当前集成分支 SHA，不伪造空合并提交。
  - `"squash"`：`git merge --squash` 后再提交一次，把候选分支的全部提交压成集成分支上一个单父提交；候选分支相对集成分支无净差异时不创建空提交，`.work_branch` 直接停留在当前集成分支 SHA。
- 冲突行为：三种策略的冲突处置完全一致——仅在暂存区存在未合并路径（`git diff --diff-filter=U`）时才判定为冲突；收集冲突文件列表后回滚临时工作树（`rebase`：`git rebase --abort`；`merge`：`git merge --abort`；`squash`：`git reset --merge`），随后断言工作树干净（`git status --porcelain` 为空），不留半完成状态，并把候选节点按源头负责制退回原 `worker` 重做。若失败并非冲突（例如合并已干净但提交收尾失败、仅残留 `MERGE_HEAD`/rebase 元数据），清理后按原 Git 错误向上抛出，绝不伪装成「无冲突文件的源码返工」。
- 集成后的 `gatekeeper` 重测与租约保护的 `PushCommit` 对三种策略完全一致（均在集成后的工作树上执行，成功后单次受租约保护推送集成分支）。

```hcl
merge "integrate" {
  upstream       = worker.discover
  sources        = dynamic_worker.verify_notifications # 单个 dynamic_worker 块引用
  # sources      = [worker.a, worker.b, merge.pre]     # 混合块引用列表（按声明顺序展开）
  strategy       = "rebase" # "rebase"（默认）| "merge"（--no-ff 两父合并提交）| "squash"（压成单个提交）
  # max_reworks 省略时默认等于实际合并分支数；显式值（含 0/1）始终优先
  max_reworks    = 2

  gatekeeper "regression" {
    command = ["go", "test", "./...", "-count=1"]
  }
}
```

> 该块的 `after = [...]` 契约（元素类型、串行执行语义、Plan 期顺序与只读校验）见下方「#### 7) `worker` / `dynamic_worker` / `merge` 的 `after = [...]` 契约」。

#### 6) `action "<type>" "<name>"`

动作块是三段地址的**后置工序**节点，不产生代码产出，仅在所属 `worker` / `merge` 成功之后按 `after = [...]` 顺序串行执行（派发与串行语义见 `docs/stage5/050-after-action-chain-in-worker-and-merge.md`）。

**地址**：`action.<type>.<name>`；声明 `for_each` 时 golden 为每个实例追加 `[<key>]` 后缀（如 `action.git_push.push[main]`），`AddressLength() == 3`（`action`、`<type>`、`<name>`），后缀由 golden 渲染，块内不自行拼接。

**已注册类型**：

| `<type>` | 额外外层属性 |
| --- | --- |
| `tool` | `tool`（必填，工具 id 引用）、`sandbox`（可选，sandbox 块引用） |
| `git_push` | 无 |
| `github_pr` | 无 |

**外层属性**：所有类型共享 `timeout`（正 duration 字符串）、`env_refs`（`map(string)`，键值均为合法环境变量名）与 `tolerations`（可选 `list(string)`，任务级容忍度，语义见 `#### 9)`）；仅 `tool` 接受 `tool` 与 `sandbox`。`tolerations` 只能写在 action 块**顶层**，写在 `config {}` 内会按工具输入类型校验失败，并追加提示 `(move tolerations to the top level of the action block)`。`golden` 元属性（`for_each`、`depends_on`）与元嵌套块 `precondition` 允许使用。嵌套块只有 `config {}`（0..1，无标签）与 `retry {}`（0..1，无标签）。`enabled` 等未支持参数一律拒绝，精确报错：

- `unsupported argument "enabled" in action block`（其它未知属性为 `unsupported argument "<name>" in action block`）
- `unregistered action: <type>`（未注册类型）
- `Missing action block name`（缺 `<name>` 标签）
- `action type "tool" requires the tool argument` / `action type "<type>" does not accept the tool argument`
- `action type "<type>" does not accept the sandbox argument`
- `action block allows at most one config block` / `action block allows at most one retry block`
- `config block does not accept labels` / `retry block does not accept labels`
- `unsupported block type "<name>" in action block`
- `action timeout must not be empty`；`action timeout must be a positive duration: "<raw>" is not a valid duration`；`action timeout must be a positive duration: "<raw>" is not positive`
- `action env_refs key "<key>" is not a valid environment variable name`；`action env_refs value "<value>" for key "<key>" is not a valid environment variable name`
- `action timeout must be known during plan` / `action env_refs must be known during plan`
- `action <type> <name> tolerations must be a list of strings`、`action <type> <name> tolerations elements must be strings`、`action <type> <name> tolerations elements must not be null`、`action <type> <name> tolerations: invalid taint/toleration token "<token>": must match <pattern>`（详见 `#### 9)`）
- `retry` 内：`unsupported argument "<name>" in retry block`、`retry block does not allow nested blocks`、`action retry lifecycle_retries must be a finite whole integer`、`action retry interval_seconds is out of range`、`action retry error_message_regex must not contain blank entries`
- `sandbox` 引用：`action sandbox must reference a sandbox object`、`action sandbox must reference a sandbox block`、`action sandbox must reference a sandbox block (got "<kind>")`

**`config {}` 不在 Plan 期求值**：`config {}` 的原始源码被持久化为 `config_expr`，由 050 的运行时调用方在执行期重新求值，因此 `config {}` 内**没有任何取值在 Plan 期变为已知**。`config {}` 在块上下文基础上额外绑定一个整体 unknown 的 `caller` 占位对象：

```hcl
caller = {
  kind        = string
  name        = string
  url         = string
  work_branch = string
  commit_sha  = string
  result      = dynamic
  artifact    = map(dynamic)
}
```

于是 `config { from = caller }`、`config { body = caller.artifact.summary }`、`config { x = caller.result }` 均可在 Plan 期通过类型检查，而 `config { x = caller.nope }` 以 HCL `Unsupported attribute` 失败。

**对外只读暴露**：`address`、`kind`（恒为 `"action"`）、`type`、`name` 在 Plan 期即已知；golden 追加 `id`。其余属性在 Plan 期均为 unknown 的确定静态类型：

| `<type>` | 运行时输出属性 |
| --- | --- |
| `tool` | `result`（被引用工具的 `OutputType`，Plan 期无法解析时为 `dynamic`） |
| `git_push` | `url`、`ref`、`commit_sha`（均 `string`） |
| `github_pr` | `pr_number`（`number`）、`pr_url`、`head_branch`、`base_branch`、`head_sha`（均 `string`） |

`action.<type>.<name>`（含 `for_each` 的 `[<key>]` 实例）在 Plan 期可被下游表达式类型检查，但**只有同一 `after` 链中位于其前面的动作**才能读取这些运行时输出（见 `#### 7)`）。

```hcl
action "github_pr" "open" {
  timeout = "2m"

  env_refs = {
    GITHUB_TOKEN = "SOFA_GITHUB_TOKEN"
  }

  config {
    title = "Release ${caller.commit_sha}"
    body  = "由 worker ${caller.name} 产出"
    draft = false
  }

  retry {
    lifecycle_retries = 2
    interval_seconds  = 30
  }
}
```

#### 7) `worker` / `dynamic_worker` / `merge` 的 `after = [...]` 契约

`worker`、每个 `dynamic_worker` 的 `workers` 元素、以及 `merge` 均可声明可选属性 `after`：

- 取值必须是 **`action` 或 `trap` 块引用的 `list` / `tuple`**；省略或 `null` 等价于没有后置工序，`[]` 表示显式空链。
- 元素写法是裸块引用 `action.<type>.<name>` 或 `trap.<type>.<name>`；`for_each` 实例可用 `<kind>.<type>.<name>[<key>]`（索引仅用于定位实例，链内顺序判定按三段地址归一）。两种 kind 可任意混排，例如 `after = [action.github_pr.open, trap.human.review, action.tool.audit]`。
- 元素必须是 `action` 或 `trap` 块；其它 kind 报 `<scope> after element <i> must reference an action block, got kind "<kind>"; only action and trap block references are accepted`（如 `worker "w" after element 0 must reference an action block, got kind "worker"; only action and trap block references are accepted`），`<scope>` 为 `worker "<name>"`、`merge "<name>"` 或 `dynamic_worker "<name>" workers element <index>`。
- 取值不是集合时报 `<scope> after must be a list or tuple of action or trap block references, got <type>`；元素不是对象报 `<scope> after element <i> must be an action block reference, got <type>`。
- 执行语义：整条链在该节点成功之后**串行**执行，第 `i` 个工序只在第 `i-1` 个工序成功后才派发；`action` 工序失败即终止该链并让节点按失败策略收敛，`trap` 工序则按 `pass_on` / `rework` 状态机收敛。运行时链执行、`caller` 注入与串行编排属于 050，本契约只冻结 Plan 期的静态校验。

**Plan 期规则一：同链前驱顺序（`action` 与 `trap` 同规则）**。对链中第 `i` 个元素引用的 action 或 trap 块，其自身所有表达式（外层属性含 `for_each` / `depends_on` / `precondition`，以及嵌套 `config {}` / `retry {}` / `option {}` / `rework {}`）中出现的 `action.<x>.<y>(...)` 或 `trap.<x>.<y>(...)` 读取，都视为读取该块的运行时输出；被读取的块必须出现在**同一条 `after` 列表**中索引 `< i` 的位置。首元素读取任何运行时输出（除非自我引用）即缺前驱；向后读取即逆序；读取自身即自引用。精确文案：

```
%s after element %d (%s) reads %s output, but %s is declared later at position %d; %s must appear before position %d
%s after element %d (%s) reads %s output, but %s is not listed in the same after list; add %s before position %d
%s after element %d (%s) reads its own %s output; action outputs are only readable by actions listed before it in the same after list
```

合法示例（`notify` 读取第 0 位的 `open`，`audit` 读取第 1 位的 `notify`）：

```hcl
action "github_pr" "open" {
  config { title = "Release" }
}

action "tool" "notify" {
  tool = go_tool.list.id
  config {
    path = action.github_pr.open.pr_url
  }
}

action "tool" "audit" {
  tool = go_tool.list.id
  config {
    path = action.tool.notify.result
  }
}

worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.github_pr.open, action.tool.notify, action.tool.audit]
}
```

非法示例（逆序：第 0 位 `notify` 读取了第 1 位才出现的 `open`）：

```hcl
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.tool.notify, action.github_pr.open]
}
# worker "w" after element 0 (action.tool.notify) reads action.github_pr.open output,
# but action.github_pr.open is declared later at position 1; action.github_pr.open must appear before position 0
```

**Plan 期规则二：`after` 之外禁止读取 `action` / `trap` 运行时输出**。同一模块内除 `action` 与 `trap` 块之外的任何块（`worker.prompt` / `worker.system_prompt`、`output` / `local` / `variable`、嵌套 `qc.criteria`、`dynamic_worker` 元素中 `after` 以外的成员等），凡出现 `action.<type>.<name>.<attr>`、`trap.<type>.<name>.<attr>` 或对应 `[<key>]` 索引形态的读取，一律在 Plan 期失败；`after` 列表内的裸块引用永远合法。`action` 块与 `trap` 块自身内部读取同链前序输出由规则一处理。精确文案：

```
%s %s reads %s output outside after; %s runtime outputs may only be read by %s listed later in the same after list
```

末两个占位符由被读取地址的 kind 决定：读取 `action.*` 时为 `action` / `an action`，读取 `trap.*` 时为 `trap` / `a block`。例如 `worker "w" { prompt = "see ${action.github_pr.open.pr_url}" }` 报 `worker "w" prompt reads action.github_pr.open output outside after; action runtime outputs may only be read by an action listed later in the same after list`；`worker "w" { prompt = "see ${trap.human.review.outcome}" }` 报 `worker "w" prompt reads trap.human.review output outside after; trap runtime outputs may only be read by a block listed later in the same after list`。

**静态校验范围**：Plan 期只校验可静态枚举的列表形态——元组、括号包裹、以及 `cond ? [...] : [...]` 条件表达式（两个分支各自独立校验）。`[for ... : ...]` 推导式、函数调用、`local` / 模块输出等无法静态枚举的形态不产生误报，交由运行期约束与 050 的调用方注入兜底；未被任何 `after` 链引用的 action / trap 块内部读取也属于该兜底范围，本轮不在 Plan 期校验。

#### 8) `trap "<type>" "<name>"`

`trap` 是 `after` 链中的**零容器挂起工序**，声明为 `AddressLength() == 3` 的双标签块，注册类型固定为 `human` / `timer` / `probe` / `github_pr`。

- **平铺语法**：所有字段直接写在块体上；**严禁嵌套 `config {}` 块，严禁声明 `enabled` 属性**。未注册的 argument / 嵌套块报 `trap "<type>" <name> does not accept the <arg> argument` 或 `trap "<type>" <name> does not accept the <type> block`。
- **共享字段**：可选 `timeout`（正 Go duration，如 `"30m"`）；嵌套 `option "<id>" { label = string, require_feedback = optional(bool, false) }` 仅 `human` 支持；嵌套 `rework "<name>"` 除 `timer` 外均支持。`trap` 是纯声明资源节点，即使未被任何 `after` 链引用也照常出现在 `.sofaplan` 中。
- **`rework "<name>"` 规则**：
  - `on`（必填，非空字符串列表）：触发返工的 outcome 列表，必须与 `pass_on` **不相交**（`trap <type> <name> rework "<name>" on entry "<x>" is also listed in pass_on`）；`human` 的条目必须是已声明的 `option` id（`... on entry "<x>" is not a declared option id`）；`github_pr` 的条目限 `changes_requested` / `checks_failed`（`... is not a valid github_pr rework outcome`）。
  - `target`（可选）：省略或写 `caller` 表示打回触发该 `trap` 的当前 `worker`；显式写 `worker.<name>` 时复用 `ValidateWorkerFallbackTargets` 要求其存在且是宿主节点的**正向 DAG 祖先**。
  - `max_reworks`（可选正整数，默认 `5`，非正数报 `... max_reworks must be a positive integer`）。
  - **宿主为 `merge` 时禁止默认 `caller`**：`trap.<type>.<name> rework "<name>" is mounted on merge.<name> and must declare an explicit target = worker.<name>; rework targets may only default to caller on worker or dynamic_worker hosts`。
  - 显式 `worker.<name>` 目标校验失败报 `trap <trap-address> rework "<name>": trap rework target <target> is not a positive ancestor of <host-address>: <cause>`，`<cause>` 为 `worker <host-address> fallback target <target> does not exist` 或 `... is not a positive ancestor`。
- **`trap "human"` 专属字段**：必填 `prompt`（字符串，可引用 `caller.*` 与前序 `action.*` / `trap.*`），可选 `bind_sha`（字符串）、`artifacts`（artifact 对象列表，条目须含非空 `name` / `path`）；至少 1 个 `option`；必填非空 `pass_on`（条目必须在已声明 `option` id 集合内）。`Value()`：`{ address, kind = "trap", type = "human", name, outcome = string, feedback = string }`。
- **`trap "timer"` 专属字段**：必填 `duration`（正 Go duration）；不支持 `pass_on` / `rework` / `option`。`Value()`：`{ address, kind = "trap", type = "timer", name, completed_at = string }`。
- **`trap "probe"` 专属字段**：必填 `tool`（纯字符串 id）与 `pass_on`；可选 `sandbox`（块引用；省略时按 `0 / 1 / >=2` 规则从根模块 `sandbox` 推导：根模块无 `sandbox` 报 `trap "probe" "<name>" requires a sandbox, but the root module declares no sandbox block`，多个报 `trap "probe" "<name>" encounters multiple sandbox blocks in <module> (<names>); set sandbox explicitly`，恰好一个则自动绑定；嵌套模块继承正交单例），可选 `input`（对象）、`env_refs`（环境变量名 → 变量名的字符串 map）、`poll_interval`（正 Go duration，默认 `1m`）、`tolerations`（可选 `list(string)`，任务级容忍度，见 `#### 9)`）。`Value()`：`{ address, kind = "trap", type = "probe", name, outcome, summary, payload }`。
- **`trap "github_pr"` 专属字段**：必填 `source`（块引用）、`pr_number`（正整数）、`pass_on`（子集 `merged` / `approved` / `checks_passed`）；可选 `checks_fail_fast`（bool，默认 `false`）、`env_refs`、`poll_interval`（默认 `1m`）、`tolerations`（可选 `list(string)`，任务级容忍度，见 `#### 9)`）。`Value()`：`{ address, kind = "trap", type = "github_pr", name, pr_number, outcome, state, merge_commit_sha, url, branch, commit_sha }`。
- **`.sofaplan` 导出契约**：`trap` 节点 `kind == "trap"`，地址为 `trap.<type>.<name>`（`for_each` 实例追加 `[<key>]`），`config` 固定 31 个键，见 `specs/051b-planner-trap-validation-and-export/contracts/trap-plan-export.md`。

#### 9) 任务层 `tolerations = [...]` 契约

`tolerations` 是**任务级容忍度**声明：它声明「该任务可以落在哪些带污点（taint）的 worker 上」。污点由 worker 侧 `taints` 声明，准入关系是**子集判定**（详见 `docs/stage9/worker-taints-tolerations-and-lifecycle-events-design.md` §2.1–§2.2）。本切片只冻结语法、Plan 期导出与 Apply 期求值；槽位租约与派发属于 146。

**声明层级**：

| 声明位置 | 语法 | 说明 |
| --- | --- | --- |
| `worker "<name>"` | 块顶层属性 `tolerations = [...]` | 整台/整轮任务的默认容忍度 |
| `dynamic_worker "<name>"` | **`workers` 元素对象内**的属性 `tolerations = [...]` | 外层块本身不接受该属性 |
| `serialized_worker "<name>"` | **`workers` 元素对象内**的属性 `tolerations = [...]` | 外层块本身不接受该属性 |
| `merge "<name>"` | 块顶层属性 | 合并任务的容忍度 |
| `action "<type>" "<name>"` | 块顶层属性，`tool` / `git_push` / `github_pr` 全部支持 | 不允许写进 `config {}` |
| `trap "probe"` / `trap "github_pr"` | 平铺属性 | 轮询类 trap 会占用 worker 槽位 |
| `trap "human"` / `trap "timer"` | **拒绝** | 见下方错误文案 |

**取值形态**：`list(string)`（`set(string)` / tuple 亦可，元素必须是字符串）；省略或 `null` 等价于「未声明」；`[]` 等价于「无容忍度」。声明后 Plan 期会**去重 + 升序排序**后再冻结，因此 `["upgrading", "canary", "upgrading"]` 与 `["canary", "upgrading"]` 等价。

**词法**：单个 token 必须匹配 `^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`（首字符字母数字，其余允许字母数字与 `.`、`_`、`:`、`/`、`-`，总长 ≤ 128）；同一实体的 token 数量上限为 `64`（去重后计数）。worker 的 `taints` 与任务的 `tolerations` 共用同一套语法与上限。

**准入语义**：设 worker 污点集合为 `W`、任务容忍度集合为 `T`，则任务可调度当且仅当 `W ⊆ T`；`W` 为空（无污点 worker）时任何任务都可调度。

**Plan 期 vs Apply 期**：

- `tolerations` 的源码**永远**以 `tolerations_expr` 原样写入 `.sofaplan`（动作与 trap 的 `config` 均新增 `tolerations` + `tolerations_expr` 两个键）。
- 当取值在 Plan 期**完全已知**时，去重排序后的结果同时写入 `tolerations`，`tolerations_expr` 保留原始源码。
- 当取值引用了 Plan 期未知的运行时数据（典型：`action.tool.decide_target.target_taints`、`jsondecode(caller.result).probe_tolerations`）时，`tolerations` 导出为**空列表**，只保留 `tolerations_expr`，不报错、也不缓存部分结果。
- Apply 期由 `applyeval.EvalAfterActionTolerations` / `applyeval.EvalPollTrapTolerations` 决定最终集合：`tolerations_expr` 为空则直接返回静态 `tolerations`；否则在 `caller` + 同链前驱 + `each` 上下文中**严格**重新求值（不允许未知值），非法 token 或未知值一律失败（fail closed），不会静默降级到「无容忍度」。

**精确错误文案**（`<scope>` 为 `action <type> <name>` 或 `trap <type> <name>`）：

```
<scope> tolerations must be a list of strings
<scope> tolerations elements must be strings
<scope> tolerations elements must not be null
<scope> tolerations: invalid taint/toleration token "<token>": must match ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$
<scope> tolerations: taint/toleration token "<token>" exceeds 128 characters
<scope> tolerations: taint/toleration set size <n> exceeds maximum of 64 entries
<scope> tolerations must be wholly known            # 仅 Apply 期
```

`action "tool"` 的 `config {}` 若出现 `tolerations`，按工具输入类型校验失败并追加迁移提示：

```
action "tool" "<name>" config does not match tool "<tool_id>" input type: unsupported attribute "tolerations" (move tolerations to the top level of the action block)
```

工具自身声明了同名输入参数（`tolerations = list(string)`）时该 `config` 属性照常合法，提示不会出现。

`trap "human"` / `trap "timer"` 是**控制面挂起节点**，永远不会被调度到 worker 上，因此拒绝该属性：

```
unsupported argument "tolerations" in trap "human" block: human traps run on the control plane without scheduling onto a worker
unsupported argument "tolerations" in trap "timer" block: timer traps run on the control plane without scheduling onto a worker
```

**示例**（静态 + 延迟求值混用）：

```hcl
worker "build" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  tolerations   = ["canary"]        # 任务级默认容忍度
}

action "tool" "decide_target" {
  tool = go_tool.list.id
  config {
    path = "docs"
  }
}

action "git_push" "push_branch" {
  tolerations = ["upgrading", "canary"]
  config { from = "main", into = "release" }
}

trap "probe" "smoke" {
  tool        = "go_tool.check"
  pass_on     = ["ok"]
  tolerations = action.tool.decide_target.result.taints   # Plan 期未知 → 延迟到 Apply
}
```
