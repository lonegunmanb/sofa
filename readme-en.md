# sofa

> [中文](./README.md) | English

**SOftware FActory** is a system for software production. It uses declarative HCL to define workflows, Dapr Actors to maintain a distributed control plane, human decisions for approvals, and persistent checkpoints for recovery across machines. It can accept human tasks directly or provide the execution capability used by The Machine to build software tools.

> **Design status:** This README describes the current design overview. It does not mean every capability is implemented. Concrete HCL fields, API paths, and state-machine details must be finalized in implementation specifications.

## Design Goals

- Express software-production workflows as auditable DAG plans that may be submitted for execution after human review.
- Manage workflows, nodes, Sessions, checkpoints, and artifacts as traceable persistent state instead of relying on a single process or message.
- Run different nodes in the same workflow on different machines and resume from the latest complete checkpoint after failures.
- Enforce filesystem permissions through runtime, containers, and mounts rather than prompt instructions.
- Include quality control, deterministic gates, human decisions, and Git delivery in the execution flow.

## Declarative Workflows and Plans

A directory is a workflow. HCL files in the directory share configuration scope; there is no need to wrap everything in a `workflow` block. All block names use lower snake case. A workflow uses `variable` blocks for inputs such as requirements, repositories, and models, `worker` blocks for tasks such as requirements analysis, architecture, implementation, or testing, and nested `module` blocks for reusable workflows.

References and explicit dependencies together generate a DAG plan. Configuration dependencies must be acyclic. Runtime execution can return failure reports and other materials to a predecessor through an explicitly declared fallback, enabling controlled rework cycles.

The top-level `source` block declares a code source. You may add zero or more `preserve` blocks, each specifying a branch to preserve during cleanup with `url` and `branch`. For example, preserve the implementation worker's work branch:

```hcl
source "project" {
  url    = var.repository_url
  branch = var.source_branch
}

preserve {
  url    = var.repository_url
  branch = worker.implement.work_branch
}
```

Every `worker` must use `upstream` to select its upstream reference. It may reference `source.project`, a predecessor worker `worker.<name>`, or `merge.<name>`; when you need a specific branch or tag, write `upstream = { source = source.project, ref = "release/1.0" }`. The runtime pins the starting version to a commit SHA and assigns each instance a unique `work_branch`; it does not modify the starting branch directly. Static and dynamically generated workers follow the same order: register the work branch in the Run's global registry, and only then create the branch from the pinned commit after registration succeeds. Sessions produce candidate changes; the trusted runtime validates and pushes them.

When a Run ends, whether successfully or with an error, or when a task is deleted, the runtime cleans up intermediate branches created for that Run according to the registry. `source` branches and branches matching a `preserve` block are retained; branches not registered as Run resources are outside the cleanup scope.

## Distributed Execution

Distributed mode is built on Dapr Actors. Different DAG nodes in a workflow may be scheduled on different machines:

| Component | Responsibility |
| --- | --- |
| Globally fixed identity Operator Actor | Manage Runs, advance the DAG, schedule nodes, reconcile execution state, and recover |
| DAG Node Actor | Manage worker execution, Work/QC Sessions, checkpoints, and results |
| Merge Actor | Serialize integration onto a target branch, handle conflicts, and rerun tests |
| ProcessRegistryActor | Register worker processes, startup identity, service address, and liveness |
| Worker process service | Start or stop containers on a host and report local execution status |

After a node completes, it notifies the Operator, which discovers the next batch of runnable nodes. Notifications are not the only source of progression: Actor persistent state and reminders must support recovery and state reconciliation. Operator scheduling operations must remain short and must not be blocked by long-running Agent work.

Every worker process generates a new `process_id`, establishes an addressable Dapr service endpoint, and then registers it. It continuously reports liveness. A communication failure only makes the process suspected; it does not prove that the host is dead. The Operator records the process and execution epoch associated with each node. After failover, a new epoch is created and the old execution loses authority to update checkpoints or publish results. Repeated dispatches and completion notifications must be handled idempotently.

Kubernetes is not required. Manual startup of Dapr sidecars is also supported.

## Workers, Sessions, and Isolation

