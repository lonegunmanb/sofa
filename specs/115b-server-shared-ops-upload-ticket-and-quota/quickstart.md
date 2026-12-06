# Quickstart: Slice 115b

## Prerequisites

- Go toolchain matching `go.mod`.
- No container runtime, no Dapr sidecar, no network: every test in this slice is Tier 1.

## 1. RED gate (before implementation)

```bash
go test ./internal/server/ -run 'TestUploadTicket_StatelessSingleUseViaPreallocatedRunID|TestServer_RespondDecisionRoutesMergeTrapToRunActor|TestMCPQuotaFuse_ActiveStatusesAndDefaultOff|TestGetRun_NoCacheHeaderBypassesCachingBackend' -count=1
go test ./internal/actor/run/ -run 'TestRunActor_StartRunLineagePersistedAndInherited|TestRunActor_StartRunSingleUseRejectsReplay' -count=1
```

Expected before the implementation lands: build failure (`undefined: PlanUploadTicketSigner`,
`undefined: MCPQuotaExceededError`, `unknown field CreatedBy`, `Backend does not implement ...`).

## 2. GREEN gate

```bash
go test ./internal/server/ -count=1
go test ./internal/actor/run/ -count=1
```

## 3. Manual smoke (optional)

```bash
# 1. start an all-in-one stack
sofa server --dev --api-token dev-token

# 2. mint a ticket through the exported seam (slice 116/117 will do this over MCP)
#    until then, a Go snippet or the test helper Server.MintPlanUploadTicket can be used.

# 3. redeem it (no bearer token!)
curl -sS -X POST --data-binary @plan.sofaplan \
  http://127.0.0.1:8080/api/v1/runs/upload-tickets/<ticket>
# => 201 {"run_id":"<pre-allocated uuid>","namespace":"default","status":"RUNNING"}

# 4. replay the same ticket
curl -sS -o /dev/null -w '%{http_code}\n' -X POST --data-binary @plan.sofaplan \
  http://127.0.0.1:8080/api/v1/runs/upload-tickets/<ticket>
# => 409

# 5. linearized read
curl -sS -H 'Cache-Control: no-cache' -H 'Authorization: Bearer dev-token' \
  http://127.0.0.1:8080/api/v1/runs/<run_id>
```

## 4. Full quality gate

```bash
gofmt -l ./cmd ./internal ./plugins
go vet ./...
go test ./... -count=1
go run ./scripts/check-go-quality.go
```
