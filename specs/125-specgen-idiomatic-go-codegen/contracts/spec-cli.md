# Contract: `sofa-spec-gen --go-out` (CLI surface, slice 125)

**Binary**: `cmd/sofa-spec-gen`
**Testable entry point**: `run(args []string, stdout, stderr io.Writer) int`

## Flags

| Flag | Meaning |
| :-- | :-- |
| `--spec <path>` | required; a spec file or a directory containing exactly one `//sofa:actor` file |
| `--check` | validate only, write nothing |
| `--go-out <dir>` | write the two generated Go files into `<dir>` (created if absent) |
| `--tla-out <prefix>` | reserved for slice `126`; still fails closed on presence |
| `--compose` | reserved for slice `129`; still fails closed on presence |

## Exit codes

| Code | Condition |
| :-- | :-- |
| `0` | validation clean (and, with `--go-out`, both files written) |
| `1` | load/parse failure or any `[SPEC00X]` finding; findings print as `file:line:col: [SPEC00X] message` to stderr |
| `2` | usage error: missing `--spec`, empty `--go-out`, or a reserved flag supplied |

## stdout / stderr

* `--go-out <dir>` prints `wrote <path>` per generated file, in sorted filename order
  (`domain_iface.gen.go` then `<snake>_actor.gen.go`).
* The one-line summary is always printed on success:
  `<Name>: <file> OK (<n> action(s), <n> ctrl field(s), <n> Domain method(s), <n> Effects method(s))`.
* `--check --go-out <dir>` writes **nothing** (validation wins) and prints the same summary.
* Without `--go-out` the summary is preceded by
  `sofa-spec-gen: no output backend requested; <spec> passed validation only` on stderr.
* `--go-out=` (explicitly empty) is a usage error:
  `sofa-spec-gen: --go-out requires a non-empty directory` — a bare `--go-out` must never write into
  the current working directory. Like `--tla-out`/`--compose`, the value is validated on
  *presence/value*, independently of output dispatch: `--check --go-out=` is still exit `2`, because
  `--check` suppresses writing but never excuses a malformed flag. Only a supplied **non-empty**
  directory combined with `--check` is accepted and left untouched.

## Guarantees

* Files are written with mode `0644`, after `os.MkdirAll(dir, 0o755)`.
* Nothing is written unless validation returned zero findings, even when `--go-out <dir>` is
  supplied alongside a finding (exit `1`, directory provably empty).
* `--go-out` generation is only reported as success when the emitted Go compiles; the CLI regression
  compiles the generated package with a hand-written support file, so a silently ill-typed error path
  (for example `return nil, err` for a value response) cannot pass.
* The two file names are fixed by `specgen.GoIfaceFileName` and `goActorFileName`, so a migration can
  `git diff` exactly two paths.
