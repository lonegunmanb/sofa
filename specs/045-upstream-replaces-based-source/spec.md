# Feature Specification: Unified `UpstreamRef` Contract and `worker` / `merge` `upstream` Attribute (`045-upstream-replaces-based-source`)

**Feature Branch**: `045-upstream-replaces-based-source`
**Stage**: Stage 5 (`dynamic_worker` workers-as-list roadmap) — slice 045
**Depends on**: `044-container-nesting-trusted-repo-and-runner` (merged)
**Blueprint**: `docs/stage5/045-upstream-replaces-based-source.md`
**Inputs**: `docs/hcl-contract.md`, `docs/architecture-contract.md`, `.specify/memory/constitution.md` (v1.5.1)

## 1. Purpose

Today a `worker`/`merge` block derives its repository and base commit from `based_source`, an untyped attribute whose
value is either a branch-name string or a `source.<name>` block reference that schema validation then re-interprets as
`source.<name>.branch`. That split contract makes the HCL ambiguous (`based_source = source.repo` silently means the
source's default branch) and prevents a node from pinning an explicit commit or tag.

This slice replaces `based_source` with one typed **`UpstreamRef`** contract:

- a code-producing block reference (`source.<name>`, `worker.<name>`, `merge.<name>`), or
- an explicit fallback object `{ source = source.<name>, ref = "<branch_or_tag>" }`, or
- an Apply-time deferred expression over `module.<name>.<output>` / `local.<name>` only.

The legacy attribute is **removed**, never aliased: `based_source` must fail with
`unsupported argument "based_source" in worker block` / `... in merge block`.

Out of scope (owned by later slices, untouched):

- `merge.sources` becoming a list of block references — `046` (`sources` stays `list(string)` of branch names);
- `dynamic_worker.workers = list(object)` — `047` (the `dynamic "worker"` nested block stays);
- two-label addressing, `action`, `after` — `048`;
- `trap` — `051`; `serialized_worker` — `054`; `human_approval` removal — `053`;
- every internal RPC/daemon DTO field named `BasedSource` (documented as carrying `ResolvedUpstream.Ref`).

## 2. Operator Stories

### US1 — One upstream contract for `worker` and `merge`

As a workflow author, I write `upstream = source.repo`, `upstream = worker.plan`, `upstream = merge.integrate`, or
`upstream = { source = source.repo, ref = "release/1.0" }` on both `worker` and `merge` blocks and get identical
acceptance rules, identical diagnostics, and the same resolved `{url, ref, commit_sha, source}` provenance.

### US2 — Deterministic commit-SHA pinning from a producing upstream

As an operator, when my `worker.impl` says `upstream = worker.plan`, the base commit of `impl` is exactly
`worker.plan.commit_sha` (never a reverse lookup of `work_branch` in the node table), and `merge.integrate` pins the
`impl` commit the same way. The chain `source → worker → worker → merge` therefore transmits SHA-for-SHA.

### US3 — Explicit branch/tag fallback

As an operator, when the upstream is an explicit `{ source = source.repo, ref = "v1.2.0" }` and the source block does
not carry a pinned `commit_sha`, the run resolves `ref` against that source's repository (branches and tags both work,
annotated tags peel to the target commit) using that source block's credentials.

### US4 — No silent compatibility alias

As a reviewer, I can rely on `based_source` being rejected loudly. There is no deprecated alias, no warning path, and
no “read both keys” fallback anywhere in the plan, the `.sofaplan` format, or Apply-time evaluation.

### US5 — Credential resolution follows the upstream's `source`

As a security operator, credential attribution for an upstream follows the `source` block named by Form A's producing
worker `source_url` provenance or Form B's inner `source` reference; an Apply-time unknown upstream still falls back to
the candidate sources of the node's module, exactly once.

## 3. Acceptance Scenarios (Given/When/Then)

Each scenario maps 1:1 to the test names in `tasks.md`.

### S1 — `internal/spec` contract

1. **Given** a `source` block value `{address, kind="source", url, branch, commit_sha}`, **when** `ParseUpstreamValue`
   runs, **then** `URL`, `Ref`, `CommitSHA`, `SourceAddr` are extracted exactly.
2. **Given** a `worker` block value `{work_branch, commit_sha, artifact, url}` without `kind`, **when** parsed,
   **then** it is accepted as a worker-producing upstream.
