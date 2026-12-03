# Data model — Slice 052c

All additions are backward compatible: every new field is optional, JSON-tagged with
`omitempty` where appropriate, and every new map is lazily initialized on first write so
persisted state written by `052b` head continues to decode.

## 1. `AfterStepRecord` (new fields)

`internal/actor/run/types.go:116-136`.

| Field | Type | JSON tag | Semantics |
|-------|------|----------|-----------|
| `ArmedAt` | `time.Time` | `armed_at,omitempty` | When the poll trap entered `ARMED`; the timeout origin. Set once per arm. |
| `PollInterval` | `time.Duration` | `poll_interval,omitempty` | Normalized `runtime.PollInterval(cfg)`; the reminder period and the early-fire guard. |
| `PollLastAt` | `time.Time` | `poll_last_at,omitempty` | Wall-clock of the last *accepted* poll result (any state). Drives the "is it due" decision. |
| `PollInFlight` | `bool` | `poll_in_flight,omitempty` | True while a dispatched poll has not been applied/cleared. |
| `PollStartedAt` | `time.Time` | `poll_started_at,omitempty` | In-flight token. Echoed by the daemon path and re-checked on apply; also the staleness clock for crash recovery. |
| `PollReminderName` | `string` | `poll_reminder_name,omitempty` | Deterministic Dapr reminder name (`trap-poll-<hash>-<index>`). |
| `ExpectedHeadSHA` | `string` | `expected_head_sha,omitempty` | `callerForHost(...).CommitSHA` captured at arm time. Fences stale poll results and stale reworks. |
| `LastObserved` | `string` | `last_observed,omitempty` | Last observed upstream status (`WAITING`/`PASS` summary) used in timeout messages. |
| `LastReworkSHA` | `string` | `last_rework_sha,omitempty` | `ExpectedHeadSHA` that already triggered a rework; guards duplicate `REWORK`. |

## 2. `persistedRunState.TrapPollReminders`

`internal/actor/run/run_actor.go`.

```go
TrapPollReminders map[string]time.Time `json:"trap_poll_reminders,omitempty"`
```

- Key: step canonical address (`hostCanon`), matching the `TrapTimerReminders` key space but a
  distinct map so timer and poll reminders never collide.
- Value: the due time of a **confirmed** registration. The marker is written only after
  `EnsurePeriodicStepReminder` returned successfully, so a crash between the intent and the
  actual registration cannot suppress a later ensure; a failed ensure removes the marker and
  leaves the step needing a re-ensure.
- Lazily initialized in `loadStateLocked` and in every helper that writes it.
- Cleared on `PASS`, timeout, `PR_CLOSED`, `abort_run` and run deletion; `DeleteRun` and every
  terminal transition unregister **all** recorded entries (parallel hosts may still be armed
  when one host ends the run).

## 3. `PollTrapRequest` / `PollTrapResponse`

`internal/worker/daemon/daemon.go` — see `contracts/poll-trap-endpoint.md` for the full field
list and validation order. Key invariants:

- `PollTrapRequest` carries everything required to reconstruct `trapspec.TrapConfig` without
  HCL: statics are copied by the actor from `applyeval.EvalPollTrapConfig`.
- `PollTrapResponse` echoes `(ProcessID, RunID, HostNodeAddr, Epoch, StepIndex,
  ExpectedHeadSHA, ArmedAtUnixNano)` plus the mapped `State` and outcome fields, so the actor
  can fence replies without extra round trips.
- `Accepted` is `true` only for a successfully executed poll; the daemon returns an error
  instead of a fabricated `WAITING` on failure.

## 4. State machine

