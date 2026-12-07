# Contract: `sofa-spec-gen` CLI and the `[SPEC001]`–`[SPEC007]` rule surface

## Invocation

```
sofa-spec-gen --spec <file|dir> [--check] [--go-out <dir>] [--tla-out <prefix>] [--compose]
```

| Flag | Status | Behaviour |
| :--- | :--- | :--- |
| `--spec` | required | Path to a Go actor spec file or its directory. |
| `--check` | supported | Parse, lower and enforce `[SPEC001]`–`[SPEC007]`; write nothing. |
| `--go-out` | reserved (`125`) | Fail closed: prints `not implemented yet (slice 125)`, exits `2`. |
| `--tla-out` | reserved (`126`) | Fail closed: exits `2`. |
| `--compose` | reserved (`129`) | Fail closed: exits `2`. |

## Exit codes (frozen)

| Code | Meaning |
| :--- | :--- |
| `0` | Spec loaded, lowered and finding-free. One summary line on stdout: `<Actor>: <abs-path> OK (<n> action(s), <n> ctrl field(s), <n> Domain method(s), <n> Effects method(s))`. |
| `1` | Load/parse error, or at least one `[SPEC00X]` finding. Every `Issue.String()` line goes to stderr, followed by `sofa-spec-gen: <n> violation(s) in <spec>`. |
| `2` | Usage error: flag parse failure, missing `--spec`, or a reserved backend flag. |

`run(args []string, stdout, stderr io.Writer) int` is the whole CLI, so the contract is unit-testable
without `os/exec` and without touching the process environment.

## Issue rendering (frozen)

```
%s:%d:%d: [SPEC00X] <message>
```

`Issue.String()` and `Issue.Error()` both render this exact shape. Findings are deduplicated and
sorted by (file, line, column, code).

## Rule surface

| Code | Rule | Trigger |
| :--- | :--- | :--- |
| `SPEC001` | Restricted AST + single-level bounded `range` | `for` (three-clause/infinite), `go`, `defer`, func literal, channel send, `select`, `goto`/`break`/`continue`; `range` not directly over `ctrl.<container>`, nested `range`, or an `Effects` call in a `range` body. |
| `SPEC002` | Guard placement | `s.Require` not top-level, or preceded by a state mutation / `Domain` call / `Effects` call; `s.BranchRequire` not the first statement of a `switch` case. |
| `SPEC003` | `Eval[TOut]` exhaustiveness | A `case` missing an enum constant, or a `default:` clause, in a switch over `actorspec.Eval[TOut](...)`. |
| `SPEC004` | Effects cut point | State work (ctrl read/write, `Domain` call, second `Effects` call, reminder scheduling) after the first `Effects` cut point without `s.SingleFlight()` as the literal first statement. |
| `SPEC005` | Stale `ctrl` snapshot | A local assigned from `ctrl.<Field>` before the cut point and referenced after it, unless the RHS was wrapped in `actorspec.PinID(...)`. |
| `SPEC006` | Self-callback inside `SingleFlight` | An `Effects` method whose `//tla:rpc target=<Actor>.<Method>` names the owning actor, called from a `SingleFlight` action. Message is frozen verbatim. |
| `SPEC007` | Model bound in a guard | A `//tla:bound` name, or any `MaxEpoch`/`MaxNonce`/`MaxDrainEpoch`/`MaxQueue`-prefixed ident, referenced in `s.Require` / `s.BranchRequire` / `if`. Message is frozen verbatim. |

## Directive grammar (frozen)

```
//sofa:actor name=<Actor> type=<GoType> package=<pkg> domain_type=<GoType>
//sofa:rpc method=<Exported> req=<GoType> resp=<GoType> [coalesced_resp=<Helper>] [retry_reminder=<RemName>]
//tla:model_set <Name> = {a, b, c}
//tla:bound <Name> = <PositiveInt>
//tla:rpc target=<ActorName>.<Method>            (on an Effects interface method)
```

Each comment in a stacked group is scanned independently, so multiple directives on consecutive
lines are all honoured. `//sofa:rpc method=` is mandatory on every `On*` / `Query_*` action, and the
`On` prefix is never stripped to derive it.
