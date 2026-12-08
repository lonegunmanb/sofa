# Quickstart: Slice 124

## Run the focused suite

```bash
gofmt -w ./internal/specgen ./cmd/sofa-spec-gen
go vet ./internal/specgen/... ./cmd/sofa-spec-gen/...
go test -v ./internal/specgen/... ./cmd/sofa-spec-gen/... -count=1
```

Then the repo gates:

```bash
go test ./... -count=1
go run ./scripts/check-go-quality.go
```

## Check a spec from the CLI

```bash
go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/valid/spec.go --check
# MergeActor: /abs/.../internal/specgen/testdata/valid/spec.go OK (4 action(s), 3 ctrl field(s), 1 Domain method(s), 1 Effects method(s))
# exit 0

go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/invalid_for/spec.go --check
# /abs/.../invalid_for/spec.go:25:2: [SPEC001] `defer` statements are forbidden in a spec action
# /abs/.../invalid_for/spec.go:26:2: [SPEC001] `for` statements are forbidden in a spec action; use a single-level `for ... range` over a ctrl container
# /abs/.../invalid_for/spec.go:29:2: [SPEC001] `go` statements are forbidden in a spec action
# sofa-spec-gen: 3 violation(s) in internal/specgen/testdata/invalid_for/spec.go
# exit 1
```

Reserved backends fail closed:

```bash
go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/valid/spec.go --go-out /tmp/gen
# sofa-spec-gen: --go-out is not implemented yet (slice 125)   (exit 2)
```

## Use the frontend from Go

```go
ir, issues, err := specgen.Check("internal/specgen/testdata/valid/spec.go")
if err != nil {
    return err // unloadable / unparsable spec
}
for _, issue := range issues {
    fmt.Println(issue.String()) // file:line:col: [SPEC00X] message
}

switchStage := ir.Actions[0].Stages[2]
fmt.Println(switchStage.Expr.GoString()) // renders the guard back to Go source
```

## Add a new invalid fixture

1. Create `internal/specgen/testdata/<rule>_<case>/spec.go` as a real Go package importing
   `github.com/lonegunmanb/sofa/internal/actorspec` (each fixture needs its own package so
   `go/packages` loads exactly one spec).
2. Add a test in `internal/specgen/parser_validate_test.go` that asserts the exact `Issue.Code` and
   the frozen message.
3. Run it and confirm it fails for the *expected* reason (wrong code or a missed finding) before
   touching `validate.go` — Red first.

## Debug a spec that "passes when it should not"

- Confirm the action actually carries `//sofa:rpc method=...`; an `On*` function without it is a
  parse error, not a silent skip.
- Confirm directives are each on their own `//` line; stacked directives are scanned per comment.
- `[SPEC003]` needs the switch tag to come from a single-value assignment
  (`outcome := actorspec.Eval[T](...)`); switching on an inline `Eval(...)` call is also handled, but
  a two-value form is not.