3. **Given** a single `dynamic_worker.x.workers["k"]` element value, **when** parsed, **then** it is accepted.
4. **Given** a `merge` value `{kind="merge", work_branch, commit_sha, url}`, **when** parsed, **then** it is accepted.
5. **Given** `{ source = source.repo, ref = "release/1.0" }` or a tag-looking `ref = "v1.2.0"`, **when** parsed,
   **then** `URL`/`SourceAddr` come from the source and `Ref` is the literal ref with an empty `CommitSHA`.
6. **Given** a bare string (`"main"` or the legacy `source.repo.branch`), `null`, a number, a bool, or a list,
   **when** parsed, **then** the error says an upstream reference (not a branch name) is required and hints
   `upstream = source.<name>` rather than `upstream = source.<name>.branch`.
7. **Given** `sandbox`, `harness`, `model_provider`, `preserve`, or `tool` objects, **when** parsed, **then** the error
   says the value is not a code-producing block.
8. **Given** the whole `dynamic_worker` block object, **when** parsed, **then** the error points at
   `dynamic_worker.<name>.workers["<key>"]`.
9. **Given** Form B with a missing key, an extra key, a non-`source` `source`, or an invalid `ref`
   (empty/blank/`..`/leading `-`/trailing `.lock`/`@{`), **when** parsed, **then** the error names the offender.
10. **Given** `upstream = module.front.out` with an unknown output, **when** `ParseUpstreamExpr` runs, **then**
    `deferred=true` and the expression text is preserved.

### S2 — worker schema

11. **Given** a worker with `based_source`, **when** decoded, **then** the error contains
    `unsupported argument "based_source" in worker block`.
12. **Given** a worker without `upstream`, **when** decoded, **then** the error contains `upstream is required`.
13. **Given** `upstream = "main"`, **when** decoded, **then** decoding fails with the branch-name hint.
14. **Given** `upstream = source.repo` with two source blocks, **when** planned, **then** `SourceURL` is the referenced
    repository (not an ambiguity error).
15. **Given** `upstream = worker.plan`, **when** planned, **then** `SourceURL`/`UpstreamRef` propagate.
16. **Given** `upstream = { source = source.repo, ref = "release/1.0" }`, **when** decoded, **then** it is accepted.
17. **Given** an unknown module output upstream, **when** planned, **then** the worker is deferred and the generated
    deferred expression contains `upstream =`.
18. **Given** a planned worker value, **when** inspected, **then** it exposes `url`.
19. **Given** a JSON round-trip, **when** encoded/decoded, **then** `Upstream`, `UpstreamExpr`, `UpstreamURL`,
    `UpstreamRef`, `UpstreamSHA` survive.

### S3 — merge schema

20. **Given** a merge with `based_source`, **then** `unsupported argument "based_source" in merge block`.
21. **Given** a merge without `upstream`, **then** `upstream is required`.
22. **Given** a worker/merge upstream, **then** `SourceURL` resolves.
23. **Given** `{source, ref}`, **then** it is accepted.
24. **Given** two source blocks and an upstream that identifies none, **then** the ambiguity error mentions `upstream`.
25. **Given** the emitted merge value, **then** its object key set includes `url`.

### S4 — planner, `.sofaplan`, display, dynamic_worker

26. **Given** a planned worker/merge, **then** the plan JSON contains `upstream*` keys and no `based_source`.
27. **Given** a `WriteFile`/`LoadPlan` round-trip, **then** upstream fields survive.
28. **Given** the display view, **then** `upstream_expr` is stripped for worker and merge.
29. **Given** a `dynamic_worker`, **then** the item type includes `url` and instances expose it.
30. **Given** `upstream = module.x.out`, **then** the module's source URL is resolved for plan-time provenance.

### S5 — Apply-time evaluation and RunActor pinning

31. **Given** `source.repo → worker.plan → worker.impl → merge.integrate` written entirely with `upstream`, **when**
    the run dispatches, **then** each hop transmits the predecessor `commit_sha` and no `ResolveBranchSHA` call occurs
    for hops carrying a SHA.
32. **Given** `{ source = source.repo, ref = "v1.0.0" }`, **then** `ResolveBranchSHA` is called with that source's URL,
    the ref, and that source's credentials, and `BaseSHA` equals the returned SHA.
33. **Given** Form C `upstream = module.front.out`, **then** Apply evaluates then pins it.
34. **Given** the credential scan, **then** Form A resolves via `source_url` and Form B via the inner `source`.
35. **Given** a legacy `.sofaplan` carrying `based_source`, **then** it is never read and produces no fallback.

### S6 — Repository migration

