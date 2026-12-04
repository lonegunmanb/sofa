# AGENTS.md — sofa Workspace Rules

This repository implements **sofa (SOftware FActory)** (`github.com/lonegunmanb/sofa`). All human and AI contributors MUST follow `.specify/memory/constitution.md` and the operational rules below.

## 1. Sources of Truth

1. **Engineering Governance**: `.specify/memory/constitution.md` (binding principles and quality gates).
2. **System Vision & Domain Concepts**: `README.md` (design overview).
3. **Frozen Skeleton Contracts**: `docs/hcl-contract.md` (HCL blocks, orthogonal `sandbox`/`harness`/`model_provider` singleton defaults, `gatekeeper`, `merge`), `docs/architecture-contract.md` (Dapr Actor topology, `daprd` standalone/distributed parity, `hashicorp/go-plugin` gRPC Harness boundary & Session tool gates, `tflint`-style plugin installation, Epoch checkpoint branches, REST + WebSocket API), and `docs/harness-plugin-contract.md` (`proto/sofa/harness/v1/harness.proto` 7-RPC schema, `RunTurn` bidirectional stream, `r42`-parity hooks/quota/watchdog/retry split, and 1:1 `copilot` / `antigravity` SDK mapping).
4. **Pre-Designed Slice Blueprints**:
   - **Stage 1 (Completed)**: `docs/stage1/README.md`, `docs/stage1/001-*.md` through `009-*.md`, and `004b-harness-and-sandbox-bridge.md`.
   - **Stage 2 (Completed)**: `docs/stage2/README.md` and `docs/stage2/010-*.md` through `020-*.md`.
   - **Stage 3 & Post-Stage-3 Refinements (Completed)**: `docs/stage3/README.md`, `docs/stage3/021-*.md` through `032-*.md`, and `specs/033-*` through `specs/037-*`.
   - **Stage 4 (Completed)**: `docs/stage4/README.md` and `docs/stage4/038-*.md` through `041-*.md`.
   - **Stage 5 (Detailed Blueprints)**: `docs/stage5/README.md` and `docs/stage5/042-*.md` through `055-*.md` (`042`–`047` completed; `048`–`055` `action`, `after`, `trap`, `serialized_worker` & self-host PR pipeline; MUST be read and followed verbatim before running `/speckit-specify` or `/speckit-plan` on any Stage 5 slice).
   - **Stage 6 (Detailed Blueprints)**: `docs/stage6/README.md`, `docs/stage6/run-ui-dag-and-vars-design.md`, `docs/stage6/decision-command-center-design.md`, and `docs/stage6/056-*.md` through `081b-*.md` (removing `qc.sandbox` & `merge.target_branch` (`056`/`056b`) & shared epoch container `exec`, **P0 top-priority `060b`–`060e` `jjc`-style node board bidirectional conversation (`sofa_post_message` + unreplied-message hard gate), monotonic `TimelineSeq` cross-machine interleaved checkpoint/chat replay, smart `WAITING_HUMAN`/`FAILED` message wake-up, cross-epoch seamless log streaming, immediate `NodeInspectorDrawer` board chat & `DecisionCardItem` `Other (Custom answer)` option**, MPL-2.0 `wontonsched` multi-dimensional & GPU scheduler, `--allow-host-sandbox`, zero-CGo hardware/NVIDIA/MIG/Apple GPU probing, CDI startup gate, drain reservation, workers observability, streaming/persisted log secret redaction, zero-credential S3 presigned URL isolation, `.sofaplan` `.sofavars` exclusion & tiered `Input Variables` (`PlanSHA256` archive cache) / `fork` API, `sofa/base` anti-GC branch anchors & `sofa diverge` self-contained node branching with Terraform-style HCL overrides / `self.*` evaluation (`075b`–`075d`), control-plane DAG topology export + single-read Actor state cache + `ListDecisions` active pruning + WS `?topics=` filter & static caching (`076a`–`076b`), infinite pan/zoom DAG canvas with `?node=` deep-linking, windowed `LogTable`, `O(1)` incremental log streaming, `shallowRef`/microtask batching & lazy-loaded dual-tab variables/outputs drawer (`076`–`079`), lazy-loaded CodeMirror 6 `codemirror-lang-hcl` `NodeDivergeModal` with CSS-variable `dark/light` theme support (`079b`), and Decision Command Center `080a`–`081b` with controlled `category`/`tags`/required `context`, `BlobStore`-offloaded ticketed `ArtifactPreviewCSP` widget sandbox, `ParentDynamicAddr`-aware `P0/P1/P2` blast-radius triage, single-focus cockpit & true `O(1)` `/decisions/{id}?run=&node=` share deep-linking; MUST be read and followed verbatim before running `/speckit-specify` or `/speckit-plan` on any Stage 6 slice).
   - **Stage 7 (Detailed Blueprints)**: `docs/stage7/README.md`, `docs/stage7/im-gateway-architecture-and-security-design.md`, and `docs/stage7/082-*.md` through `093-*.md` (7-platform zero-trust outbound IM gateway covering Feishu/Lark, Slack, Telegram, DingTalk, Discord, WeCom & MS Teams, `IMRegistryActor` 5-minute single-use SHA-256 bind tokens & immutable principal/surface bindings, `Gatekeeper` stranger silence & group person-level verification, `IMLeaseActor` + `IMConnectionManager` single-active failover, `IMNotificationCoordinator` 4s debounced dashboard & `068`-redacted alerts, compact `<=32B` action handles, `/api/v1/im/*` + Teams OIDC JWKS webhook, `sofa im` CLI, and `SettingsView.vue` IM management panel; MUST be read and followed verbatim before running `/speckit-specify` or `/speckit-plan` on any Stage 7 slice. **MANDATORY HUMAN GATE**: concrete IM card/message UI layouts and interaction copy are NOT yet finalized — when execution reaches any IM card/message UI slice (`086`–`091`, or modifying card presentation models in `082`/`084`), the agent MUST STOP before `/speckit-specify` or coding and explicitly remind the user to run a `/grill-me` session to finalize the IM card message UI first).
