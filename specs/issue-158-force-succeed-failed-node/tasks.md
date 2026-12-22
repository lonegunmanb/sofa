# Issue #158 — Tasks (TDD order)

- [x] T1 (red) Domain guard + promotion tests in `internal/actor/run/issue158_force_succeed_failed_node_test.go`
  and real E2E in `issue158_force_succeed_failed_node_real_e2e_test.go`.
- [x] T2 Types + error decode in `internal/actor/run/types.go` and client wiring.
- [x] T3 `RunActor.ForceSucceedNode` + promotion implementation in
  `internal/actor/run/force_succeed.go` (helpers split for funlen/gocognit).
- [x] T4 REST route/handler/backend/cache invalidation in `internal/server`.
- [x] T5 MCP tool `sofa_force_succeed_node` in `internal/mcpserver` + write port.
- [x] T6 CLI `sofa nodes force-succeed` in `internal/cli/ops_cmd.go`.
- [x] T7 WebUI client/types + `NodeInlinePanel.vue` modal/button + Vitest spec.
- [x] T8 Run targeted Go tests, vet, frontend Vitest; write summary artifact.
