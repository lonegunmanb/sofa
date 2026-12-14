# Implementation Plan: `container_nesting` Sidecar Proxy / Env Configuration (Issue #81)

**Feature Directory**: `specs/fix-issue81-sidecar-proxy/`

## Approach

1. **Spec model & validation** — Extend `nib/sandbox/spec/schema_pure.go`:
   - `ContainerNestingSpec` gains `Env map[string]string` (`json:"env,omitempty"`) and
     `EnvRefs map[string]string` (`json:"env_refs,omitempty"`).
   - Reuse the `^[A-Za-z_][A-Za-z0-9_]*$` env-var grammar used by `nib/harness/spec` for both map
     keys and `env_refs` values.
   - Reject empty/whitespace-only literal values, NUL/CR/LF in literal values, empty/whitespace
     refs, and keys present in both maps. Deep-clone maps in `cloneContainerNestingSpec`.
2. **HCL decode** — Add `Env` / `EnvRefs cty.Value` to `ContainerNestingBlock` in
   `internal/sandbox/spec/schema_block.go`; decode strictly as string maps (null/unknown/non-map
   and non-string entries rejected), leaving omitted maps nil. Keep `SandboxBlock.Value()` at six
   attributes.
3. **Plan serialization** — In `internal/planner/export.go`, define a shared
   `containerNestingPlanType` including `env` and `env_refs` as `cty.Map(cty.String)`; emit empty
   maps via `stringMapVal` and typed null for absent nesting. In
   `internal/actor/run/run_actor.go`, decode both maps with `readCtyStringMapAttr` so legacy plans
   without the attributes remain readable.
4. **Credential extraction** — In `internal/actor/config/plan_refs.go`:
   - Add a `sandbox` case to `extractResourceNodeRefs` that reads
     `container_nesting.env_refs` values (never keys).
   - Resolve worker `sandbox` references in `collectWorkerPrimaryResourceRefs` so worker and
     dynamic/serialized worker nodes inherit sandbox refs (including fallback dependencies).
   - Resolve merge `sandbox` references in both `collectNodeRefs` and
     `collectReferencedBlockRefs`.
5. **Runtime propagation** — Add sidecar-only `NestingEnv map[string]string` to
   `SessionMountLayout`, `NodeContainerSpec`, and `GatekeeperRunSpec`; copy it in
   `NodeContainerLayout` and `podmanGatekeeperLayout`. In `sidecar.go`, merge
   `Sandbox.ContainerNesting.Env` with `layout.NestingEnv` (resolved wins), sort keys, and append
   `-e KEY=VALUE` in both Sidecar arg builders, retaining `--http-proxy=false` on outer Podman.
   Primary container arg builders remain untouched.
6. **Runner & daemon wiring** — Add `resolveContainerNestingEnv` in `internal/worker/runner` to
   materialize `env_refs` through the dispatch-scoped `LookupEnv`, failing without echoing values.
   Populate `NodeContainerSpec.NestingEnv` in `startRunNodeContainer`, `GatekeeperRunSpec.NestingEnv`
   in node gatekeepers, and forward `LookupEnv` through `SofaMergeExecutor` /
   `MergeCandidateRequest` into merge gatekeeper specs. Deep-clone nesting maps in
   `internal/legacy/node/sofahooks/config_summary.go`.
7. **Docs & tests** — Update `docs/hcl-contract.md` and add focused Tier 1 tests listed in
   `tasks.md`.

## Data Model

```hcl
container_nesting {
  env = {
    HTTP_PROXY = "http://proxy.internal:8080"
  }
  env_refs = {
    HTTPS_PROXY = "HOST_HTTPS_PROXY"
  }
}
```

- `env`: non-secret literal values serialized into the plan and passed to the Sidecar.
- `env_refs`: destination env var name → managed secret/env name. Only the pair is stored in the
  plan; the resolved value exists only in the dispatch request and Sidecar argv.

## Constitution Check

- **I. Spec-First**: This spec, plan, and `tasks.md` precede implementation.
- **II. TDD**: Failing tests are added before production changes; refactor after green.
- **III. Minimal/Domain Boundaries**: `nib/**` stays free of `internal/**` imports; runtime accepts
  explicit data only.
- **IV. Security / Secrets**: No resolved secret value enters plans, validation errors, or logs;
  dispatch redaction covers `SecretKeys`/`ResolvedEnv`; `--http-proxy=false` stays intact.
- **V. Compatibility**: Omitted maps preserve prior plans and arg vectors; legacy plan decode
  tolerates missing attributes.
- **VI. Quality Gates**: New functions stay under `funlen <= 80` / `gocognit <= 30`, no `//nolint`.

## Risks

- Exact `cty` shape assertions in planner tests must be updated for the two new map attributes.
- Runner paths that do not pass `LookupEnv` must fail closed for `env_refs` rather than falling
  back to host environment values in merge tasks.
