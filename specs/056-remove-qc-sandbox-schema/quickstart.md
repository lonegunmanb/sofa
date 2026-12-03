# Quickstart: Verify `qc.sandbox` Removal

Run from the repository root.

```bash
gofmt -l .
go vet ./...

go test ./internal/worker/spec/... ./internal/planner/... ./internal/applyeval/... ./internal/worker/runner/... ./internal/actor/node/... ./internal/server/... ./examples/... -count=1

go test ./... -count=1
```

Schema rejection spot checks:

```bash
# Expect: unsupported argument "sandbox" in qc block
go test ./internal/worker/spec -run 'TestQC.*Sandbox' -count=1 -v
go test ./internal/planner -run 'TestWorkerQC.*Sandbox' -count=1 -v
```

Residue checks (both must be empty, except intentional contract/spec strings):

```bash
grep -rn "QC\.Sandbox\|qc\.sandbox" --include=*.go internal examples
grep -rn "sandbox = sandbox.qc_audit\|sandbox \"qc_audit\"" examples
```

Example plan check:

```bash
go test ./examples/... -run SelfHost -count=1
go test ./internal/planner -run TestSelfHostExample -count=1
```