5. **Active Feature Contracts**: `specs/<###-feature>/` (`spec.md`, `plan.md`, `data-model.md`, `contracts/`, `tasks.md`).

## 2. Pre-Task Investigation & Anti-Monolith Sizing (NON-NEGOTIABLE)

- **Investigate Before Deciding**: Never propose or freeze a feature slice or task on guesswork. Always inspect the actual source code and behavior of upstream libraries (`golden`, `hashicorp/go-plugin`, `dapr/go-sdk`), reference implementations (`r42`), and the existing repository *before* scoping a spec or writing a plan, so existing library capabilities are leveraged directly instead of re-invented.
- **Reject Oversized Tasks**: Refuse monolithic specs, plans, or tasks that bundle multiple subsystems, multiple unrelated HCL block families, or broad cross-cutting features into a single unit. If a requested or drafted scope is too big, stop, push back with concrete evidence from your investigation, and split it into minimal, single-purpose, independently testable slices before invoking `/speckit-specify` or writing code.

## 3. Spec-Driven Development (GitHub Spec Kit)

- **No Spec, No Code**: Never write or modify production Go or Vue code without an active feature specification and plan under `specs/<###-feature>/`.
- **Workspace Skills**: Use the installed Spec Kit skills in `.agents/skills/speckit-*`:
  - `speckit-constitution` — view/amend `.specify/memory/constitution.md`
  - `speckit-specify` / `speckit-clarify` — author and de-risk `spec.md`
  - `speckit-plan` — produce `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`
  - `speckit-tasks` / `speckit-analyze` — generate TDD-ordered `tasks.md` and verify cross-artifact alignment
  - `speckit-implement` — execute `tasks.md`
- **Per-Slice Commit & Push Gate (NON-NEGOTIABLE)**: Every time a feature slice is completed and passes `gofmt`, `go vet ./...`, and `go test ./... -count=1` (plus any applicable Tier 2 / frontend tests), the agent MUST stage all slice artifacts (`specs/<###-feature>/`, source/test files, `go.mod`/`go.sum`), create an atomic `git commit`, and `git push` to the remote repository (`git status` MUST be clean) **before** starting the next slice. Never stack multiple uncommitted slices in the working tree.
- **Tooling Paths (Windows)**:
  - Specify CLI: `C:\Users\hezijie\.local\bin\specify.exe` (or `specify` if on `PATH`)
  - Helper scripts: `.specify/scripts/powershell/*.ps1`

