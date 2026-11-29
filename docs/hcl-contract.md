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
     - **`harness`**（Agent 驱动插件，基于 `hashicorp/go-plugin`，**无任何内置特例**）：与 `sandbox` 规则完全一致——`0` 个在 Plan 期报错（所有 Agent 会话必须绑定显式声明的 `harness` 插件，包括 `sofa-harness-copilot`、`sofa-harness-antigravity` 等全部走统一外部插件机制）；`1` 个自动绑定给省略 `harness` 的消费块；`≥ 2` 个要求显式指定 `harness = harness.<name>`。
     - **`model_provider`**（模型推理端点与凭据）：`0` 个传空（由所选 `harness` 使用其自身默认提供方/认证）；`1` 个自动绑定给省略 `model_provider` 的消费块（**显式写 `model_provider = null` 可豁免继承**，便于同一配置中异构 `harness` 走各自原生认证）；`≥ 2` 个要求显式指定或写 `null`。
     - 凡触发 `1` 个自动绑定的引用，均在 `InitConfig` 阶段自动注入遍历属性以补齐隐式 DAG 依赖边；未覆盖的子 `module` 自动继承 Root 单例。
   - `worker.based_source` **始终必填**（不参与默认推导，防止漏写静默断开前序工序链路）；`preserve.url` 在 Root 仅有 1 个 `source` 时可省略并自动关联。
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
  url    = source.project.url # Root 仅有 1 个 source 时可省略
  branch = worker.implement.work_branch
}
```

#### 2) `sandbox "<name>"` 与 `harness "<name>"`

```hcl
sandbox "go_env" {
  runtime = "podman" # "podman" | "docker" | "nerdctl" | "kirk" | "host"
  image   = "ghcr.io/lonegunmanb/sofa-go:1.27"
  network = "bridge" # 默认 "bridge"；可配置 "bridge" | "none" | "host"

  mount {
    source    = "/var/cache/sofa/gomod"
    target    = "/go/pkg/mod"
    read_only = true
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
harness "antigravity" {
  source      = "github.com/lonegunmanb/sofa-harness-antigravity" # 可选：与 version 成对出现（两者均省略时走本地 <plugin_dir>/sofa-harness-<name>）
  version     = "0.1.0"                                           # 精确语义化版本号，不带前缀 "v"
  signature   = "auto"                                            # "auto"(默认) | "attestation" | "pgp" | "none"
  signing_key = null                                              # signature = "pgp" 时必填

  env_refs = {
    GEMINI_API_KEY = "GEMINI_API_KEY"
  }

  options = {
    location = "us-central1"
  }
}
```

`runtime = "host"` 契约（宿主直跑）：

| 项 | 规则 |
| --- | --- |
| `image` | 必须省略；显式写出（即使 `""`）报错 `sandbox with runtime "host" must not set image` |
| `mount {}` | 不允许，报错 `sandbox with runtime "host" must not declare mount blocks` |
| `resources {}` | 不允许，报错 `sandbox with runtime "host" must not declare resources` |
| `network` | 可省略，默认 `"host"`；显式非 `"host"` 值报错 `sandbox with runtime "host" only supports network = "host"` |
| 工件路径 | `artifact("<name>").path` 为相对路径 `.sofa/artifacts/<rel_path>`，其中 `<rel_path>` 是 `artifact` 的 `path`（如 `path = "logs/summary.md"` → `.sofa/artifacts/logs/summary.md`）；`import_artifact("<name>").path` 为 `.sofa/imports/<rel_path>`，`<rel_path>` 是 `import_artifact` 的 `path`，省略时默认取导入名 `<name>`（容器 runtime 仍为绝对路径 `/.sofa/artifacts/<rel_path>`、`/.sofa/imports/<rel_path>`） |
| 允许范围 | 仅单节点 `sofa server --dev`；分布式服务端提交计划返回 `422 sandbox runtime "host" is only allowed in single-node "sofa server --dev" mode`，非 dev 的 worker daemon 拒绝 `start_node` / `run_merge_candidate` |
| 临时目录 | `sofa server --dev --temp-dir <path>` 覆盖 worker 临时根（默认 `<state-dir>/worker-tmp`） |
| 执行引擎 | `sandbox.runtime = "host"` 的 `Exec` 与 `gatekeeper` 由宿主引擎执行（无容器、`detect` 返回宿主 `GOOS`/`GOARCH`）；`gatekeeper.working_dir` 相对宿主工作目录解析，绝对路径与 `..` 越界一律拒绝；参数中指向仅存在于 bundle 的 `config/...` / `modules/...` 路径会重写为宿主 bundle 路径 |
| 宿主环境 | harness 子进程与宿主命令继承净化后的宿主环境：精确剔除 `APP_API_TOKEN`、`SOFA_API_TOKEN`、`SOFA_HARNESS_PLUGIN`、`PLUGIN_*`、`GIT_DIR`、`GIT_WORK_TREE`、`GIT_INDEX_FILE`、`GIT_TERMINAL_PROMPT`（键名大小写不敏感），再叠加显式 `env` / `env_refs` / `api_key_ref`；`PATH`、`SYSTEMROOT`、`USERPROFILE`、`HOME` 永不剔除 |
| Windows 入口 | Windows 宿主插件按 `sofa-harness-<name>.exe` → `.cmd` → 裸名 顺序探测（必须为常规文件，拒绝符号链接）；安装布局为 `<plugin-dir>/sofa-harness-<name>/<os>_<arch>/`，容器路径仍为 `/.sofa/harness/<file>`，宿主路径为解析出的绝对路径 |

`runtime` 为容器 runtime（`podman` / `docker` / `nerdctl` / `kirk`）时，`image` 必填、非空且不含空白字符，`network` 默认 `"bridge"`。

#### 3) `worker "<name>"`

支持 `for_each`、`depends_on`、`precondition`。对外只读暴露 `.work_branch`、`.commit_sha`、`.result`（配置终止工具时）、`.artifact.<name>`。

```hcl
worker "implement" {
  based_source   = worker.tasks.work_branch
  sandbox        = sandbox.go_env            # Root 单例时可省略；>=2 个时必填
  harness        = harness.antigravity       # Root 单例时可省略；>=2 个时必填（不可为 null）
  writable_paths = ["cmd/**", "internal/**", "go.mod", "go.sum"]

  model_provider          = model_provider.openrouter # Root 单例时可省略；显式写 null 可豁免继承、走 harness 原生认证
  model                   = var.model
  profile                 = null
  reasoning_effort        = "high"
  system_prompt           = "严格遵循 TDD Red-Green-Refactor 实现任务。"
  prompt                  = "读取 docs/tasks.md 与 ${import_artifact.design.path} 完成实现。"
  timeout                 = "2h"
  permission              = "approve_all"
  max_protocol_attempts   = 10
  checkpoint_every_rounds = 5
  human_approval          = "required" # "optional"(默认) | "required" | "disabled"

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
    path    = "design.md" # 可选：挂载于 /.sofa/imports/design.md（${import_artifact.design.path} 返回该容器内绝对路径）
  }

  artifact "test_report" {
    type        = "file"
    path        = "reports/test-summary.json" # 挂载于 /.sofa/artifacts/reports/test-summary.json（${artifact("test_report").path} 返回该容器内绝对路径，.rel_path 返回相对路径）
    description = "测试摘要"
    required    = true
    non_empty   = true
  }

  # 独立容器 QC 阶段（包含确定性 gatekeeper 与可选 LLM QC Session；默认继承所属 worker 的 sandbox / harness / model_provider / model / profile，可独立覆盖任一维度）
  # 至少声明 1 个 gatekeeper 或非空 criteria；省略 criteria 时仅运行 gatekeeper（不启动 LLM QC Session）
  qc {
    sandbox                = null # 可选：覆盖为如 sandbox.sec_audit 换用专用审计镜像（gatekeeper 与只读 QC 均在此沙箱中运行）
    harness                = null # 可选：覆盖为如 harness.antigravity 做跨模型/跨 Harness 独立质检
    model_provider         = null # 可选：显式写 null 可豁免继承父 worker 的 model_provider
    model                  = "claude-opus-4-6"
    profile                = null
    reasoning_effort       = "high"
    max_qc_rounds          = 3
    max_gatekeeper_reworks = 3 # 可选：整数 >= 0，默认 3（独立于 max_qc_rounds 计数）

    # 确定性守门员：在 QC 沙箱内先于 LLM QC 执行命令，校验真实退出码与干净工作树（支持 dynamic "gatekeeper"）
    gatekeeper "unit_test" {
      command                = ["go", "test", "./...", "-count=1"]
      working_dir            = "."
      timeout                = "10m"
      expect_exit_code       = 0
      require_clean_worktree = true
    }

    criteria = { # 可选：省略或为 null 时仅执行 gatekeeper，不启动 LLM QC
      both_directions = "验证关闭通知不发送且开启通知仍正常发送。"
    }
  }

  # 显式跨节点受控返工（target 必须为正向 DAG 中的祖先节点）
  fallback "rework_tasks" {
    on          = ["qc_exhausted", "gatekeeper_exhausted", "human_returned_upstream"]
    target      = worker.tasks
    max_reworks = 2
    artifacts   = [artifact("test_report")]
  }
}
```

**`skill_directories` 三类路径与 Plan/Archive 期 Fail-Fast 校验**：
`worker`、`dynamic_worker`（Plan 期已知时）与 `qc` 中的 `skill_directories` 在打包 `.sofaplan` 时按以下规则分类校验并改写：
1. **容器内路径**：以 `/workspace`（`/workspace` 或 `/workspace/...`）或 `/.sofa/imports/` 开头的路径代表克隆仓库或导入产物中的运行时目录；客户端不打包、不校验是否存在，在导出计划中保持原样。
2. **Bundle 内路径**：`${path.module}/...` 求值结果（`config/...`、`modules/<name>/...`）或相对当前模块源目录且解析后仍位于模块/根 Bundle 树内的路径（如 `./skills`、`skills`、`../shared-skills`）；校验对应目录在 Bundle 中真实存在，缺失则立即报错（包含节点地址与路径），并将计划内路径规范化为 `config/...` 或 `modules/<name>/...`。
3. **外部本地路径**：逃逸当前 Bundle 树的相对路径（如 `../agent-skills`）、`~/...`（展开用户主目录）及非 `/workspace` / `/.sofa/imports/` 的宿主机绝对路径（如 `D:/x`、`C:\x`、`/home/u/x`）；打包前必须在客户端存在且为目录（不允许符号链接，缺失或非法则 Fail-Fast 报错并指明节点地址与原始路径），整个目录树按权限规则打包进归档 `bundle/external_skills/<hash>/`（`<hash>` 为规范化绝对路径 SHA-256 前 16 位十六进制），并将计划内条目改写为 `external_skills/<hash>`。

#### 4) `dynamic_worker "<name>"`

运行时按上游确定后的映射展开独立节点与分支（空映射不生成节点或分支）；对外暴露 `.workers` 与 `.work_branches`。`parallelism`（正整数）在 `RunActor` 派发期强制执行：同一 `dynamic_worker` 下 `QUEUED_SLOT`、`RUNNING`、`WAITING_HUMAN` 状态的展开实例总数不得超过该值，剩余 `PENDING` 实例按展开键（expansion key）字典序依次派发，任一在途实例进入 `SUCCEEDED`、`PAUSED` 或 `FALLBACK_TRIGGERED` 后立即补位；`serial = true` 等价于 `parallelism = 1`，省略 `parallelism` 时保持无界并发。

```hcl
dynamic_worker "verify_notifications" {
  parallelism = 4
  serial      = false

  dynamic "worker" {
    for_each = jsondecodewithtype(
      worker.discover.result,
      object({ checks = map(string) })
    ).checks
    iterator = check

    content {
      based_source  = worker.discover.work_branch
      model         = var.model
      system_prompt = "完成单项邮件通知验证。"
      prompt        = "验证 ${check.key} 满足：${check.value}。"

      qc {
        gatekeeper "test" {
          command = ["go", "test", "./..."]
        }
      }
    }
  }
}
```

#### 5) `merge "<name>"`

纯确定性串行集成工序（不内置改业务代码的冲突修复 Agent，采用**严格源头负责制**）：若候选分支 rebase 冲突或未通过 `gatekeeper` 重测，丢弃临时树，将原上游 `worker` 新一轮基线升级至当前集成分支最新 SHA 并附带报错证据精准退回原 `worker` 修复；合入成功后禁止回滚，仅允许向前修复。

```hcl
merge "integrate" {
  based_source   = worker.discover.work_branch
  target_branch  = null # 可选：省略时创建本 Run 独占的受管 work_branch；指定时合入对应目标分支
  sources        = dynamic_worker.verify_notifications.work_branches
  strategy       = "rebase"
  max_reworks    = 2
  human_approval = "optional"

  gatekeeper "regression" {
    command = ["go", "test", "./...", "-count=1"]
  }
}
```
