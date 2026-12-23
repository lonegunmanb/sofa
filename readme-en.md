# sofa

> [中文](./README.md) | English

**SOftware FActory** is a system for software production. It uses declarative HCL to define workflows, Dapr Actors to maintain a distributed control plane, human decisions for approvals, and persistent checkpoints for recovery across machines. It can accept human tasks directly or provide the execution capability used by The Machine to build software tools.

> **Status notice:** `sofa` is actively tested and self-hosted in **single-machine mode (`sofa server --dev`)**. **Cluster / distributed mode has not been tested yet and is not recommended for production use.**

## Quick Start (Single-Machine / Offline-Ready Release)

Download a prebuilt archive from [GitHub Releases](https://github.com/lonegunmanb/sofa/releases) to run `sofa` on a single machine (including air-gapped / offline environments) **without installing Dapr separately**.

### 1. Download and extract the main archive

Download `sofa_<version>_<os>_<arch>.tar.gz` (or `.zip` on Windows) and extract it into any directory. The archive already bundles:

- `sofa` (or `sofa.exe`, with the WebUI embedded)
- `daprd` (or `daprd.exe`)
- `scheduler` (or `scheduler.exe`)

`sofa server --dev` automatically discovers `daprd` and `scheduler` placed alongside the `sofa` binary. Verify the installation:

```bash
./sofa version
```

### 2. Download and install harness plugins

Download the self-contained harness plugin archives you need from the same release (`sofa-harness-copilot`, `sofa-harness-codex`, `sofa-harness-claude`) and extract them to `~/.sofa/plugins/sofa-harness-<name>/<os>_<arch>/` (or set `SOFA_PLUGIN_DIR`):

```bash
# Example on Linux/macOS (replace linux_amd64 with your target linux_arm64 / darwin_arm64)
mkdir -p ~/.sofa/plugins/sofa-harness-codex/linux_amd64
unzip sofa-harness-codex_linux_amd64.zip -d ~/.sofa/plugins/sofa-harness-codex/linux_amd64
```

> **Picking the right plugin architecture:**
> - For **`sandbox.runtime = "host"`**, install the **host** architecture archive (e.g., `darwin_arm64` on Apple Silicon, `windows_amd64` on Windows).
> - For **container sandboxes** (`podman`, `docker`, `nerdctl`, `katacontainer`), plugins execute inside the Linux container, so install the **container** architecture archive (`linux_amd64` or `linux_arm64`).

### 3. Start the single-machine control plane

```bash
# Linux / macOS
./sofa server --dev --max-concurrency 4

# Windows (PowerShell)
.\sofa.exe server --dev --max-concurrency 4 --disable-gpu
```

Open `http://127.0.0.1:8080` in your browser to access the WebUI dashboard (DAG view, live logs, Decision Command Center, and worker status).

### 4. Submit a workflow

Inside a directory containing `*.sofa.hcl` files:

```bash
./sofa init .
./sofa plan --out run.sofaplan
./sofa apply --server http://127.0.0.1:8080 --detach run.sofaplan
```

> **Air-gapped / offline environments:** Once the `sofa` archive and matching plugin archives are copied over, the offline host only needs `git`, your chosen container runtime + offline base images (not needed for `runtime = "host"`), an internal model gateway (`model_provider.endpoint`), and an internal Git repository (`source.url`). When `harness "<name>" {}` omits `source`, `sofa` resolves plugins strictly from local disk without contacting GitHub.

> **Cluster / distributed mode disclaimer:** While the control plane is architected on Dapr Actors for distributed execution, **cluster / multi-machine mode has not been tested yet**. Sections below describing multi-machine scheduling reflect the architecture design; use single-machine `--dev` mode for now.

## Design Goals

- Express software-production workflows as auditable DAG plans that may be submitted for execution after human review.
- Manage workflows, nodes, Sessions, checkpoints, and artifacts as traceable persistent state instead of relying on a single process or message.
- Run different nodes in the same workflow on different machines and resume from the latest complete checkpoint after failures.
- Enforce filesystem permissions through runtime, containers, and mounts rather than prompt instructions.
- Include quality control, deterministic gates, human decisions, and Git delivery in the execution flow.

## Declarative Workflows and Plans

A directory is a workflow. HCL files in the directory share configuration scope; there is no need to wrap everything in a `workflow` block. All block names use lower snake case. A workflow uses `variable` blocks for inputs such as requirements, repositories, and models, `worker` blocks for tasks such as requirements analysis, architecture, implementation, or testing, and nested `module` blocks for reusable workflows.

References and explicit dependencies together generate a DAG plan. Configuration dependencies must be acyclic. Runtime execution can return failure reports and other materials to a predecessor through an explicitly declared fallback, enabling controlled rework cycles.

The top-level `source` block declares a code source. You may add zero or more labeled `preserve` blocks to retain upstream branches during cleanup. For example, preserve the implementation worker's work branch:

```hcl
source "project" {
  url    = var.repository_url
  branch = var.source_branch
}

preserve "final_branch" {
  upstream = worker.implement
}
```

Every `worker` must use `upstream` to select its upstream reference. It may reference `source.project`, a predecessor worker `worker.<name>`, or `merge.<name>`; when you need a specific branch or tag, write `upstream = { source = source.project, ref = "release/1.0" }`. The runtime pins the starting version to a commit SHA and assigns each instance a unique `work_branch`; it does not modify the starting branch directly. Static and dynamically generated workers follow the same order: register the work branch in the Run's global registry, and only then create the branch from the pinned commit after registration succeeds. Sessions produce candidate changes; the trusted runtime validates and pushes them.

When a Run ends, whether successfully or with an error, or when a task is deleted, the runtime cleans up intermediate branches created for that Run according to the registry. `source` branches and branches matching a `preserve` block are retained; branches not registered as Run resources are outside the cleanup scope.

## Control-Plane Architecture and Distributed Design

The control plane is built on Dapr Actors (single-machine `--dev` mode runs the same Actor topology via bundled `daprd` + `scheduler`; **multi-machine cluster mode is currently untested**):

| Component | Responsibility |
| --- | --- |
| OperatorActor | Manage the global Run registry, global pause/resume, and emergency stop (E-Stop) entry points (verified with `RunActor` in the `OperatorRunGlobal` TLA+ model) |
| RunActor | Drive per-Run DAG scheduling, dependency gates, `after` chains, manual intervention x async Git promotion (`RunInterventionGit` TLA+ model), and reconciliation |
| TaskActor / NodeActor | Model-driven `nib` actor managing per-node execution, Work/QC Sessions, checkpoints, diary conversations, and human decisions (`Task` / `TaskWorkerCluster` / `TaskRegistryCluster` TLA+ models) |
| MergeActor | Model-driven & TLA+-verified actor (`Merge` / `MergeRegistryCluster`) that serially integrates onto target branches, handles conflicts, and reruns gates |
| PublicationActor | Model-driven & TLA+-verified actor (`Publication`) that confirms arbitrary monotonic-epoch work-branch publication before releasing Merge/downstream nodes |
| ProcessRegistryActor | Model-driven & TLA+-verified actor (`ProcessRegistry` / `DispatcherRegistry`) that tracks worker processes, resource capacity, taints, and liveness |
| WorkerDaemon | Launch/manage sandbox containers on a host, run stateless `nib.harness.v2` Agent Harness plugins behind a TLA+-verified `TurnGate`, and stream scrubbed logs and status |

### Modular `nib/` Core & Model-Driven Formal Verification

- **Modular `nib/` core**: Extracted domain-agnostic runtime infrastructure into standalone packages (`nib/actor`, `nib/actorrt`, `nib/actorspec`, `nib/daprhost`, `nib/sched`, `nib/session`, `nib/specgen`, `nib/tlcrunner`, `nib/turnrt`, `nib/worker`, `nib/harness`, etc.), backed by a zero-copy read-only turn fast path and O(1) COW state mutations.
- **15 TLA+-verified models & lock gate**: Single-actor and cross-actor cluster protocols (including `OperatorRunGlobal`, `RunInterventionGit`, `TaskWorkerCluster` cancel/abort/E-Stop interleavings, `TaskRegistryCluster`, `DispatcherRegistry`, `MergeRegistryCluster`, `Publication`, and `TurnGate`) dual-generate production Go code (with generated `CheckInvariants` and `VerifyDomainParity`) and TLA+ specs, guarded by the `hookspurity` domain linter, `verification/tla/generated/proofs.lock.json`, differential TLC verification (containerized or local Java fallback), and negative-control tests.

After a node completes, it notifies the Operator, which discovers the next batch of runnable nodes. Notifications are not the only source of progression: Actor persistent state and reminders must support recovery and state reconciliation. Operator scheduling operations must remain short and must not be blocked by long-running Agent work.

Every worker process generates a new `process_id`, establishes an addressable Dapr service endpoint, and then registers it. It continuously reports liveness. A communication failure only makes the process suspected; it does not prove that the host is dead. The Operator records the process and execution epoch associated with each node. After failover, a new epoch is created and the old execution loses authority to update checkpoints or publish results. Repeated dispatches and completion notifications must be handled idempotently.

Kubernetes is not required. Manual startup of Dapr sidecars is also supported.

## Workers, Sessions, and Isolation

A `worker` can describe a small task or an entire specification-driven implementation flow. Following [r42](https://github.com/lonegunmanb/r42#example), it orthogonally composes `sandbox`, `harness`, `model_provider`, and `model`, with configurable retries (`retry`), reasoning effort (`reasoning_effort`), writable paths (`writable_paths`), custom tools (`go_tool` / `external_tool`), MCP servers (`mcp_server`), and scheduling `tolerations`.

Supported Agent Harness plugins (all isolated behind a `hashicorp/go-plugin` gRPC boundary): `copilot`, `codex`, `claude`, and `agy`.

A `worker` may configure a Work Session, an independent read-only QC Session, and an optional `arbitrator "duo_review"` dual-expert arbitration protocol (concurrently invoking two independent read-only experts when QC deadlocks, or escalating to a human decision). Work and QC within the same epoch share one sandbox container (isolated via `exec` and read-only workspace boundaries); the candidate is frozen during QC so code cannot change while being reviewed.

A node may publish a successful result only after passing configured quality checks and deterministic `gatekeeper` commands. A report claiming "passed" never substitutes for real exit codes, test records, and commit verification.

The `sandbox` block configures the image, runtime, network, resource limits (`resources`), and mounts (`mount`). Supported runtimes:

- `podman` (default container runtime)
- `docker`
- `nerdctl`
- `katacontainer` (isolated MicroVM kernel; supports `driver = "nerdctl"` or `driver = "docker"`)
- `host` (direct host execution; requires `--allow-host-sandbox`, enabled by default in `--dev` mode)

Agent Harness plugins are mounted read-only into the container. Project workspace access is enforced via `writable_paths` across built-in file tools and host-managed tools.

Apart from explicitly shared project volumes and read-only runtime materials, the rest of the filesystem stays isolated. Different nodes use separate project work copies and exchange changes through Git and Artifacts.

Running nodes also support **read-only sidecar queries** via `sofa runs ask` (or REST/MCP `sidecar-ask`) powered by native session fork, allowing operators to inspect an active Agent's reasoning and context without interrupting the main session.

## Checkpoints and Recovery

Every Work/QC Session has an independent diary. Each batch of tool calls initiated by one model response counts as one turn. Before the runtime continues, it requires a complete checkpoint every N turns, when the Session enters human wait, and when the worker finishes normally.

A diary is intermediate memory actively maintained by the Session. It records work completed since the previous entry, discoveries and validated hypotheses, decision rationale, test evidence, unresolved issues, and the next plan. It differs from the complete message stream, belongs to a stable logical Session, and is not tied to a temporary container.

Humans may insert comments into the diary for the current `worker` at any time. Before every tool call, the Session checks the diary and injects new comments for that `worker` as user messages. Before the system sends a user message to a Session, it checks for new comments: if present, it delivers the human comments first and then processes the originally scheduled message.

When asking a question, a human may select "wait for confirmation after response." After receiving a tagged question, the Agent must answer first and then call the designated pause tool, placing the Session into human wait. The originally scheduled message does not trigger resumed execution; execution continues only after a human gives the next instruction. Ordinary comments neither require a pause nor represent approval.

Checkpoints are maintained by the runtime; workflow authors do not declare them in HCL.

When saving a checkpoint, the runtime writes the diary and records the current Git commit SHA first. It then commits changes and pushes the checkpoint branch to the remote. If the commit creates a new SHA, that final SHA must be appended to the diary entry corresponding to the commit; the pre-commit SHA cannot be treated as the pushed version. The checkpoint is complete only after confirming that the remote branch matches the diary, that the diary and recovery metadata are in shared persistent storage, and that required non-Git files have been uploaded.

During recovery, the runtime verifies the SHA in the latest diary record against the latest SHA in the remote checkpoint branch. If they do not match, it discards the mismatched candidate and searches backward through the checkpoint sequence until it finds the latest complete checkpoint aligned with a commit in both the diary and remote branch history. Without a match, it cannot recover. Checkpoints that exist only locally or are incomplete cannot be used.

A new machine obtains code, inputs, and the diary stream from the selected checkpoint and continues with the diary as historical memory. The original message stream is retained as evidence for on-demand inspection and does not need to be replayed in full. Unsaved progress may need to be repeated, so external operations must be idempotent or reconciled during recovery.

## Merge and Artifacts

An explicit `merge` worker receives parallel development results. Merge requests arrive through a persistent queue rather than waiting in a long-lived HTTP request; a received request must not be silently dropped while the Actor is busy. The Merge Actor serially rebases, resolves conflicts, and reruns tests against the target branch.

Before changes successfully enter the shared integration branch, evidence may be returned to development. After successful integration, fixes proceed forward. Pushing a checkpoint branch is not the same as merging into the shared branch.

A `worker` can output structured data directly with an HCL Object. Outputting a path does not transfer a file. To let downstream nodes read an intermediate design document, either commit the file to a conventional repository-relative path and let downstream nodes read it using the commit SHA and repository-relative path, or declare the file or directory in an `artifact` block and let downstream nodes import it through `import_artifact` and read it from a local path.

The global Artifact registry manages files and directories per Run. After upload, it returns an Artifact ID. `artifact` declares an output, and `import_artifact` declares imported materials and dependencies. Interpolation in prompts explicitly tells the Agent which Artifacts and content to read. Artifact IDs, not producer-local paths, cross machines. Published Artifact versions are immutable, and consumers bind to exact versions.

Temporary Artifacts are cleaned up when the workflow completes or is deleted. Deliverables, reports, and decision evidence that must be kept long-term must be saved to an explicit permanent location.

## Human Decisions

Any Work/QC Session may request human intervention, and HCL may declare mandatory human decision points. Decision forms include option selection, custom answers, free-form questions, follow-up questions, and requests for additional exploration. The Agent should submit context, proposed approaches, evidence, and a recommendation, then continue only after a human makes an explicit decision.

Waiting for a human is a normal execution state. Questions and materials are bound to specific versions and checkpoints. Containers may be released while waiting. Ordinary discussion is not approval; approvals cannot be reused after materials change or a new version is produced.

## API, Dashboard, and Task Lifecycle

Single-machine and distributed modes expose a consistent management interface shared by the dashboard, CLI, MCP Server (`/mcp` with SEP-3415 event streams, `sofa runs wait`, and `sofa events watch`), and external systems. The HTML dashboard displays workflow lists, an interactive DAG canvas, node details, live logs, variables/outputs, checkpoints, node divergence (`diverge`), and rerun controls, alongside the Decision Command Center with isolated artifact previews, discussion threads, and final approvals.

Humans may request additional experiments from a decision card. When the Agent finishes, it updates the materials and waits again. Answers are saved reliably before the Operator advances. If a Run is manually paused, submitting an answer does not automatically release the pause. Agent-generated HTML prototypes and other materials must be displayed in isolation and must not obtain dashboard identity or submit decisions on behalf of a human.

`apply` always means submit a task. Management operations then use the CLI, API, or dashboard:

- **Single-machine mode (tested):** `sofa server --dev` launches bundled `daprd`, `scheduler`, and a local WorkerDaemon with local persistent state and full recovery semantics.
- **Distributed / cluster mode (untested):** Designed on Dapr Actors, shared state stores, and pub/sub; multi-machine deployment has not been tested yet.
- **Pause:** No new node is started. Running sessions are asked to hand in their work (checkpoint) and release their execution slot; pass `grace_seconds` to force-terminate sessions that do not. Supports global pause/resume and harness-first emergency stop (E-Stop).
- **Pause Immediate:** Do not wait for sessions to hand in; force-terminate running work right away (progress since the last checkpoint is discarded).
- **Failed-node recovery (`resume` / `force-succeed`):** Resume a `FAILED` worker node from its latest complete checkpoint with a reset QC round budget, or `force-succeed` a verified checkpoint to hand off downstream. Transient remote Git operations automatically retry with exponential backoff and jitter.
- **Manual rerun:** May target running or errored nodes; old execution must be isolated and affected downstream results handled.
- **Delete task:** Stop and isolate residual execution, clean up task-owned resources (including batched remote branch deletion, unregistered `sofa/ckpt` / `sofa/candidate` prefix sweep, and stale `PENDING` decision pruning), and retain `source` branches and branches declared by `preserve`.

## Example: From Specification to Code

The following maps Anil Bapat's [specification-driven development workflow](https://www.linkedin.com/pulse/spec-driven-development-smarter-way-build-ai-anil-bapat-ern7c/) to four `worker` blocks. For the requirement "the user can disable email notifications," the workflow first confirms observable behavior, then decides how to implement it.

The HCL below is a simplified conceptual illustration (see `examples/copilot-agy-self-host` below for a complete runnable configuration). Specifications and task lists are transferred through Git commits. Design documents are not added to the repository and are transferred as Artifacts. Each of the first three stages waits for human review of the current document, and downstream nodes read only approved versions. `upstream` points at a code-producing block (`source` / `worker` / `merge`) or an explicit `{ source = source.<name>, ref = "<branch_or_tag>" }` and selects the baseline for a new work branch, while `import_artifact` imports a file at the upstream Artifact version. In this example, `import_artifact.design.path` is the file path **at the consumer**.

```hcl
worker "specify" {
  upstream     = source.project
  prompt       = "Given the requirement ${var.requirement}, describe who can disable notifications and which emails stop being sent. Save the specification to docs/spec.md."
  output       = { spec_path = "docs/spec.md" }
}

worker "plan" {
  upstream     = worker.specify
  prompt       = "Read ${worker.specify.output.spec_path} from the repository, design preference storage, pre-send checks, and the test strategy, then save the design to ${artifact("design").path}."

  artifact "design" {
    type = "file"
    path = "plan.md"
  }
}

worker "tasks" {
  upstream     = worker.specify
  import_artifact "design" {
    sources = [worker.plan.artifact.design]
  }
  prompt = "Read the imported design at ${import_artifact.design.path}, split it into small dependency-ordered tasks, list acceptance conditions for each item, and save the checklist to docs/tasks.md."
  output = { tasks_path = "docs/tasks.md" }
}

worker "implement" {
  upstream     = worker.tasks
  prompt       = "Read ${worker.tasks.output.tasks_path} from the repository and implement items in dependency order. Send each item to QC, and start the next item only after tests pass and a human approves the commit."
}
```

For example, "save notification preferences" and "check preferences before sending" can be reviewed separately. The latter must prove that notifications are not sent after disabling and still sent after enabling. QC failure returns to development with test evidence. After passing, the human reviews a small candidate change, and the approved commit becomes the baseline for the next item.

### Generate Workers from Upstream Results

If the number of acceptance items is known only after an upstream worker completes, declare a `dynamic_worker`. For example, `worker.discover` inspects the code and publishes the affected email types and their acceptance conditions as `output.checks`. The `workers = [for ... : { ... }]` list below iterates over that map: every entry creates an independent worker whose `name` is the instance key, dispatch follows the list index order, and an empty list creates no node or branch.

```hcl
dynamic_worker "verify_notifications" {
  workers = [
    for check_key, check_value in worker.discover.output.checks : {
      name     = check_key
      upstream = worker.discover
      prompt   = "Verify that email type ${check_key} satisfies these conditions: ${check_value}. Run the relevant tests and record the result."
    }
  ]
}
```

## Complete Copilot + Antigravity Self-Hosting Example

The repository includes a complete, compilable self-hosting workflow at [`examples/copilot-agy-self-host`](./examples/copilot-agy-self-host). It wires the whole "plan → slice implementation → QC → delivery" pipeline together:

1. `worker "plan_slices"` reads `var.slice_prompt`, splits the requirement into **ordered** slices, and submits `{"slices": [{"name": "...", "prompt": "..."}]}` through the custom terminate tool `go_tool "submit_slice_plan"` (at least one slice; names non-empty and unique).
2. `serialized_worker "implement_slices"` expands the plan with `jsondecodewithtype(worker.plan_slices.result, ...)` and runs the slices strictly in declaration order: each slice starts from the **commit published by the previous slice** instead of re-resolving a branch.
3. Every slice goes through Copilot implementation, deterministic gatekeepers, and an independent read-only Antigravity QC auditor.
4. Delivery is controlled by four boolean toggles, all defaulting to `false` (local chaining, no PR delivery).

### Configurable `after` chain

`local.slice_after_steps` assembles each slice's `after` chain in a fixed order; the toggles decide which steps mount. Each element is written as `[for step in [ref] : step if <toggle>]` rather than `<toggle> ? [ref] : []`: the conditional form unifies `[]` with the block reference into `list(map(string))` and loses block-reference identity, while a `for` expression yields a tuple that preserves each element's own object type. `concat` order is execution order.

| Planning approval | `review_before_pr` | `enable_pr_delivery` | `review_pr` | `worker.plan_slices.after` | Each slice's `after` |
|---|---|---|---|---|---|
| false | false | false | false | `[]` | `[]` |
| false | true | false | false | `[]` | `[trap.human.review_code]` |
| true | false | false | false | `[trap.human.approve_plan]` | `[]` |
| true | true | false | false | `[trap.human.approve_plan]` | `[trap.human.review_code]` |
| false | true | true | false | `[]` | `[trap.human.review_code, action.github_pr.upsert_pr, trap.github_pr.wait_merged]` |
| false | true | true | true | `[]` | `[trap.human.review_code, action.github_pr.upsert_pr, trap.human.review_pr, trap.github_pr.wait_merged]` |
| true | true | true | true | `[trap.human.approve_plan]` | `[trap.human.review_code, action.github_pr.upsert_pr, trap.human.review_pr, trap.github_pr.wait_merged]` |

### `main.sofa.hcl` (excerpt)

```hcl
source "repo" {
  url       = var.repo_url
  branch    = var.base_branch
  token_ref = var.git_token_ref
}

sandbox "go_dev" {
  runtime = "host"
}

harness "copilot" {}
harness "agy" {}

model_provider "work" {
  type        = var.work_provider_type
  endpoint    = var.work_api_url
  wire_api    = var.work_wire_api
  api_key     = var.work_api_key
  api_key_ref = var.work_api_key_ref
}

go_tool "submit_slice_plan" {
  description = "Submit the ordered list of scoped implementation slices for downstream serialized_worker execution."
  source      = <<-GO
    type SlicePlan struct {
      Name   string `json:"name"`
      Prompt string `json:"prompt"`
    }

    type Input struct {
      Slices []SlicePlan `json:"slices"`
    }

    type Output struct {
      Slices []SlicePlan `json:"slices"`
    }

    func Invoke(_ context.Context, in Input) (ToolResponse[Output], error) {
      // At least one slice; name and prompt must be non-empty and name must be unique,
      // otherwise return Accepted = false plus an Issue.
      return ToolResponse[Output]{Accepted: true, Output: &Output{Slices: cleaned}}, nil
    }
  GO
}

trap "human" "review_code" {
  prompt  = "Review the slice implementation before opening or updating its pull request."
  pass_on = ["approve"]

  option "approve" { label = "Approve" }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }
}

action "github_pr" "upsert_pr" {
  config {
    from = {
      commit_sha  = caller.commit_sha
      work_branch = caller.work_branch
    }
    into = {
      url    = source.repo.url
      branch = var.base_branch
    }
    title = "sofa slice ${caller.name}"
    body  = "Automated slice delivery for ${caller.name}."
  }
}

trap "github_pr" "wait_merged" {
  source    = source.repo
  pr_number = action.github_pr.upsert_pr.pr_number
  pass_on   = ["merged"]
}

locals {
  slice_after_steps = concat(
    [for step in [trap.human.review_code] : step if var.review_before_pr],
    [for step in [action.github_pr.upsert_pr] : step if var.enable_pr_delivery],
    [for step in [trap.human.review_pr] : step if var.enable_pr_delivery && var.review_pr],
    [for step in [trap.github_pr.wait_merged] : step if var.enable_pr_delivery],
  )
}

worker "plan_slices" {
  upstream          = source.repo
  sandbox           = sandbox.go_dev
  harness           = harness.copilot
  model_provider    = model_provider.work
  model             = var.work_model
  writable_paths    = []
  terminate_tool_id = go_tool.submit_slice_plan.id
  # Mounts [trap.human.approve_plan] when planning approval is enabled; taken as the default (off) here.
  after             = []

  system_prompt = <<-EOT
    Decompose the requirement into minimal, single-purpose, independently verifiable slices.
    Emit the slices as an ORDERED list: later slices build directly on the previous slice's committed work.
    Do NOT edit any workspace files; call `submit_slice_plan` with {"slices": [{"name": "<short slice key>", "prompt": "<detailed slice prompt>"}]} when ready.
  EOT

  prompt = var.slice_prompt
}

serialized_worker "implement_slices" {
  upstream = worker.plan_slices

  workers = [
    for slice in jsondecodewithtype(
      worker.plan_slices.result,
      object({ slices = list(object({ name = string, prompt = string })) })
    ).slices : {
      name           = slice.name
      sandbox        = sandbox.go_dev
      harness        = harness.copilot
      model_provider = model_provider.work
      model          = var.work_model
      writable_paths = var.writable_paths
      after          = local.slice_after_steps

      system_prompt = "Follow AGENTS.md and .specify/memory/constitution.md strictly, and write a concise change summary to ${artifact(\"summary\").path}."

      prompt = <<-EOT
        Slice Key: ${slice.name}

        ${slice.prompt}
      EOT

      artifacts = {
        summary = {
          type        = "file"
          path        = "summary.md"
          description = "Implementation summary, modified files, and verification results."
          required    = true
          non_empty   = true
        }
      }

      qc = {
        harness          = harness.agy
        model_provider   = null
        model            = var.qc_model
        max_qc_rounds    = 3

        gatekeepers = [{
          name                   = "go_quality"
          command                = ["go", "run", "./scripts/check-go-quality.go"]
          working_dir            = "."
          timeout                = "10m"
          expect_exit_code       = 0
          require_clean_worktree = true
        }]

        criteria = {
          spec_and_contracts = "Verify production code satisfies AGENTS.md, the active feature spec, and frozen contracts; only real engineering defects are blockers."
          tdd_and_tests      = "Verify tests cover every required behavior and failure path without skipped assertions or mocked-away invariants."
          code_quality_scope = "Verify clean, minimal, idiomatic code with no out-of-scope edits and a factually accurate summary artifact."
        }
      }
    }
  ]
}

preserve "integration_branch" {
  upstream = serialized_worker.implement_slices
}
```

### `variables.sofa.hcl` (delivery toggles)

All four toggles are `bool` and default to `false`. The planning-approval toggle mounts `trap.human.approve_plan` between planning and implementation (see the file for its exact declaration).

```hcl
variable "review_before_pr" {
  type        = bool
  description = "Mount `trap.human.review_code` after each slice's QC pass so a human reviews the code before its pull request is opened or updated."
  default     = false
}

variable "enable_pr_delivery" {
  type        = bool
  description = "Deliver each slice through `action.github_pr.upsert_pr` + `trap.github_pr.wait_merged` instead of chaining locally. When false, slices chain locally and `preserve.integration_branch` keeps the final branch."
  default     = false
}

variable "review_pr" {
  type        = bool
  description = "Mount `trap.human.review_pr` after the pull request is opened or updated and before waiting for merge. Only meaningful when `enable_pr_delivery = true`."
  default     = false
}
```

### `outputs.sofa.hcl`

```hcl
output "final_commit_sha" {
  description = "Final Git commit SHA produced by the last implemented slice."
  value       = serialized_worker.implement_slices.commit_sha
}

output "final_branch" {
  description = "Managed Git branch containing the final implemented slice."
  value       = serialized_worker.implement_slices.work_branch
}
```

See [`examples/copilot-agy-self-host/README.md`](./examples/copilot-agy-self-host/README.md) for installation and run commands, and [`examples/README.md`](./examples/README.md) for all official templates and patterns.

## Production Workflow Best Practices

Across real self-hosting runs, the following workflow patterns dramatically improve convergence speed, defect catch rate, and model cost efficiency (see [`examples/two-worker-test-first`](./examples/two-worker-test-first) and [`examples/README.md`](./examples/README.md) for runnable HCL):

- **Two-Worker Test-First (`*_tests` → `*_impl`)**: Split complex slices and bug fixes into two sequential workers. `*_tests` runs on the stronger reasoning/QC model to front-load reproduction and 4-method (boundary, equivalence, dataflow, exploratory) tests marked with `t.Skip("pending implementation in next worker")`; `*_impl` runs on the fast work model to remove `t.Skip` and implement the fix while QC forbids deleting or weakening those assertions.
- **Two-Phase QC, Regression Test Hints & `revise_triage`**: Round-1 QC performs an exhaustive pass requiring actionable `repro_snippet`, `repair_hint`, and concrete regression test cases on every blocker; Round 2+ focuses strictly on fixes and regressions, backed by stateless `revise_triage` to circuit-break pedantic loops.
- **Contract-First for Multi-Layer Tasks**: Freeze shared interfaces, DTOs, and error contracts with a mock end-to-end call-chain smoke test in a thin upstream slice before fanning out parallel implementation workers.
- **Incremental Gatekeepers**: Omit `verify-tla.sh` on slices that do not touch `contracts/actors/**` or `verification/tla/**`, and scope `go test` / lint to changed packages plus their reverse-dependency closure; run full formal and `-race` gates on TLA-touching and final acceptance slices.

## Observability and Traceability

Data is organized by Run, node, Session, and execution epoch, with logs at defined levels for inputs, model responses, tool calls, command execution, test output, and state changes. Diaries, human decisions, and publication records are also first-class data.

The system should make every piece of software traceable to the requirements it implements, the nodes that produced it, the validation it passed, the human decisions made, and the checkpoints from which execution recovered.
