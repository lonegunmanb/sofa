# Feature Specification: Plan-time Kata Windows host-mount entry check (Issue #42)

**Feature Directory**: `specs/fix-issue42-kata-windows-mount-check/`

**Issue**: GitHub Issue #42 — `bug(planner,sandbox): validate katacontainer host mounts (-v) at Plan time on Windows to prevent virtiofs readdir truncation`

## Problem

A `katacontainer` sandbox runs its `-v` bind mounts through Kata's `virtiofsd`, which is backed
on Windows/WSL2 by a `9p`/`drvfs` host share. WSL2's `9p` server truncates directory listings at
roughly 533 entries, and `virtiofsd` does not surface that truncation as an error. The guest
therefore sees an incomplete directory: a Go module cache mounted from a Windows host path (the
`go_mod_cache_dir` mount pattern) silently loses packages, and builds fail with confusing
"package not found" errors that only appear inside the Kata VM.

Today `sofa plan` accepts such a workflow and the failure is only observable during apply/work.
The Plan phase already has every evaluated `sandbox` block (runtime, `mount` sources/targets), so
the overflow can be rejected up front.

## Scope

In scope:

- `internal/sandbox/spec` — a pure, injectable host-directory inspector that walks each configured
  `sandbox` `mount` source on Windows for `katacontainer` and reports the first directory whose
  direct entry count reaches the safe limit.
- `internal/planner` — invoke the inspector during `RunPlan` for every planned `sandbox` block,
  with an injectable host OS and directory reader so Tier 1 tests are deterministic on Linux and
  Windows.
- Tier 1 unit tests in `internal/sandbox/spec` and `internal/planner`.

Out of scope:

- No changes to mount rendering, Kata container creation, the isolated-kernel sidecar, or runtime
  adapters: this is a fail-fast Plan-time guard only.
- No checks for `docker`, `podman`, `nerdctl`, `kirk`, or `host`, which do not cross a Kata
  `virtiofsd`/9p boundary.
- No checks for relative, remote, or not-yet-materialized mount sources that cannot be inspected;
  those are skipped and keep their current apply-time behavior.
- No changes to the HCL schema or suspended Stage 7 Track A (`082`–`093`).

## Requirements

- **FR-1** For a sandbox with `runtime = "katacontainer"` planned on Windows, inspect every
  evaluated `mount` (`-v`) source. Walk the source directory and each subdirectory and count its
  direct entries.
- **FR-2** Fail when any inspected directory has `>= 500` direct entries
  (`KataWindowsHostMountEntryLimit`), guarding against the observed ~533-entry WSL2 9p → Kata
  `virtiofsd` `readdir` truncation.
- **FR-3** The diagnostic names the sandbox runtime, the mount source and target, the offending
  directory, its entry count, and the limit; it explains the `readdir` truncation risk and
  recommends omitting the Windows host mount (for example `go_mod_cache_dir`) on `katacontainer`
  or pointing the mount at a WSL2-native ext4 path.
- **FR-4** `sofa plan` fails at Plan time (the error propagates from `RunPlan`) and names the
  offending sandbox block address. Every planned `sandbox` block is checked, including a sandbox
  that is only bound as a worker's QC sandbox.
- **FR-5** Host OS and directory reading are injectable: Plan-time detection uses the process
  `runtime.GOOS` and `os.ReadDir` by default, while Tier 1 tests inject both so they behave
  identically on Linux and Windows.
- **FR-6** Non-Windows hosts, non-`katacontainer` runtimes, sandboxes without mounts, unreadable
  or missing mount sources, and directory symlinks are unaffected (no error).
- **FR-7** Duplicate mount sources are inspected once; only the first offending directory is
  reported.

## Success Criteria

- Tier 1 tests prove an under-limit Windows `katacontainer` mount plans successfully, an
  over-limit mount (at the root or a subdirectory) fails with the actionable diagnostic, and
  non-Windows hosts / non-`katacontainer` runtimes remain unaffected.
- `go run ./scripts/check-go-quality.go` passes.
- `go test ./... -count=1` passes.
