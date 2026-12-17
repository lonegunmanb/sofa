# Implementation plan

## Investigation

The Codex server currently queues unsequenced notifications, records approved
tools independently of item starts, and resolves mismatched item IDs through
live reservation aliases. It already has a PostToolUse acknowledgement barrier;
the fix extends ordering around the notification queue rather than introducing
TTL or watchdog cleanup. `nib/session/gates.go` already separates pre-tool and
host-tool handoff gates and tracks host/non-host activity under `g.mu`.

## Design

- Introduce `sequencedNote` and an atomic note sequence assigned synchronously
  in `onNotification`.
- Reset per-turn pending/approved/started/unmatched lifecycle maps in
  `beginTurn`; update them under `stateMu`.
- Run the unstarted approved-tool sweep only for sequenced main-thread
  reasoning/agent-message starts, and publish failed PostToolUse releases via
  the existing `afterToolAsync` path.
- Add a `noteSync` request channel and `noteLoopDone` lifecycle channel around
  the `runTurn` notification select loop. `syncNotifications` uses guarded
  send/wait operations before the existing pending-post barrier.
- Preserve exact/alias completion semantics while binding unmatched item starts
  in `noteGatePending`; mark settled aliases as posted and remove completed
  unmatched entries.
- Add the checkpoint-ready denial precedence and deterministic active-tool
  diagnostic formatting to the session gates.

## Verification

Run `gofmt`, targeted Codex and session tests, `go run ./scripts/check-go-quality.go`,
and `cd plugins/sofa-harness-codex && go test -race -count=1 ./...`.

## Constitution check

The change is spec-first, test-driven, keeps lifecycle logic synchronized under
the existing mutex, preserves pure gate behavior, and adds no timeout or
watchdog workaround.
