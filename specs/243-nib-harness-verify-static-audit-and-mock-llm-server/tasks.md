# 243 Tasks

- [x] T001 Write failing tests for report formatting and static audit positive/negative cases
- [x] T002 Implement `report.go` (`Report`, `CheckResult`, failure codes, formatters)
- [x] T003 Implement `static_audit.go` executable resolution, env preservation, runner capture, checks
- [x] T004 Write failing tests for mock LLM SSE protocols (Responses, Chat, Anthropic, multi-step)
- [x] T005 Implement `mock_llm_server.go`
- [x] T006 Verify targeted tests, race, golangci-lint, nibboundary
- [x] T007 QC rework: valid OpenSession model probes, CloseSession error reporting, 2s flush ceiling, runtime v2 opener routing (`NewRunnerOpener` + `RPCClientV2` + owned short socket dir fallback), recursive process-tree timeout cleanup, manifest name/category validation, Windows cmd quoting
- [x] T008 QC rework: mock Anthropic signature_delta, Responses reasoning summary part boundaries, Chat `include_usage` terminal chunk, distinct Responses IDs/previous_response_id
- [x] T009 QC rework regression tests in `static_audit_test.go` and `mock_llm_server_test.go`; race, lint, nibboundary, Windows vet
