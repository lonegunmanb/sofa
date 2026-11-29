# Contract — Host QC `--depth=1` shallow-clone isolation

Package: `internal/worker/runner`
File: `internal/worker/runner/host_qc.go`
Trigger: `sandbox.runtime == "host"` for the **QC** phase.

## API

```go
// hostQCStateDirs names the Work-phase state directories replicated into the QC clone. They differ
// by runtime: a host Work phase keeps `.sofa/{artifacts,imports}` inside the workspace, a container
// Work phase keeps them under the runner exec root.
type hostQCStateDirs struct {
    ArtifactsDir string
    ImportsDir   string
}

// hostQCWorkspace is the isolated read-only QC view of a host workspace.
type hostQCWorkspace struct {
    Round          int
    WorkspaceDir   string // <execRoot>/qc-workspace-r<n>
    ImportsDir     string // <WorkspaceDir>/.sofa/imports
    ArtifactsDir   string // <WorkspaceDir>/.sofa/artifacts
    Snapshot       *hostWorkspaceSnapshot // pre-gatekeeper clone baseline
    SourceBaseline *hostQCSourceBaseline  // pre-clone identity of the published Work state
}

// hostQCSourceRoot is one watched Work directory; Label is "workspace", "artifacts" or "imports".
type hostQCSourceRoot struct {
    Label    string
    Dir      string
    Snapshot *hostWorkspaceSnapshot
}

// hostQCSourceBaseline is ordered (workspace, artifacts, imports) so offenders are deterministic.
type hostQCSourceBaseline struct {
    Roots []hostQCSourceRoot
}

func (r *WorkerRunner) prepareHostQCWorkspace(ctx context.Context, execRoot, workspaceDir string, state hostQCStateDirs, round int) (*hostQCWorkspace, error)

// verifyUnchanged re-snapshots the clone and fails with the frozen tamper error when the
// read-only baseline no longer matches.
func (w *hostQCWorkspace) verifyUnchanged() error

// verifySourceUnchanged re-snapshots the Work workspace and its artifact/import directories and
// fails when QC changed them. Needed because a tracked symlink checked out into the clone can
// resolve back into them; `git clone` cannot be made to drop such links without changing the tree.
func (w *hostQCWorkspace) verifySourceUnchanged() error

// verifyIsolation runs verifyUnchanged then verifySourceUnchanged. It is nil-receiver safe so the
// call sites do not need to branch on host mode.
func (w *hostQCWorkspace) verifyIsolation() error

func snapshotHostWorkspace(dir string) (*hostWorkspaceSnapshot, error)
func verifyHostWorkspaceUnchanged(before, after *hostWorkspaceSnapshot, round int) error

var ErrHostWorkspaceGitUnsupported = errors.New("worker runner: host sandbox requires a git adapter with host workspace support")
```

## Layout

```
<execRoot>/
  qc-workspace-r1/
    .git/shallow                     # MUST exist (asserted by the integration test)
    .git/info/exclude                # MUST contain "/.sofa/"
    allowed/feature.txt              # worktree at the shallow clone tip + synced dirty changes
    .sofa/artifacts/<rel>            # copied from the Work phase's real artifacts dir
    .sofa/imports/<rel>              # copied from the Work phase's real imports dir
```

The main `workspaceDir` is never handed to QC.

## Ordered preparation

1. `hostGit, err := hostWorkspaceGitFor(r.deps.GitAdapter)`; otherwise `ErrHostWorkspaceGitUnsupported`.
2. `dest := filepath.Join(execRoot, fmt.Sprintf("qc-workspace-r%d", round))`; `os.RemoveAll(dest)`.
3. `hostGit.CloneShallowSnapshot(ctx, workspaceDir, dest)`.
4. `hostGit.SyncWorktreeChanges(ctx, workspaceDir, dest)`.
5. Copy `state.ArtifactsDir` → `<dest>/.sofa/artifacts` and `state.ImportsDir` →
   `<dest>/.sofa/imports`. A missing **source** is an error
   (`worker runner: qc state source directory %q does not exist`) — it is never silently
   converted into an empty destination. Sources are rejected if they are symlinks
   (`state path %q is not a directory`).
6. `hostGit.EnsureSofaExclude(ctx, dest)`.
7. `Snapshot = snapshotHostWorkspace(dest)` — the read-only baseline, taken **before** any
   gatekeeper runs.

Step 0 (new): `SourceBaseline = captureHostQCSourceBaseline(workspaceDir, state)` runs **before**
step 2. It snapshots the Work workspace plus the artifact/import source directories (identical
directories are snapshotted once, keeping the `workspace` label) so the state that will be
published has a pre-QC identity too.

`state` is supplied by the caller from the phase layout, so it is correct in both directions of a
mixed workflow: host Work → host QC uses `<workspace>/.sofa/*`, container Work → host QC uses
`<execRoot>/*`.

## Round execution

`WorkerRunner.runWorkAttempt` for a host QC phase:

