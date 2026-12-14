# Feature Specification: `container_nesting` Sidecar Proxy / Env Configuration (Issue #81)

**Feature Directory**: `specs/fix-issue81-sidecar-proxy/`

**Issue**: GitHub Issue #81 — `feat(sandbox): support proxy / env_refs configuration on container_nesting sidecar`

## Problem

When a `sandbox` declares `container_nesting { ... }`, nested image pulls (`podman pull` /
`docker pull`) run inside the nesting Sidecar container. The Sidecar only receives fixed
`HOME`/`TMPDIR` environment variables and the outer Podman invocation intentionally passes
`--http-proxy=false` to prevent Podman from rewriting host proxy variables to an unreachable
`http://_gateway:<port>` address. In proxied environments the Sidecar therefore cannot pull images
from Docker Hub or private registries unless explicit proxy/environment configuration is forwarded
to it.

## Scope

In scope:

- `nib/sandbox/spec/schema_pure.go` — add `Env` and `EnvRefs` maps to `ContainerNestingSpec` with
  validation and deep-copy isolation.
- `internal/sandbox/spec/schema_block.go` — decode `env` and `env_refs` inside
  `container_nesting { ... }` while keeping `sandbox.<name>.Value()` unchanged at six attributes.
- `internal/planner/export.go` — serialize `env` and `env_refs` in the planned sandbox config.
- `internal/actor/config/plan_refs.go` — surface `container_nesting.env_refs` through
  `ExtractPlanEnvRefs` / `ExtractNodeEnvRefs` for workers (including dynamic/serialized workers)
  and merges, without exposing destination env keys.
- `internal/actor/run/run_actor.go` — decode the new plan attributes tolerantly for legacy plans.
- `nib/sandbox/runtime/{spec.go,sidecar.go,podman.go}` — forward literal and resolved env to the
  Sidecar container on both UDS and isolated-kernel paths; never forward nesting env to the primary
  Work/QC/Gatekeeper container.
- `internal/worker/runner/**` and `internal/legacy/worker/daemon/**` — materialize resolved
  `env_refs` values via the dispatch-scoped lookup and pass them through node/merge gatekeeper
  specs; preserve existing log/report redaction.
- `docs/hcl-contract.md` — document the new attributes, validation, and runtime forwarding.

Out of scope:

- No HCL changes outside `sandbox.container_nesting`.
- No change to `--http-proxy=false` on the outer Podman invocation.
- No changes to unrelated sandbox, harness, Action, or UI surfaces.

## Requirements

- **FR-1** `sandbox { container_nesting { env = { ... } } }` accepts a map of literal environment
  variables forwarded only to the nesting Sidecar as `-e KEY=VALUE`.
- **FR-2** `sandbox { container_nesting { env_refs = { KEY = "HOST_SECRET" } } }` accepts a map of
  destination env var name to managed secret/env name, matching `harness.env_refs` conventions.
- **FR-3** Validation rejects invalid or empty env var names, empty/whitespace-only env values,
  control characters in env values, invalid/empty secret ref names, and a key declared in both
  `env` and `env_refs`. Omitted maps preserve exact prior behavior.
- **FR-4** The plan stores only literal `env` values and `env_refs` destination/ref names; resolved
  secret values never enter a `.sofaplan` or log message.
- **FR-5** `ExtractPlanEnvRefs` and `ExtractNodeEnvRefs` return managed secret names from a
  `sandbox.container_nesting.env_refs` map for workers (including dynamic/serialized workers) and
  merges. Destination env keys and unresolved secret values are never returned.
- **FR-6** Dispatch-scoped secret resolution feeds `ResolvedEnv` / `SecretKeys` so existing
  redaction scrubs nesting secret values from logs and reports.
- **FR-7** `BuildSidecarRunArgs` (UDS) and `BuildIsolatedSidecarRunArgs` forward literal and
  resolved nesting env entries deterministically as `-e KEY=VALUE` while the outer Podman UDS path
  keeps `--http-proxy=false`.
- **FR-8** Primary Work/QC/Gatekeeper containers never receive `container_nesting.env` or
  `container_nesting.env_refs` values.
- **FR-9** Legacy plans without `env`/`env_refs` decode cleanly to nil/empty maps.

## Acceptance

- Tier 1 tests cover HCL schema validation, clone isolation, plan round-trip and absent-nesting
  type stability, legacy plan decode, `ExtractPlanEnvRefs` / `ExtractNodeEnvRefs` for worker and
  merge nodes, config actor secret resolution, Sidecar arg generation (UDS + isolated), primary
  container exclusion, and runner materialization/propagation.
- `go run ./cmd/hookspurity ./nib/... ./internal/...` passes.
- `go run ./scripts/check-go-quality.go` passes.
