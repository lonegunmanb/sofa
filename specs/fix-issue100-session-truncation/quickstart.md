# Quickstart: Verify Issue #100 Session Truncation Recovery

```bash
go test ./nib/session -run 'TestIssue100' -count=1
go test -race ./nib/session -count=1
golangci-lint run ./nib/session/...
go run ./cmd/nibboundary ./nib/session/...
go test ./nib/session -run TestProductionFilesNeverInvokeGit -count=1
```

Key regression file: `nib/session/issue100_max_output_tokens_test.go`.
