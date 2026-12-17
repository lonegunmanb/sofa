# Tasks

- [x] Specify Issue 97 lifecycle, ordering, and handoff invariants.
- [x] Inspect existing Codex reservation, notification, and gate implementations.
- [x] Add Codex sequence tracking and deterministic unstarted-tool release.
- [x] Add the notification drain barrier before host-tool forwarding.
- [x] Fix retroactive binding, settled aliases, and tool-family parity.
- [x] Add post-checkpoint handoff denial precedence and in-flight diagnostics.
- [x] Add six Codex acceptance tests covering unstarted release, started-tool retention, excluded tool families, pending/timeout lifecycle, notification draining, and retroactive binding/settled aliases.
- [x] Add two session acceptance tests covering post-checkpoint read/write denials and in-flight completion diagnostics.
- [x] Run gofmt and targeted acceptance tests.
- [x] Pass `go run ./scripts/check-go-quality.go` (retry passed after a transient unrelated node timing-test failure).
- [x] Pass `cd plugins/sofa-harness-codex && go test -race -count=1 ./...`.
