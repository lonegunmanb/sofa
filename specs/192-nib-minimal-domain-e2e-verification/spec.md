# Feature Specification — Slice 192: `nib` minimal domain end-to-end verification

## Summary

Prove that the Stage 12 substrate is a complete, domain-agnostic Go framework by building
`nib/examples/minimal_domain`: a small, non-Git research workflow that imports only the standard
library, third-party modules and `github.com/lonegunmanb/sofa/nib/...`. The example registers a
custom `brand.Config`, a custom `golden` HCL block, a custom `executor.NodeExecutor`, a worker
daemon, an in-process `daprhost`/actor-runtime seam, the generated `ProcessRegistryActor`,
`RunActor`, `NodeActor` and the generic `nib/server` REST shell. An automated E2E test drives one
`.miniplan` archive through full slot dispatch, `ask human`, a human decision answer, a diary
interjection, cooperative pause/resume, blob checkpointing, artifact publication and a terminal
`SUCCEEDED` run.

## Goals

- `nib/examples/minimal_domain` is a self-contained downstream-consumer blueprint for `r42`.
- The package (including every `_test.go`) imports zero `github.com/lonegunmanb/sofa/internal/...`,
  `.../cmd/...` or `.../tools/...` packages; `nibboundary ./nib/...` stays clean.
- The workflow uses blob snapshots, not a real Git repository: a no-op host Git boundary satisfies
  the substrate's anchor/promotion seams while the domain executor persists checkpoints only into
  `nib/blob`.
- One E2E test observes all of the following, using only in-memory/local collaborators:
  - a `.miniplan` upload through `POST /api/v1/runs`;
  - a `ProcessRegistryActor` slot claim and dispatch to the custom `NodeExecutor`;
  - a `WAITING_HUMAN` decision card raised by the node and answered through
    `POST /api/v1/decisions/{id}/respond`;
  - a human diary interjection posted through the server board-message route;
  - cooperative pause (`grace_seconds`) and resume through the server;
  - an epoch-3 checkpoint, a `nib/artifact` file publication and terminal `SUCCEEDED`;
  - the published artifact body fetched back through the server artifact route;
  - the evaluated plan output present on the run snapshot.
- `nib/README.md` documents the layer map, the SPI seams and the `r42` `go get` integration path.
- `AGENTS.md` registers Stage 12 in its Sources of Truth index.

## Non-Goals

- No production `sofa` behaviour change: CLI, REST/WS JSON, `.sofaplan`, MCP, Web UI and TLA+
  contracts are untouched.
- No modification of `web/**`.
- No modification of `MergeActor` business semantics.
- No real Git repository, Dapr sidecar, container runtime, harness plugin or network access.
- No new substrate capability beyond what slices 175–191 already expose. The example only proves
  the assembled API is usable from a third-party-shaped package.

## User Stories

### US1 — A downstream domain can embed the substrate without `sofa/internal`

As an `r42`-style consumer I can copy/read `nib/examples/minimal_domain`, import only `nib/...`
packages and run a complete DAG workflow with my own HCL block and node executor.

Acceptance:
- `go list -deps ./nib/examples/minimal_domain` contains no `sofa/internal`, `sofa/cmd` or
  `sofa/tools` package.
- The package compiles with a custom `brand.Config` (`mini-research`, `MINI_VAR_`, `.miniplan`),
  custom `golden` block `research "brief" "daily"` and a custom `executor.NodeExecutor`.

### US2 — Human collaboration works end to end

As an operator I can answer the node's `ask human` card and post a board message while the node is
running, then pause and resume the run; the workflow resumes at a fresh epoch and still completes.

Acceptance:
- The card is discovered through `ListDecisions`/run state, not by reaching into actor internals.
- The decision answer and board message are submitted through the `nib/server` REST routes.
- Pause is cooperative: the executor observes `ExecutionEnv.PauseRequested` and returns
  `StatusPaused`; the run reaches `PAUSED`.
- Resume runs a third epoch that completes the workflow.

### US3 — Artifacts and outputs are observable

As an operator I can inspect the terminal run, its published artifact and its evaluated output.

Acceptance:
- `NodeOutcome.Artifacts` carries a `nib/artifact` `PublishedArtifact` produced by
  `artifact.Service.Publish`.
- The artifact body is readable through `GET /api/v1/runs/{run_id}/artifacts/{artifact_id}/content`.
- The run snapshot exposes the plan output and the node reports `SUCCEEDED`.

### US4 — The substrate is documented for adoption

As a maintainer I can read `nib/README.md` to understand the layers, the required SPI
implementations and the `go get github.com/lonegunmanb/sofa` integration steps for `r42`.

## Requirements

- FR-001: `nib/examples/minimal_domain` defines a `brand.Config` with `AppName: "mini-research"`,
  `EnvVarPrefix: "MINI_VAR_"` and `PlanExtension: ".miniplan"`.
- FR-002: it registers a custom `golden` block with two labels and an address
  `research.brief.daily`, and converts the decoded block into a `nib/plan` `NodeSpec`.
- FR-003: it assembles `nib/daprhost` (state-manager seam), `nib/actor/registry` (types + generated
  registry), `nib/actor/run`, `nib/actor/node`, `nib/worker/daemon`, `nib/artifact`, `nib/blob` and
  `nib/server`.
- FR-004: the domain executor implements `executor.NodeExecutor` and returns, per epoch,
  `StatusWaitingHuman` → `StatusPaused` → `StatusSucceeded`.
- FR-005: the final epoch writes a `nib/checkpoint` record through `NodeControlPlane`, publishes an
  artifact blob, and returns a valid 40-hex commit token for the substrate's promotion seam.
- FR-006: the E2E test uses an in-memory `actorrt` state manager and a local `blob.LocalStore`; no
  Dapr sidecar, Git executable, container runtime or network is started.
- FR-007: a boundary test greps every `.go` file in the example directory for the
  `github.com/lonegunmanb/sofa/internal/`, `.../cmd/` and `.../tools/` prefixes and requires zero
  matches.
- FR-008: `nib/README.md` documents the layer map, SPI seams and `r42` adoption path.
- FR-009: `AGENTS.md` lists Stage 12 (`docs/stage12/`) in Sources of Truth.

## Success Criteria

- `go test ./nib/examples/minimal_domain/... -v -count=1` passes.
- `go run ./cmd/nibboundary ./nib/...` reports zero warnings.
- `go run ./scripts/check-go-quality.go` exits 0 across the repository.
- `/.sofa/artifacts/summary.md` records the implementation and verification evidence.