```
            (arm, t=0)
  PENDING ──────────────► ARMED ──────────────────────────────────────────┐
                             │  ▲                                         │
                    WAITING  │  │ (re-arm on each accepted WAITING)        │
                             └──┘                                         │
                             │                                            │
                    PASS     │      REWORK            PR_CLOSED          │ timeout
                             ▼         │                  │              ▼
                        SUCCEEDED  PENDING(chain     WAITING_HUMAN    FAILED
                                    cleared)         (card)   │      (step/node/run)
                                                              │
                                        continue_rework ──────┴──► PENDING(chain cleared)
                                        abort_run ─────────────────► FAILED (step/node/run)
```

Transitions:

| From | Event | To | Side effects |
|------|-------|----|--------------|
| `PENDING` | arm | `ARMED` | `ArmedAt=now`, `PollInterval`, `ExpectedHeadSHA`, `PollReminderName`, one `t=0` poll, `PollInFlight=true` |
| `ARMED` | `WAITING` | `ARMED` | `LastObserved`, `PollLastAt=now`, `PollInFlight=false`, ensure periodic reminder |
| `ARMED` | `PASS` | `SUCCEEDED` | `Output=decode(resp.Output)`, `UpdatedURL/Branch/SHA`, clear in-flight, unregister reminder, advance chain |
| `ARMED` | `REWORK` | `PENDING` | one `AdvanceForRework` on caller, budget +1, chain reset, `LastReworkSHA=ExpectedHeadSHA`, unregister reminder |
| `ARMED` | `PR_CLOSED` | `WAITING_HUMAN` | card appended, reminder paused, run `WAITING_HUMAN`, `AwaitedStepCanon/Index` |
| `ARMED` | `PollExpired` | `FAILED` | `Outcome="timeout"`, `runtime.PollTimeoutError` message, node+run `FAILED`, reminders unregistered |
| `WAITING_HUMAN` | `continue_rework` | `PENDING` | chain cleared, one `AdvanceForRework`, budget **not** incremented, run `RUNNING` |
| `WAITING_HUMAN` | `abort_run` | `FAILED` | `Outcome="aborted"`, human-abort message, node+run `FAILED`, reminders unregistered |

## 5. Invariants

1. **Fencing** — a poll result mutates a record only when `Accepted`, `Epoch`, `ProcessID`,
   `RunID`, non-empty `HostNodeAddr`, `StepIndex`, `ExpectedHeadSHA` and the in-flight token all
   match, the record `Status == ARMED`, the run is in an eligible (non-terminal, non-paused)
   state and the deadline has not expired. Requests are stamped with the selected worker's
   process id, so the daemon's ownership check and the actor's fence agree. Any mismatch is a
   no-op that at most records `LastObserved`.
2. **No slots, no containers** — between polls the step holds no worker slot and no container;
   `processSlotSum == 0`, `d.ActiveTaskCount() == 0`.
3. **One poll per fired tick** — the in-flight token plus `PollLastAt`/`PollInterval` guarantee
   one dispatch per due tick; the reconcile loop's second iteration cannot double-dispatch.
4. **Reminder idempotency** — `EnsurePeriodicStepReminder` is skipped only when the recorded
   due time matches **and** the reminder is live; a matching marker with a lost registration is
   re-ensured, so a crash right after the first poll cannot strand the step.
5. **No lost `WAITING`** — every accepted `WAITING` persists `LastObserved` + `PollLastAt`
   through the existing `persist`/`statusChanged` path.
6. **Terminal cleanliness** — no poll reminder survives `PASS`, timeout, `PR_CLOSED`,
   `abort_run`, `FAILED`, `CANCELLED` or run deletion.
7. **Security** — the probe host sandbox is rejected outside `--dev` at the daemon, which is the
   only process that ever builds or executes a probe tool; the RunActor never builds, resolves a
   sandbox or starts a container (`RunActorOptions` intentionally carries no dev-mode knob), so a
   host-sandbox trap armed on a distributed deployment fails its polls instead of executing.
   `github_pr` tokens resolve only from `env_refs`/`SourceCredential` and are never logged or
   echoed; the daemon never evaluates HCL/cty.