36. **Given** the full gate suite, **then** every fixture, doc, and example uses `upstream`; the only remaining
    `based_source` identifiers are the four documented RPC/daemon DTO fields.

## 4. Frozen Error-Message Contract

Tests assert these exact substrings; changing them is a contract change.

| Situation | Frozen substring |
|---|---|
| Legacy attribute (worker) | `unsupported argument "based_source" in worker block` |
| Legacy attribute (merge) | `unsupported argument "based_source" in merge block` |
| Missing upstream | `upstream is required` |
| Bare string upstream | `upstream must be a block reference (source, worker, or merge), not a branch name string` and `write upstream = source.<name> instead of upstream = source.<name>.branch` |
| Form B wrong key set | `upstream fallback must contain exactly the keys "source" and "ref"` |
| Form B extra key | `unexpected key %q in upstream fallback` |
| Form B missing key | `missing required key %q in upstream fallback` |
| Form B non-source | `upstream fallback source must reference a source block` |
| Bad `ref` | `upstream ref: <ValidateBranchName error>` |
| Whole `dynamic_worker` block | `dynamic_worker %q is a collection; reference a single instance such as dynamic_worker.%s.workers["<key>"]` |
| Non-producing block | `upstream must reference a code-producing block (source, worker, or merge); got kind %q` |
| Deferred root restriction | `upstream value is unknown during plan; only module.<name>.<output> or local.<name> expressions may defer upstream resolution` |
| Plan-time source ambiguity (worker) | `worker %q upstream does not identify a source repository and %d source blocks exist; reference upstream = source.<name> or upstream = worker.<name>` |
| Plan-time source ambiguity (merge) | `merge %q upstream does not identify a source repository and %d source blocks exist; reference upstream = source.<name> or upstream = worker.<name>` |
| Apply-time missing upstream | `%s upstream is required` |

## 5. Functional Requirements

- **FR-001** `worker` and `merge` MUST accept `upstream` and MUST reject `based_source`.
- **FR-002** A single shared parser (`internal/spec.ParseUpstreamValue` / `ParseUpstreamExpr`) MUST serve plan and
  Apply; no duplicated Form A/B logic.
- **FR-003** `source` upstreams MUST require a known non-empty `url` and `branch`; `commit_sha` MAY be unknown/empty at
  plan and is authoritative when known.
- **FR-004** `worker`/`merge` producing upstreams MUST expose `work_branch`, `commit_sha`, and `url`; a missing `kind`
  is legal when both `work_branch` and `commit_sha` attributes exist.
- **FR-005** Form B MUST accept exactly `{source, ref}`; `ref` MUST pass `ValidateBranchName` and MAY name a remote tag.
- **FR-006** Apply-time `ResolvedUpstream.CommitSHA` MUST be used directly as `BaseSHA`; only an empty SHA may fall
  back to branch/tag resolution through the Git adapter.
- **FR-007** `.sofaplan` MUST persist `upstream`, `upstream_expr`, `upstream_url`, `upstream_ref`,
  `upstream_commit_sha`, `source_url` and MUST NOT persist `based_source`.
- **FR-008** Display views MUST strip `upstream_expr` (an internal expression field) for worker and merge.
- **FR-009** The credential scan MUST gate on `upstream`, keeping the `source_url` attribution path.
- **FR-010** `git ls-remote` ref resolution MUST support branches and tags; annotated tags MUST peel to the target
  commit SHA.
- **FR-011** No `golden` capability may be re-implemented: meta attributes/nested blocks are still filtered through
  `golden.MetaAttributeNames` / `golden.MetaNestedBlockNames`.

## 6. Key Entities

- **UpstreamSpec** — raw object value + HCL expression text + best-effort plan-time URL.
- **ResolvedUpstream** — `URL`, `Ref`, `CommitSHA`, `SourceAddr`.
- **workerspec.Config / mergespec.Config** — replaced `BasedSource` fields with `Upstream` + resolved fields.
- **MaterializedMerge** — carries `Upstream ResolvedUpstream`; the outbound RPC string stays `BasedSource` and carries
  `Upstream.Ref`.

## 7. Success Criteria

1. `go test ./... -count=1`, `go vet ./...`, `go build ./...`, and `gofmt -l .` are clean.
2. `based_source` appears in no active code, fixture, doc, or example beyond the four documented DTO fields; frozen
   historical stage docs/specs are unchanged (recorded as a deviation in `summary.md`).
3. The end-to-end chain test proves SHA-for-SHA pinning with zero branch lookups.