A `worker` can describe a small task or an entire development process for a specification. Its configuration follows [r42's static research worker, `static_research`](https://github.com/lonegunmanb/r42#example): it can choose a model provider (`model_provider`) and model (`model`), configure retries (`retry`), reasoning effort (`reasoning_effort`), available tools (`tools`), and MCP providers (`mcp_providers`).

A `worker` may configure a Work Session and a separate QC Session. Both are managed by the same Node Actor and run in separate containers on the same machine with the same project work volume mounted. The candidate is frozen during QC so that code cannot change while it is being reviewed.

A node may publish a successful result only after passing configured quality checks and deterministic gates. A report that says "passed" does not replace real command exit codes, test records, and code-version verification.

The `sandbox` block configures the image, runtime, mounts, and entrypoint. Container runtimes may be adapted for Docker, Podman, Kirk, and nerdctl; the current examples use Podman. The factory program and Agent runtime are mounted into the container, and the entrypoint reads the assigned task. Project workspace access follows each Session's readable and writable path configuration. Built-in file tools and shell commands are subject to the same restrictions.

Apart from explicitly shared project volumes and read-only runtime materials, the rest of the filesystem must be isolated and private. It is not necessary to pre-enumerate every temporary, cache, or user directory that third-party tools may use. Different nodes use separate project work copies and exchange changes through Git and Artifacts.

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

Single-machine and distributed modes expose a consistent management interface shared by the dashboard, CLI, and external systems. The HTML dashboard displays workflow lists and DAG status, node details, logs, outputs, checkpoints, and rerun operations. It centrally presents human decision cards containing context, material previews, discussion history, and final decisions.

Humans may request additional experiments from a decision card. When the Agent finishes, it updates the materials and waits again. Answers are saved reliably before the Operator advances. If a Run is manually paused, submitting an answer does not automatically release the pause. Agent-generated HTML prototypes and other materials must be displayed in isolation and must not obtain dashboard identity or submit decisions on behalf of a human.

`apply` always means submit a task. Management operations then use the CLI, API, or dashboard:

- **Single-machine mode:** State may be saved in a designated folder while preserving the same workflow and recovery semantics.
- **Distributed mode:** Uses Dapr Actors and Dapr state and messaging capabilities where possible.
- **Plan pause:** The current worker continues, but no new DAG node is started.
- **Immediate pause:** Stop the current execution and discard unsaved progress.
- **Manual rerun:** May target running or errored nodes; old execution must be isolated and affected downstream results handled.
- **Delete task:** Stop and isolate residual execution, clean up task-owned resources, and retain `source` branches and branches declared by `preserve`.

## Example: From Specification to Code

The following maps Anil Bapat's [specification-driven development workflow](https://www.linkedin.com/pulse/spec-driven-development-smarter-way-build-ai-anil-bapat-ern7c/) to four `worker` blocks. For the requirement "the user can disable email notifications," the workflow first confirms observable behavior, then decides how to implement it.

The HCL below is a design example; fields are not final. Specifications and task lists are transferred through Git commits. Design documents are not added to the repository and are transferred as Artifacts. Each of the first three stages waits for human review of the current document, and downstream nodes read only approved versions. `upstream` points at a code-producing block (`source` / `worker` / `merge`) or an explicit `{ source = source.<name>, ref = "<branch_or_tag>" }` and selects the baseline for a new work branch, while `import_artifact` imports a file at the upstream Artifact version. In this example, `import_artifact.design.path` is the file path **at the consumer**.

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

The repository includes a complete, compilable self-hosting workflow at [`examples/copilot-agy-self-host`](./examples/copilot-agy-self-host). It combines Copilot implementation, deterministic gatekeeper checks, independent read-only Antigravity QC, and a required human approval.

### `main.sofa.hcl`

```hcl
source "repo" {
  url       = var.repo_url
  branch    = var.base_branch
  token_ref = "GITHUB_TOKEN"
}

sandbox "go_dev" {
  runtime = "podman"
  image   = var.sandbox_image
}

sandbox "qc_audit" {
  runtime = "podman"
  image   = var.sandbox_image
}

harness "copilot" {
  env_refs = {
    GITHUB_TOKEN = "COPILOT_GITHUB_TOKEN"
  }
}

harness "antigravity" {
  env_refs = {
    GEMINI_API_KEY = "GEMINI_API_KEY"
  }
}

worker "implement_slice" {
  upstream       = source.repo
  sandbox        = sandbox.go_dev
  harness        = harness.copilot
  model          = var.work_model
  writable_paths = var.writable_paths
  human_approval = var.human_approval

  system_prompt = <<-EOT
    You are implementing a sofa engineering slice inside a sandboxed container.
    Follow AGENTS.md and .specify/memory/constitution.md strictly:
    - Author or update Spec Kit artifacts before modifying code, and follow Red -> Green -> Refactor TDD.
    - Reuse existing golden and internal package capabilities without duplicating logic.
    - Ensure gofmt -l . is empty, go vet ./... passes, and go test ./... -count=1 passes before completing work.
    - Write a concise change summary to ${artifact("summary").path}.
  EOT

  prompt = var.slice_prompt

  artifact "summary" {
    type        = "file"
    path        = "summary.md"
    description = "Implementation summary, modified files, and verification results."
    required    = true
    non_empty   = true
  }

  qc {
    sandbox        = sandbox.qc_audit
    harness        = harness.antigravity
    model_provider = null
    model          = var.qc_model
    max_qc_rounds  = 3

    gatekeeper "go_quality" {
      command                = ["sh", "-c", "unformatted=$(gofmt -l .); if [ -n \"$unformatted\" ]; then echo \"unformatted files:\"; echo \"$unformatted\"; exit 1; fi && go vet ./... && go test ./... -count=1"]
      working_dir            = "."
      timeout                = "10m"
      expect_exit_code       = 0
      require_clean_worktree = true
    }

    criteria = {
      spec_and_contracts = "Verify every implementation change matches AGENTS.md, the feature spec, and frozen contracts line by line."
      tdd_and_tests      = "Verify tests cover every new behavior and edge case without skipped assertions or mocked-away invariants."
      code_quality_scope = "Verify clean, minimal, idiomatic Go code with no duplicated logic, clean formatting, and accurate summary.md artifact."
    }
  }
}
```

### `variables.sofa.hcl`

```hcl
variable "repo_url" {
  type        = string
  description = "Git repository URL for sofa self-hosting."

  validation {
    condition     = length(trimspace(var.repo_url)) > 0
    error_message = "repo_url must not be empty."
  }
}

variable "base_branch" {
  type        = string
  description = "Base Git branch to branch the worker from."
  default     = "main"

  validation {
    condition     = length(trimspace(var.base_branch)) > 0
    error_message = "base_branch must not be empty."
  }
}

variable "sandbox_image" {
  type        = string
  description = "Container image used by both Go build/test and read-only QC audit containers."
  default     = "golang:1.27"

  validation {
    condition     = length(trimspace(var.sandbox_image)) > 0
    error_message = "sandbox_image must not be empty."
  }
}

variable "work_model" {
  type        = string
  description = "Model used by the Copilot implementation worker."
  default     = "claude-sonnet-4.5"

  validation {
    condition     = length(trimspace(var.work_model)) > 0
    error_message = "work_model must not be empty."
  }
}

variable "qc_model" {
  type        = string
  description = "Model used by the independent Antigravity read-only QC auditor."
  default     = "gemini-2.5-pro"

  validation {
    condition     = length(trimspace(var.qc_model)) > 0
    error_message = "qc_model must not be empty."
  }
}

variable "slice_prompt" {
  type        = string
  description = "Task prompt describing the slice or feature to implement."

  validation {
    condition     = length(trimspace(var.slice_prompt)) > 0
    error_message = "slice_prompt must not be empty."
  }
}

variable "writable_paths" {
  type        = list(string)
  description = "Workspace-relative glob patterns writable by the implementation worker."
  default     = ["internal/**", "cmd/**", "specs/**", "examples/**"]

  validation {
    condition     = length(var.writable_paths) > 0
    error_message = "writable_paths must contain at least one path pattern."
  }
}

variable "human_approval" {
  type        = string
  description = "Human approval gate policy after gatekeeper and QC pass (required or optional)."
  default     = "required"

  validation {
    condition     = contains(["required", "optional"], var.human_approval)
    error_message = "human_approval must be \"required\" or \"optional\"."
  }
}
```

### `outputs.sofa.hcl`

```hcl
output "work_branch" {
  description = "Managed Git branch containing the approved slice implementation."
  value       = worker.implement_slice.work_branch
}

output "commit_sha" {
  description = "Final Git commit SHA produced by worker.implement_slice."
  value       = worker.implement_slice.commit_sha
}
```

See [`examples/copilot-agy-self-host/README.md`](./examples/copilot-agy-self-host/README.md) for installation and run commands.

## Observability and Traceability

Data is organized by Run, node, Session, and execution epoch, with logs at defined levels for inputs, model responses, tool calls, command execution, test output, and state changes. Diaries, human decisions, and publication records are also first-class data.

The system should make every piece of software traceable to the requirements it implements, the nodes that produced it, the validation it passed, the human decisions made, and the checkpoints from which execution recovered.
