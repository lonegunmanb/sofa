# Quickstart: Verifying Slice 068 Redaction

**Feature Directory**: `specs/068-streaming-and-persisted-log-secret-redaction/`

## 1. Package-level check

```bash
go test ./internal/redact -count=1 -v
```

Expected: every case passes, including the overlapping-key case that proves no suffix leaks:

```go
r := redact.New([]string{"sk-abc", "sk-abcdef1234"})
r.Scrub("key=sk-abcdef1234") // => "key=[redacted]"
```

## 2. Config actor check

```bash
go test ./internal/actor/config -run TestResolveForNodeSecretKeys -count=1 -v
```

Expected: `SecretKeys` lists a key flagged `IsSecret` in the Run, Namespace or Global bucket —
even when a non-secret namespace value overrides it or `RunOverrides` supplied the winning
value — while `RunOverrides`-only and missing keys stay absent, order is ascending and
duplicates collapse.

## 3. Propagation check

```bash
go test ./internal/actor/node ./internal/actor/merge ./internal/actor/run -count=1
```

Expected: the captured `daemon.StartNodeRequest`, `daemon.RunMergeCandidateRequest` and
`daemon.ExecuteActionRequest` carry `SecretKeys`; requests without a resolver call keep it
`nil`.

## 4. Daemon check

```bash
go test ./internal/worker/daemon -run 'Redact|Secret' -count=1 -v
```

Expected:

- `fakePubSub` records contain zero plaintext and `[redacted]`;
- the `NodeLogBlobKey` JSONL object contains zero plaintext and `[redacted]`;
- non-secret `ResolvedEnv` values survive;
- `fakeMergeReporter` / `fakeNodeReporter` reports contain zero plaintext;
- `git_push` with `pushErr = errors.New("push failed: <secret>")` returns an error containing
  `[redacted]`;
- the pre-existing `TestWorkerDaemon_ExecuteActionToolErrorRedactsEnv` still sees `[REDACTED]`.

## 5. Full gates

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
```

All three must be clean before the slice is considered complete.
