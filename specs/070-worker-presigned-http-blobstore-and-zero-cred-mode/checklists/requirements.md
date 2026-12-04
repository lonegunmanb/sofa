# Requirements Checklist: 070

- [x] Spec artifacts exist before production code (`spec.md`, `plan.md`, `research.md`,
      `data-model.md`, three contracts, `quickstart.md`, this checklist, `tasks.md`).
- [x] Every invariant is testable and covered by at least one task:
      - zero S3 credentials on the compute plane (daemon + CLI tests),
      - every read digest-verified (Get/Stat tests),
      - deletes impossible (`ErrUnsupportedOperation`, zero HTTP),
      - single-node behaviour unchanged (`Options.BlobStore` precedence test, CLI explicit
        flag matrix, `sofa server --dev` untouched).
- [x] Fail-closed everywhere: no fallback to global store, env credentials, or `~/.aws`.
- [x] Presigned URLs are capability tokens: never logged, never persisted, stripped from
      transport errors.
- [x] Temp files are `0600` and removed on success and error paths.
- [x] TDD order enforced: RED test recorded with verbatim failure, then GREEN, then
      REFACTOR.
- [x] Scope lock respected: only `internal/blob/{store.go,presigned/*}`,
      `internal/worker/daemon/{daemon.go,daemon_test.go}`,
      `internal/cli/{worker_cmd.go,worker_cmd_test.go}`, `docs/architecture-contract.md`,
      `specs/070-*/**`.
- [x] No `golden` capability re-implemented; HCL untouched.
- [x] Tier 1 only; no mocks of Git/container boundaries introduced.
- [x] `gofmt -l .` empty, `go vet ./...` clean, targeted `-race` tests and repo-wide
      `go test ./... -count=1` green.
