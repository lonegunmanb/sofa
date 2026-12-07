# Contract: `internal/tlcrunner`

## Exported API

```go
const (
	JarRelPath      = "tools/tla/tla2tools.jar"
	JarMountPath    = "/opt/tla/tla2tools.jar"
	GeneratedRelDir = "verification/tla/generated"
	LockRelPath     = GeneratedRelDir + "/proofs.lock.json"
	DefaultImage    = "eclipse-temurin:21-jre-alpine"
	MetaDirMountPath = "/tmp/tlc-meta"
	SkipMessage     = "SKIP (proofs.lock.json fingerprint matched)"
)

func FindRepoRoot() (string, error)
func FindRepoRootFrom(dir string) (string, error)
func DetectRuntime(look func(string) (string, error)) (ContainerRuntime, error)
func FileSHA256(path string) (string, error)
func ComputeModelArtifactSHA256(tla, cfg []byte) string
func ParseLock(raw []byte) (*Lock, error)
func LoadLock(path string) (*Lock, error)
func SaveLock(path string, lock *Lock) error
func SelectAffectedModels(models []ModelArtifact, opts SelectOptions) []Decision
func AffectedModelNames(models []ModelArtifact, changed []string) []string
func CheckModelDrift(models []ModelArtifact, lock *Lock, lockPath string) error
func CheckNoStaleRecords(models []ModelArtifact, lock *Lock, lockPath string) error
func CheckDrift(models []ModelArtifact, lock *Lock, lockPath string) error
func CheckDiskDrift(root string, models []ModelArtifact, lock *Lock, lockPath string) error
func UpdateLock(models []ModelArtifact, results map[string]Result, jarSHA string) *Lock
```

### `ContainerRuntime` / `CommandRunner` seams

```go
type ContainerRuntime struct{ Name, Path string }

type CommandRunner interface {
	Run(ctx context.Context, dir, name string, args ...string) (stdout, stderr []byte, exitCode int, err error)
	LookPath(file string) (string, error)
}
```

`OSRunner` is the only production implementation; tests inject a recorder. A nil `ctx` is treated as
`context.Background()` — a library caller must never panic.

### `Runner.Verify` container command

```
<podman|docker> run --rm \
  -v <root>/tools/tla/tla2tools.jar:/opt/tla/tla2tools.jar:ro \
  -v <modelDir>:<modelDir>:ro \
  -v <hostScratch>:/tmp/tlc-meta \
  -w <modelDir> \
  eclipse-temurin:21-jre-alpine \
  java -XX:+UseParallelGC -cp /opt/tla/tla2tools.jar tlc2.TLC \
    -metadir /tmp/tlc-meta \
    -config <modelDir>/<Module>.cfg -deadlock <modelDir>/<Module>.tla
```

The jar and model mounts are read-only, the jar path is fixed (never host-relative), and `-w` points
at the model directory so TLC's scratch output never pollutes the repo. `podman` wins over `docker`
when both exist.

`-metadir` is mandatory, not cosmetic: TLC 1.7.1 derives its metadata directory from the *spec's
parent path* (`<modelDir>/states`) and creates it eagerly during startup, so a read-only model mount
fails before any state is explored. `Verify` therefore creates one `os.MkdirTemp("", "sofa-tlc-meta-")`
per run, mounts it read-write at `MetaDirMountPath`, passes that path to `-metadir`, and removes it
afterwards. Anything that runs the module directly (a developer, a scratch experiment) has to supply
its own writable `-metadir` for the same reason.

A non-zero TLC exit code is **data, not an error**: `Verify` returns `Result{ExitCode: n}` with
`err == nil`, and `SmartRunner.Execute` turns it into a gate failure. An error is reserved for "the
container could not run at all" (missing runtime, missing jar, non-zero from the runtime itself).

## Incremental engine

`SelectAffectedModels` reason precedence (highest first):

1. `forced by --force`
2. `proofs.lock.json is missing`
3. `pinned tla2tools.jar fingerprint changed`
4. `model is not recorded in proofs.lock.json`
5. `regenerated artifact fingerprint drifted`
6. `touched actor in the interaction graph`
7. `SKIP (proofs.lock.json fingerprint matched)`

**Contagion rule.** Only `kind: "single"` models seed the changed-actor set. A `kind: "compose"`
model inherits contagion when any of its actors is in that set, but it never spreads contagion
itself, so changing `A` verifies `A` + `ABCluster` and leaves `B` skipped.

**Generated-Go awareness.** `ModelArtifact` carries `GoFiles`, the repo-relative `*.gen.go`
artifacts the model owns. `AffectedModelNames` matches a changed path against the source specs, the
`.tla`/`.cfg` artifacts *and* `GoFiles`, so a hand-edited or regenerated `*.gen.go` selects exactly
the model that owns it (blueprint §3.5). `GoFiles` are matching keys only: the TLA+ text stays the
canonical fingerprint, otherwise the ledger would have to hash files the model does not consist of.

**Drift gates.**

- `CheckModelDrift(models, lock, path)` — the models handed to *this* invocation compared against
  their ledger records. Records for models the invocation did not pass are ignored; a shared ledger
  therefore survives a partial run.
- `CheckNoStaleRecords(models, lock, path)` — the whole-set sweep: any ledger record that no longer
  corresponds to a generated model is `no longer generated`. This must be passed the *complete*
  model set, which is why the CLI resolves every `--spec` in one invocation.
- `CheckDrift(models, lock, path)` — `CheckModelDrift` followed by `CheckNoStaleRecords`, for callers
  that hold the full set.
- `CheckDiskDrift(root, models, lock, path)` — the artifacts **currently on disk** vs the regenerated
  fingerprint, evaluated *before* the CLI overwrites them. Failure text:
  `model <Name>: the on-disk artifacts are hand-edited (<disk> != regenerated <want>)`.

## Failure modes

| Situation | Behaviour |
| :--- | :--- |
| no `go.mod` above the working directory | `FindRepoRoot` error |
| no `podman`/`docker` | `DetectRuntime` error: `neither podman nor docker is available on PATH` |
| jar missing | caller error naming `scripts/fetch-tla2tools` |
| TLC reports a violation | `Result.ExitCode != 0`, `SmartRunner` returns a gate error with the TLC diagnostic |
| TLC reports success with 0 distinct states | the `//go:build formal` positive test fails — an empty exploration proves nothing |
| ledger cannot be parsed | `ParseLock`/`LoadLock` error; never silently start from an empty ledger |