1. Step 2b: `hostQC, err := r.prepareHostQCWorkspace(ctx, execRoot, workspaceDir, hostQCStateDirs{ArtifactsDir: artifactsDir, ImportsDir: importsDir}, round)`.
2. Step 2c: `r.sandboxEngine().RunGatekeepers(ctx, sandboxruntime.GatekeeperRunSpec{Sandbox: qcSandbox, HostWorkspaceDir: hostQC.WorkspaceDir, BundleDir: req.BundleDir, ImportsDir: hostQC.ImportsDir, ArtifactsDir: hostQC.ArtifactsDir, HostOS: qcPlatform.OS, ...}, qc.Gatekeepers)`.
3. Step 2c2: `hostQC.verifyIsolation()` runs **immediately after `RunGatekeepers` returns** and
   before `gkErr`/`gkFail` is interpreted. Therefore every gatekeeper exit — `error`, plain
   `failure`, `rework`, and the exhausted-gatekeeper `fallback` branch that publishes — observes the
   frozen tamper error instead of its own outcome. No fallback artifact is published and no extra
   Work turn runs.
4. Step 2c3: gatekeeper-free host QC rounds call `hostQC.verifyIsolation()` before the LLM session,
   so a clone or Work state that already diverged never reaches QC.
5. Step 2d: `runQCRound` keeps using the pre-gatekeeper `p.HostQC.Snapshot` (it never re-snapshots,
   which would launder gatekeeper mutations) and, when the QC turn returned no error, verifies with
   `p.HostQC.verifyIsolation()`. Each LLM QC round launches with
   `WorkingDirectory = hostQC.WorkspaceDir`, `ArtifactsDir = hostQC.ArtifactsDir`,
   `ImportsDir = hostQC.ImportsDir`; the 041 runtime-contract prompt is built with
   `WorkingDir = hostQC.WorkspaceDir` (container mode keeps `p.WorkspaceDir`).
6. After the LLM turn: the `verifyIsolation` above (clone baseline + Work state baseline).
7. The clone is torn down with `execRoot`; nothing from it is published.

Gatekeeper-only QC (no LLM criteria) still runs step 2c2, so a mutating gatekeeper is caught even
when no LLM QC session exists.

## Snapshot semantics

* `filepath.WalkDir` the worktree; skip **only** the root `.git` entry (`rel == "."` → `key == ".git" && entry.IsDir()`).
  A nested `.git` directory (e.g. `.sofa/artifacts/pkg/.git`) is snapshotted like any other directory.
* Regular file: `hostEntryFile`, `SHA256(content)`, `Mode().Perm()`.
* Directory: `hostEntryDir`, `Mode().Perm()` — created/deleted directories and directory `chmod`
  are therefore visible.
* Symlink: `hostEntrySymlink`, `Target` = raw link target string, `SHA256` = `SHA256(target)`.
  Links are never dereferenced and an existing tracked link is not an error. A link whose *target
  text* is unchanged therefore passes clone verification — which is exactly why the Work-state
  baseline exists: writing through such a link changes the real workspace, and
  `verifySourceUnchanged` reports it.
* Anything else (fifo, socket, device): `hostEntryOther` + `Mode()`.
* Map keys are POSIX `/` relative paths; comparison is deterministic (sorted, first offender wins).

## Frozen error strings

| Situation | Error |
|-----------|-------|
| adapter lacks host helpers | `worker runner: host sandbox requires a git adapter with host workspace support` |
| missing state source | `worker runner: prepare host qc workspace round %d: qc state source directory %q does not exist` |
| state source not a directory | `worker runner: prepare host qc workspace round %d: state path %q is not a directory` |
| symlinked state source | `worker runner: prepare host qc workspace round %d: state path %q must not be a symlink` |
| tamper detected in the clone | `worker runner: qc workspace tampered during read-only QC round %d: %s` |
| tamper detected in the published Work state | `worker runner: qc mutated the work workspace during read-only QC round %d: %s: %s` (`%s` = `workspace` / `artifacts` / `imports`, then the relative path) |
| clone failure | wrapped `CloneShallowSnapshot` error (already prefixed `git shallow clone:`) |

## Invariants

1. QC **never** receives `workspaceDir`; only `hostQC.WorkspaceDir` is passed to gatekeepers, the
   launcher, and the 041 prompt.
2. `.git/shallow` must exist in `qc-workspace-r<n>`; asserted in-process by `TestWorkerRunnerHostQCUsesShallowCloneWorkspace`,
   by the scripted plugin (`SOFA_SCRIPTED_HOST_MODE=1`), and end-to-end by the `shallow_clone`
   gatekeeper in the CLI E2E.
3. The main workspace and the artifact/import directories must be byte-identical across the QC
   turn; this is verified by the state baseline, not assumed. A tracked escaping symlink is legal
   and QC may still *read* through it, but any write it enables fails the round with the state-tamper
   error before checkpointing or publication.
4. Both baselines are pre-QC (clone baseline before gatekeepers, state baseline before the clone);
   gatekeeper mutations are tampering, not a new baseline, on every gatekeeper exit.
5. Names: `<execRoot>/qc-workspace-r<n>` where `<n>` is the 1-based QC round index.
