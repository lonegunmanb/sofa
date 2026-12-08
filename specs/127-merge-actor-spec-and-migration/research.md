# Research: slice 127

## 1. Legacy `MergeActor` surface

Enumerated from `internal/actor/merge/actor.go` (2 067 lines) and pinned by the
24 tests in `merge_test.go` (2 609 lines) + `merge_integration_test.go`. The
complete list is in `spec.md` §2. Notable traps:

- `OnWorkerDead` is the **exact** method name the registry invokes.
- `ReminderCall(reminderName string, _ []byte, _ string, _ string)` is a
  dapr-style 4-string hook, not a generated RPC — generated code cannot express
  it, so it must stay handwritten.
- `TryDispatch` is reentrant: a nested invocation must answer
  `&TryDispatchResp{Dispatched: true}, nil` instead of re-entering the loop.
- Sync mode (`relayPublisher == nil && clientProvider == nil`) dispatches and
  flushes acks inline, so every migration must keep both paths.

## 2. Shipped specgen DSL (probed with throwaway fixtures, all deleted)

| Capability | Result |
| --- | --- |
| direct ivokes | `//sofa:actor name/type/package/domain_type`, `//sofa:rpc method/req/resp/coalesced_resp/retry_reminder`, `//tla:model_set`, `//tla:bound`, `//tla:rpc` |
| pointer RPCs | supported (`testdata/valid_pointer_rpc`) |
| `tla` field tags | `kind=Seq, elem=<Set>`, `kind=Map`, `kind=Set`, `kind=Scalar, values={…}` — **not** the blueprint's `kind=seq, max_len=…, domain=…, init=…` |
| effects | must be terminal, or the action must declare `s.SingleFlight()` first (`[SPEC004]`); usable only as a bare statement or an `if <effectcall>` condition |
| domain mutations | response is discarded (`_`); only a `Query_*` action returning `dom.M(...)` yields a pointer response |
| `actorspec.PinID` | only pins ctrl sequence elements |
| `[SPEC005]` | a ctrl snapshot captured before an effects cut may not be read afterwards |

## 3. Why the blueprint spec cannot be generated (decisive)

Three probes reproduce the blueprint's core constructs. Exact generator errors:

1. **Helper call in a mutation**
   `return dom.Build(req.ID)` →
   `domain method Build returns the next domain and an error, so its result must be wrapped in actorspec.Eval[T] or discarded`
   (and, once any ctrl write follows an effects call, `[SPEC004] Effects cut point in OnEnqueue is followed by more state work`).
2. **Deterministic claim key**
   `claimKey := actorspec.PinID(NextClaimKey(ticketID))` →
   `action TryDispatch: call "NextClaimKey(ticketID)" has no TLA+ translation`
   (`gen_tla.go:translateCall` supports only `len`).
3. **Multi-outcome claim**
   `out := fx.ClaimSlot(head, "c1"); if out == ClaimGranted { … }` →
   `identifier "out" is not bound in the TLA+ model`
   (`assignStage` silently skips untranslatable locals; `switchStage` treats every
   case as a nondeterministic branch and ignores the tag). Passing
   `ctrl.Queue[0]` into an effect additionally trips `[SPEC005]`.

Consequently `Merge` — whose dispatch loop needs effect results on the stack, a
pre-computed deterministic `ClaimKey`, a rejection branch that requeues the head,
and eight distinct outcomes — cannot be rendered as a Go state machine **or** a
TLA+ model with the shipped backends. The blueprint's own acceptance gate
(`GenerateTLA` must succeed) cannot pass, so no `Merge.tla`/`proofs.lock.json`
record is emitted and `scripts/verify-tla.sh` keeps skipping generation.

**Prerequisite before the generated replacement can ship**: extend `specgen` with
(a) pure-helper calls allowed in Go *and* TLA (or `actorspec` primitives for them),
(b) effect results bindable to locals with exhaustive `switch Eval`, and
(c) mutation responses propagated instead of discarded. That is a slice-sized
change to `internal/specgen` and needs explicit sign-off, because it also changes
the meaning of `[SPEC001]`–`[SPEC007]`.

## 4. `constructor=manual` (delivered)

`NewMergeActor(opts Options)` is frozen, but `gen_go.go` always emitted
`New<T>(actorID, cfg, logic, fx)`. Rather than special-casing the merge actor,
`internal/specgen` now supports `constructor=manual`:

- `ir.go`: `ActorSpecIR.ManualConstructor`.
- `parser.go`: accepts `""`/`manual`, errors on anything else (fail closed).
- `gen_go.go`: `renderConstructor` early-returns after `renderActorTypeAccessor`,
  so `Type()` and the RPC wrappers are still emitted and only `New<T>` is skipped.
- Tests: `TestGenGo_ManualConstructorSkipsNewAndKeepsType`,
  `TestGenGo_RejectsUnknownConstructorMode`, fixture
  `testdata/manualctor` (+ negative `testdata/invalid_constructor`).

## 5. Envelope contract

From `internal/actorrt/envelope.go`: `KeyActorEnvelope = "sofa:actor:envelope"`,
`PersistedEnvelope{Control, Domain, Outbox}`, `CloneDomain` (prefers a `Clone()`
method, else JSON round-trip), plus `SortedKeys`, `SaveAtomic`,
`FlushHeadOutbox`, `AckOutbox`, `TransformOutgoing`. The merge actor only needs
the type + key; its ack machinery keeps using
`protocol.LookupOutboxTransition(BoundaryMergeToRun, OutboxPendingAck, verdict)`.