## 4. Mandatory TDD & Testing Tiers

- **Tests Are NEVER Optional**: Override any generic template note stating tests are optional. Every story in `tasks.md` MUST list failing test tasks **before** implementation tasks.
- **Red → Green → Refactor**:
  1. Write the test first from `spec.md` / `contracts/`.
  2. Run the test and confirm it **fails** for the expected reason.
  3. Implement the minimal code to pass.
  4. Refactor while keeping tests green.
- **Two-Tier Test Strategy**:
  - **Tier 1 — Pure Core Unit Tests (`go test ./...`)**: Fast, deterministic, zero external processes/network/containers. Covers HCL decoding, DAG topological resolution & `dynamic_worker` expansion, fallback cycles, Actor state machines, epoch fencing, diary message injection, and checkpoint SHA alignment logic.
  - **Tier 2 — Real-Dependency Integration Tests (`//go:build integration`)**: Exercises thin adapter boundaries against real local Git bare/working repositories, Podman (or configured container runtime), filesystem mounts, and Dapr sidecar/Actor runtime. Do not mock CLI stdout/stderr for Git or container runtimes when testing adapters.

## 5. Tech Stack & Codebase Conventions

- **Backend**: Go (`go.mod` module `github.com/lonegunmanb/sofa`), `hashicorp/hcl/v2`, `github.com/lonegunmanb/golden` (HCL → DAG planning & execution engine), `github.com/hashicorp/go-plugin` (gRPC multi-language Agent Harness plugin boundary inside containers with zero built-in harness special cases—all harnesses such as `sofa-harness-copilot` and Python `sofa-harness-agy` run strictly as external plugins installed via local plugin directories or `tflint`-style GitHub Release `source` + `version` + checksums/attestations, and are incubated in isolated sub-modules under `plugins/sofa-harness-<name>/` until `harness.proto` stabilizes for standalone repo split), and `dapr/go-sdk`.
  - **NEVER Re-Implement `golden` Capabilities (NON-NEGOTIABLE — Requires Explicit User Approval)**: Any capability already provided by `golden` MUST be used directly and MUST NEVER be re-implemented, duplicated, or manually intercepted/disabled without explicit prior approval from the user. This includes:
    - HCL block registration, `gohcl` struct decoding, and unknown attribute/block rejection (`golden.RegisterBlock`, `golden.Decode`);
    - Native `variable` (precedence, `SOFA_VAR_*`, `.sofavars`, type conversion, `validation`) and `locals` evaluation;
    - Native meta-attributes (`for_each`, `depends_on` via `golden.MetaAttributeNames`) and meta-nested-blocks (`precondition`, `dynamic` via `golden.MetaNestedBlockNames`) — NEVER write custom checks to forbid or re-implement `for_each`, `depends_on`, `precondition`, or `dynamic` on blocks (when implementing `CustomDecode` for `cty.UnknownVal` fields, always delegate meta filtering to `golden.MetaAttributeNames` / `golden.MetaNestedBlockNames`);
    - DAG vertex/edge construction, cycle detection, and topological plan/apply traversal (`AsHclBlocks`, `InitConfig`, `BaseBlock`, `PlanBlock`, `ApplyBlock`, `RunPlan`, `RunApply`).
  - Keep pure domain packages under `internal/` free of direct `os/exec`, container CLI, or Dapr transport coupling; inject explicit interfaces defined at the consumer boundary.
  - All HCL block and attribute names in workflow configs MUST use `lower_snake_case` (`*.sofa.hcl`).
- **Frontend**: Vue 3 + TypeScript + Vite (under `web/` once the dashboard feature spec is initiated), tested with Vitest + Vue Test Utils under the same Red-Green-Refactor discipline.
  - Untrusted Agent-generated HTML previews MUST be strictly sandboxed (e.g., isolated origin / sandboxed `iframe` without `allow-same-origin` or credential access) so they can never impersonate the dashboard or submit human decisions.
- **Runtime Safety Invariants**:
  - Never rely on LLM prompts to enforce filesystem permissions, branch protection, or QC pass/fail gates.
  - Always register `work_branch` ownership before creating branches from a pinned commit SHA.
  - Enforce execution epoch checks on every checkpoint write and node result publication.
