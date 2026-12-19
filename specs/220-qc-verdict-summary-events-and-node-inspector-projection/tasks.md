# Slice 220 Tasks

- [x] T001 Read `docs/stage13/220-qc-verdict-summary-events-and-node-inspector-projection.md` verbatim and confirm scope boundaries (`internal/worker/runner/`, `internal/mcpserver/`, `internal/server/`, `internal/cli/`, `web/` only).
- [x] T002 Define `QCRoundVerdictIssueSummary`, `QCRoundVerdictSummary`, `BuildQCRoundVerdictSummary`, and `ParseQCRoundVerdictSummary` in `internal/worker/runner/qc_verdict_summary.go`.
- [x] T003 Add failing runner unit tests (`TestBuildAndParseQCRoundVerdictSummary`, `TestParseQCRoundVerdictSummaryRejectsInvalidPayloads`, `TestEmitQCVerdictSummaryUsesSentinelKindAndJSONText`).
- [x] T004 Emit `qc_verdict_summary` from `runQCRoundPhase` after QC ledger persistence and map sentinel kind in `sofa_worker_executor.go` without altering existing verdict control flow or QC session/model attribution.
- [x] T005 Add `EventQCVerdict = "sofa.qc.verdict"`, `QCVerdictEventInput`, deterministic `RecordQCVerdict`, filter matching, aggregate mirroring and `events/list` descriptor in `internal/mcpserver`.
- [x] T006 Add failing mcpserver tests (`TestRecordQCVerdictIsIdempotentAndFilterable`, `TestEventsCatalogAdvertisesQCVerdict`, `TestRecordQCVerdictIgnoresIncompleteScope`) and update the expected catalog list in `sep3415_events_test.go`.
- [x] T007 Bridge `runner.EventsTopic` `qc_verdict_summary` frames through `WSHub` asynchronously with no lock held and no `RunActor` RPC.
- [x] T008 Project persisted `qc_verdict_summary` records across epochs into `NodeDetailResponse.qc_verdicts` (`json:"qc_verdicts,omitempty"`), reusing the cached session-runtime digest read and skipping board-only projections.
- [x] T009 Add failing server tests (`TestProjectNodeQCVerdictsAcrossEpochsSortsAndDedups`, `TestProjectNodeQCVerdictsOmitsWhenAbsentOrUnavailable`, `TestGetNodeDetailProjectsQCVerdictsFromPersistedShards`, `TestGetNodeDetailOmitsQCVerdictsForLegacyAndBoardProjection`, `TestWSHubPublishesQCVerdictToEventIngestor`, `TestWSHubHandlePubSubEventIngestsQCVerdictIdempotently`).
- [x] T010 Wire `WSHub.SetOnQCVerdict` to `EventIngestor.RecordQCVerdict` in both `newDevServer` and distributed server assembly paths in `internal/cli/server_cmd.go`.
- [x] T011 Add `sofa.qc.verdict` to CLI `--event` whitelist and add `TestQCVerdictEventIsKnownAndSubscribable`.
- [x] T012 Add `QCRoundVerdictIssueSummary`, `QCRoundVerdictSummary` and optional `qc_verdicts` to `web/src/api/types.ts`.
- [x] T013 Render the collapsible QC Verdicts bar in `web/src/components/NodeInspectorDrawer.vue`, omitting it when `qc_verdicts` is empty.
- [x] T014 Add `web/src/__tests__/node-inspector-qc-verdicts.spec.ts` covering absence, latest PASS verdict with counts/summary/issues expansion, and REVISE rendering.
- [x] T015 Verify `go test -race -count=1 ./internal/worker/runner/... ./internal/mcpserver/... ./internal/server/... ./internal/cli/...`, `golangci-lint run` on the four packages, `CGO_ENABLED=0 go build ./...`, `go run ./scripts/check-go-quality.go`, `cd web && npm run build`, `npm run typecheck`, and full Vitest suite.
- [x] T016 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
