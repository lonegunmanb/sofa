# Tasks — Slice 179: Sandbox declaration, Harness installer and Plan archive extraction

TDD order: the new brand-aware archive/plugin-discovery behavior gets failing tests first; pure
package moves carry their existing tests with them so no behavior can silently change.

## Phase 1 — Red: brand-aware archive and plugin discovery

- [ ] T001 Add `TestArchiveBrandDrivesMetadataAndNaming` to `nib/plan/plan_test.go`, pinning that an
      `r42` brand writes the unchanged `sofa_dsl` JSON key with value `r42`, bundles `.r42.hcl`,
      skips `.r42plan` and `.r42vars`, and round-trips through `LoadArchive` with the same brand.
- [ ] T002 Add `TestArchiveBrandRejectsForeignProductArchive` to `nib/plan/plan_test.go`, proving a
      sofa archive cannot be loaded with an `r42` brand and vice versa.
- [ ] T003 Add `TestArchiveDefaultBrandKeepsSofaNaming` to `nib/plan/plan_test.go`, proving a
      zero-value `ArchiveSource.Brand` still emits `sofa_dsl: "sofa"`, `.sofaplan` skip,
      `.sofavars` exclusion and byte-identical deterministic output.
- [ ] T004 Add `TestPrepareLocalPluginBrandDrivesDiscovery` to
      `nib/harness/installer/installer_test.go`, proving an `r42` brand finds
      `<workdir>/.r42/plugins/r42-harness-<name>`, honors `R42_PLUGIN_DIR`, ignores
      `SOFA_PLUGIN_DIR` and mounts at `/.r42/harness/`.
- [ ] T005 Add `TestPrepareLocalPluginDefaultBrandKeepsSofaDiscovery` to
      `nib/harness/installer/installer_test.go`, proving zero-value brand keeps
      `.sofa/plugins`, `SOFA_PLUGIN_DIR`, `sofa-harness-<name>` and `/.sofa/harness/`.

## Phase 2 — Green: `nib/sandbox/spec`

- [ ] T006 Move `internal/sandbox/spec/{demand,kata_host_mounts,mount_budget,schema}.go` into
      `nib/sandbox/spec/` with only import-path rewrites.
- [ ] T007 Rewrite `internal/third_party/wontonsched` -> `nib/sched` in implementation and tests.
- [ ] T008 Move the five `internal/sandbox/spec` test files into `nib/sandbox/spec/`, rewriting the
      external self-import to `nib/sandbox/spec`.
- [ ] T009 Verify `go test ./nib/sandbox/spec/... -count=1` passes (runtimes, device specs, mount
      budgets, Kata Windows host mount limits).

## Phase 3 — Green: `nib/harness/spec` and `nib/harness`

- [ ] T010 Move `internal/harness/spec/{json_codec,schema}.go` and `schema_test.go` into
      `nib/harness/spec/` with no symbol changes.
- [ ] T011 Move `internal/harness/{lock.go,lock_test.go}` into `nib/harness/`, rewriting
      `internal/config` -> `nib/config`, `internal/harness/spec` -> `nib/harness/spec` and
      `internal/module` -> `nib/module` plus the external test import.
- [ ] T012 Verify `go test ./nib/harness/spec/... ./nib/harness/... -count=1` passes (harness block
      validation, lock schema, signature/attestation verification, token resolution).

## Phase 4 — Green: `nib/harness/installer`

- [ ] T013 Move `internal/harness/installer/{installer.go,installer_test.go,
      installer_hardening_internal_test.go,defaults_test.go}` into `nib/harness/installer/`,
      rewriting the `internal/harness` and `internal/harness/spec` imports.
- [ ] T014 Add `ResolveOptions.Brand brand.Config` and derive the local plugin bases, `<APP>_PLUGIN_DIR`
      lookup, cache root, `<app>-harness-<name>` binary name and `<ContainerRootDir>/harness/`
      container path through `brand.Config.WithDefaults()`.
- [ ] T015 Verify `go test ./nib/harness/installer/... -count=1` passes, including the new brand
      tests and the moved archive-bomb/chmod/cache-integrity tests.

## Phase 5 — Green: `nib/plan`

- [ ] T016 Move `internal/plan/{archive,codec,display,model,permissions_unix,permissions_windows,skills}.go`
      into `nib/plan/`, rewriting `internal/harness` -> `nib/harness`,
      `internal/harness/spec` -> `nib/harness/spec`, `internal/module` -> `nib/module` and
      `internal/spec` -> `nib/spec`.
- [ ] T017 Add `ArchiveSource.Brand brand.Config` and `LoadArchiveOptions.Brand brand.Config`;
      derive the manifest DSL value, `.hcl` config suffix, plan/vars skip suffixes and skipped state
      directory name without changing JSON keys, entry names, `bundle_sha256` normalization or
      integrity checks.
- [ ] T018 Move `internal/plan/plan_test.go` into `nib/plan/`, rewriting `internal/harness`,
      `internal/module`, `internal/plan` and `internal/spec` imports to the nib equivalents.
- [ ] T019 Verify `go test ./nib/plan/... -count=1` passes (codec round-trip, display redaction,
      skill normalization, archive determinism, ZIP-slip/symlink/tamper defenses).

## Phase 6 — Alias facades in `internal/`

- [ ] T020 Replace `internal/sandbox/spec` with `spec_alias.go` covering every exported type,
      constant and function.
- [ ] T021 Replace `internal/harness/spec` with `spec_alias.go` covering every exported type,
      constant and function.
- [ ] T022 Replace `internal/harness` with `harness_alias.go` covering `LockFileName`,
      `LockFormatVersion`, lock/asset/entry types, fetcher/verifier interfaces, error vars and
      exported functions.
- [ ] T023 Replace `internal/harness/installer` with `installer_alias.go` covering the limit
      constants, `Platform`, `PreparedPlugin`, `ResolveOptions`, `Installer` and exported functions.
- [ ] T024 Replace `internal/plan` with `plan_alias.go` covering the format version, resource-limit
      constants, all archive/model types and every exported function.
- [ ] T025 Confirm every alias uses `type X = nibpkg.X` and never `type X nibpkg.X`.
- [ ] T026 Verify `go test ./internal/sandbox/spec/... ./internal/harness/... ./internal/plan/...
      -count=1` passes through the facades.

## Phase 7 — Verify and document

- [ ] T027 `gofmt -w` the moved packages and facades; no formatting drift.
- [ ] T028 `go build ./...` succeeds with no call-site edits outside the moved packages.
- [ ] T029 `go vet ./...` succeeds.
- [ ] T030 `go run ./cmd/nibboundary ./nib/...` exits 0 with no `[NIB001]` finding.
- [ ] T031 `go run ./scripts/check-go-quality.go` passes end to end.
- [ ] T032 Confirm the forbidden areas are untouched: no diff under `web/**`,
      `internal/daprhost/**`, `internal/actor/**`, `internal/actorrt/**`, `internal/actorspec/**`,
      `internal/specgen/**`, `internal/artifact/**`, `internal/checkpoint/**` or
      `internal/sandbox/runtime/**`.
- [ ] T033 Write the slice summary with verification evidence to `/.sofa/artifacts/summary.md`.
