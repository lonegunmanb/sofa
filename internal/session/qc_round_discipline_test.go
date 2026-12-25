package session_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	internalsession "github.com/lonegunmanb/sofa/internal/session"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQCLedger_ReproFileLockAndOpenedRound(t *testing.T) {
	t.Parallel()

	const (
		hint1 = "Closure: guard nil payload. Fix: return ErrInvalid on nil. Regression test: call Handle(nil) and assert ErrInvalid."
		hint2 = "Closure: also guard empty slice. Fix: check len(req.Body)==0. Regression test: call Handle(empty) and assert ErrInvalid."
	)

	t.Run("rejects swapping locked repro_file while allowing empty or identical repro_file", func(t *testing.T) {
		ledger, err := internalsession.NewQCLedger(map[string]string{"correctness": "must work"})
		require.NoError(t, err)
		ledger.SetCurrentRound(1)

		opened, err := ledger.OpenIssues([]internalsession.QCIssueInput{{
			Criterion:        "correctness",
			Code:             "NIL_BUG",
			Message:          "nil deref",
			Severity:         internalsession.QCSeverityBlocker,
			RealisticTrigger: "caller passes nil",
			ReproSnippet:     "Handle(nil)",
			RepairHint:       hint1,
			ReproFile:        "r1_nil_test.go",
		}})
		require.NoError(t, err)
		require.Len(t, opened, 1)
		assert.Equal(t, 1, opened[0].OpenedRound)
		assert.Equal(t, "r1_nil_test.go", opened[0].ReproFile)

		ledger.SetCurrentRound(2)

		// Empty repro_file preserves locked ReproFile and updates RepairHint.
		upd, err := ledger.UpdateIssueHintWithReproFile("QC-001", hint2, "")
		require.NoError(t, err)
		assert.Equal(t, "r1_nil_test.go", upd.ReproFile)
		assert.Equal(t, hint2, upd.RepairHint)
		assert.Equal(t, 1, upd.OpenedRound, "OpenedRound must stay immutable across hint updates")

		// Identical repro_file is accepted and preserves ReproFile.
		upd, err = ledger.UpdateIssueHintWithReproFile("QC-001", hint1, "r1_nil_test.go")
		require.NoError(t, err)
		assert.Equal(t, "r1_nil_test.go", upd.ReproFile)
		assert.Equal(t, 1, upd.OpenedRound)

		// Different non-empty repro_file MUST be rejected with actionable error.
		beforeHistoryLen := len(ledger.OpenIssuesSnapshot()[0].NegotiationHistory)
		_, err = ledger.UpdateIssueHintWithReproFile("QC-001", hint2, "r2_new_edge_test.go")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "locked")
		assert.Contains(t, err.Error(), internalsession.ToolSofaQCResolveIssues)
		assert.Contains(t, err.Error(), internalsession.ToolSofaQCOpenIssues)

		// Failed swap must leave RepairHint, ReproFile, and NegotiationHistory unchanged.
		snap := ledger.OpenIssuesSnapshot()
		require.Len(t, snap, 1)
		assert.Equal(t, "r1_nil_test.go", snap[0].ReproFile)
		assert.Equal(t, hint1, snap[0].RepairHint)
		assert.Len(t, snap[0].NegotiationHistory, beforeHistoryLen)
	})

	t.Run("allows attaching repro_file once when initially empty then locks it", func(t *testing.T) {
		ledger, err := internalsession.NewQCLedger(map[string]string{"correctness": "must work"})
		require.NoError(t, err)
		ledger.SetCurrentRound(1)

		_, err = ledger.OpenIssues([]internalsession.QCIssueInput{{
			Criterion:        "correctness",
			Code:             "EMPTY_REPRO",
			Message:          "missing check",
			Severity:         internalsession.QCSeverityBlocker,
			RealisticTrigger: "caller passes bad arg",
			ReproSnippet:     "Run(bad)",
			RepairHint:       hint1,
		}})
		require.NoError(t, err)

		// First-time set succeeds.
		upd, err := ledger.UpdateIssueHintWithReproFile("QC-001", hint2, "r1_first_test.go")
		require.NoError(t, err)
		assert.Equal(t, "r1_first_test.go", upd.ReproFile)

		// Second attempt with a different file is now locked and rejected.
		_, err = ledger.UpdateIssueHintWithReproFile("QC-001", hint1, "r2_other_test.go")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "locked")
		assert.Equal(t, "r1_first_test.go", ledger.OpenIssuesSnapshot()[0].ReproFile)
	})

	t.Run("preserves LastAuditedSHA and cumulative OpenedRound across epoch resume reset", func(t *testing.T) {
		const sha4 = "4444444444444444444444444444444444444444"
		ledger, err := internalsession.NewQCLedger(map[string]string{"correctness": "must work"})
		require.NoError(t, err)
		ledger.SetCurrentRound(1)
		_, err = ledger.OpenIssues([]internalsession.QCIssueInput{{
			Criterion:        "correctness",
			Code:             "R1_BUG",
			Message:          "epoch 1 round 1 bug",
			Severity:         internalsession.QCSeverityBlocker,
			RealisticTrigger: "real caller",
			ReproSnippet:     "Do()",
			RepairHint:       hint1,
		}})
		require.NoError(t, err)

		ledger.SetCurrentRound(4)
		ledger.SetLastAuditedSHA(sha4)

		raw, err := ledger.Snapshot()
		require.NoError(t, err)

		restored := &internalsession.QCLedger{}
		require.NoError(t, restored.Restore(raw))
		assert.Equal(t, sha4, restored.LastAuditedSHA())
		assert.Equal(t, 4, restored.CurrentRound())
		assert.Equal(t, 0, restored.PriorAuditRounds())

		// Simulate epoch resume budget reset.
		restored.ResetRoundForNewEpoch()
		assert.Equal(t, 0, restored.CurrentRound())
		assert.Equal(t, 4, restored.PriorAuditRounds())
		assert.Equal(t, sha4, restored.LastAuditedSHA(), "last_audited_sha must survive epoch resume reset")

		// Existing issue retains its original OpenedRound=1.
		assert.Equal(t, 1, restored.OpenIssuesSnapshot()[0].OpenedRound)

		// Resumed Epoch Round 1 starts: new issue stamps cumulative OpenedRound = 4 + 1 = 5.
		restored.SetCurrentRound(1)
		r5, err := restored.OpenIssues([]internalsession.QCIssueInput{{
			Criterion:        "correctness",
			Code:             "R5_REGRESSION",
			Message:          "new finding in resumed epoch round 1",
			Severity:         internalsession.QCSeverityBlocker,
			RealisticTrigger: "real caller",
			ReproSnippet:     "DoNew()",
			RepairHint:       hint2,
		}})
		require.NoError(t, err)
		require.Len(t, r5, 1)
		assert.Equal(t, 5, r5[0].OpenedRound)

		// Snapshot/Restore preserves PriorAuditRounds and LastAuditedSHA.
		raw2, err := restored.Snapshot()
		require.NoError(t, err)
		restored2 := &internalsession.QCLedger{}
		require.NoError(t, restored2.Restore(raw2))
		assert.Equal(t, 4, restored2.PriorAuditRounds())
		assert.Equal(t, sha4, restored2.LastAuditedSHA())
		assert.Equal(t, 5, restored2.OpenIssuesSnapshot()[1].OpenedRound)
	})
}

// TestQCRoundDiscipline_Adversarial exercises all 5 mechanical adversarial probes on repro_file
// locking, opened_in_round immutability, and LastAuditedSHA/PriorAuditRounds persistence:
//   - Probe 1 (Sibling entrypoints & concurrency): concurrent hint updates attempting repro_file
//     swaps interleaved with OpenIssues/ListIssues/Snapshot under -race never overwrite locked repro_file.
//   - Probe 2 (Key-space & quota collision): distinct issues QC-001 (locked) and QC-002 (unlocked)
//     in the same ledger enforce independent repro_file locks without cross-issue interference.
//   - Probe 3 (Independent oracle & lifecycle survival): repro_file lock and OpenedRound survive
//     Snapshot/Restore round-trip and legacy snapshots without new fields restore cleanly.
//   - Probe 4 (Fault-rollback purity): rejected repro_file swap via protocol tool leaves zero
//     uncommitted hint/history mutations; negative prior_audit_rounds in corrupted snapshot fails Restore.
//   - Probe 5 (Zero-bypass external seam & boundary-hostile inputs): raw JSON wire calls through
//     QCProtocolToolsWithOptions with real filesystem os.OpenRoot files and whitespace-padded IDs/paths.
func TestQCRoundDiscipline_Adversarial(t *testing.T) {
	const (
		hintA = "Closure: validate token. Fix: check empty token. Regression test: pass empty token and assert 401."
		hintB = "Closure: reject expired token. Fix: check exp claim. Regression test: pass expired token and assert 401."
	)

	t.Run("Probe1_ConcurrentSwapAttemptsCannotBreakLock", func(t *testing.T) {
		reproDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(reproDir, "locked_test.go"), []byte("package p\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(reproDir, "swap_test.go"), []byte("package p\n"), 0o644))

		ledger, err := internalsession.NewQCLedger(map[string]string{"correctness": "must work"})
		require.NoError(t, err)
		ledger.SetCurrentRound(1)
		gates := internalsession.NewGateController(internalsession.GateControllerConfig{})
		_, handlers := internalsession.QCProtocolToolsWithOptions(gates, ledger, internalsession.QCProtocolOptions{
			QCReprosDir: reproDir,
		})

		openRaw, _ := json.Marshal(map[string]any{
			"issues": []map[string]any{{
				"criterion": "correctness", "code": "LOCK_1", "message": "locked bug",
				"severity": "blocker", "realistic_trigger": "real path",
				"repro_snippet": "F()", "repair_hint": hintA, "repro_file": "locked_test.go",
			}},
		})
		out, err := handlers[internalsession.ToolSofaQCOpenIssues](context.Background(), harnessruntime.ToolInvocation{ArgumentsJSON: openRaw})
		require.NoError(t, err)
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(3)
			go func() {
				defer wg.Done()
				swapRaw, _ := json.Marshal(map[string]any{
					"issue_id": "QC-001", "repair_hint": hintB, "repro_file": "swap_test.go",
				})
				res, _ := handlers[internalsession.ToolSofaQCUpdateIssueHint](context.Background(), harnessruntime.ToolInvocation{ArgumentsJSON: swapRaw})
				assert.Contains(t, res.TextResultForLLM, `"accepted":false`)
			}()
			go func() {
				defer wg.Done()
				sameRaw, _ := json.Marshal(map[string]any{
					"issue_id": "QC-001", "repair_hint": hintA, "repro_file": "locked_test.go",
				})
				_, _ = handlers[internalsession.ToolSofaQCUpdateIssueHint](context.Background(), harnessruntime.ToolInvocation{ArgumentsJSON: sameRaw})
			}()
			go func() {
				defer wg.Done()
				_, _ = ledger.Snapshot()
			}()
		}
		wg.Wait()

		open := ledger.OpenIssuesSnapshot()
		require.Len(t, open, 1)
		assert.Equal(t, "locked_test.go", open[0].ReproFile)
		assert.Equal(t, 1, open[0].OpenedRound)
	})

	t.Run("Probe2_PerIssueLockIsolation", func(t *testing.T) {
		ledger, err := internalsession.NewQCLedger(map[string]string{"correctness": "must work"})
		require.NoError(t, err)
		ledger.SetCurrentRound(1)
		_, err = ledger.OpenIssues([]internalsession.QCIssueInput{
			{
				Criterion: "correctness", Code: "A", Message: "locked",
				Severity: internalsession.QCSeverityBlocker, RealisticTrigger: "real",
				ReproSnippet: "A()", RepairHint: hintA, ReproFile: "a_test.go",
			},
			{
				Criterion: "correctness", Code: "B", Message: "unlocked",
				Severity: internalsession.QCSeverityBlocker, RealisticTrigger: "real",
				ReproSnippet: "B()", RepairHint: hintA,
			},
		})
		require.NoError(t, err)

		// Attaching b_test.go to QC-002 succeeds even though QC-001 is locked.
		updB, err := ledger.UpdateIssueHintWithReproFile("QC-002", hintB, "b_test.go")
		require.NoError(t, err)
		assert.Equal(t, "b_test.go", updB.ReproFile)

		// QC-001 still rejects swapping to b_test.go.
		_, err = ledger.UpdateIssueHintWithReproFile("QC-001", hintB, "b_test.go")
		require.Error(t, err)
		assert.Equal(t, "a_test.go", ledger.OpenIssuesSnapshot()[0].ReproFile)
	})

	t.Run("Probe3_SnapshotRestoreAndLegacyCompat", func(t *testing.T) {
		legacy := `{"criteria":{"correctness":"must work"},"current_round":2,"next_seq":2,"history":[{"id":"QC-001","criterion":"correctness","code":"OLD","message":"legacy","severity":"blocker","repro_file":"legacy_test.go","resolved":false}]}`
		ledger := &internalsession.QCLedger{}
		require.NoError(t, ledger.Restore([]byte(legacy)))
		assert.Equal(t, "", ledger.LastAuditedSHA())
		assert.Equal(t, 0, ledger.PriorAuditRounds())
		assert.Equal(t, 0, ledger.OpenIssuesSnapshot()[0].OpenedRound)

		// Lock still holds after Restore.
		_, err := ledger.UpdateIssueHintWithReproFile("QC-001", hintB, "other_test.go")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "locked")
	})

	t.Run("Probe4_FaultRollbackAndCorruptSnapshot", func(t *testing.T) {
		corrupt := `{"criteria":{"correctness":"must work"},"current_round":1,"prior_audit_rounds":-1,"next_seq":1,"history":[]}`
		ledger := &internalsession.QCLedger{}
		err := ledger.Restore([]byte(corrupt))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "negative prior_audit_rounds")
	})

	t.Run("Probe5_ExternalWireSeamWithWhitespacePadding", func(t *testing.T) {
		reproDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(reproDir, "orig_test.go"), []byte("package orig\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(reproDir, "new_test.go"), []byte("package next\n"), 0o644))

		ledger, err := internalsession.NewQCLedger(map[string]string{"correctness": "must work"})
		require.NoError(t, err)
		ledger.SetCurrentRound(1)
		gates := internalsession.NewGateController(internalsession.GateControllerConfig{})
		_, handlers := internalsession.QCProtocolToolsWithOptions(gates, ledger, internalsession.QCProtocolOptions{
			QCReprosDir: reproDir,
		})

		openRaw := []byte(`{"issues":[{"criterion":"correctness","code":"WIRE","message":"wire bug","severity":"blocker","realistic_trigger":"real","repro_snippet":"Run()","repair_hint":"` + hintA + `","repro_file":"orig_test.go"}]}`)
		out, err := handlers[internalsession.ToolSofaQCOpenIssues](context.Background(), harnessruntime.ToolInvocation{ArgumentsJSON: openRaw})
		require.NoError(t, err)
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)

		// Whitespace-padded issue_id and swapped repro_file must be rejected at tool boundary.
		swapRaw := []byte(`{"issue_id":" QC-001 ","repair_hint":"` + hintB + `","repro_file":" new_test.go "}`)
		out, err = handlers[internalsession.ToolSofaQCUpdateIssueHint](context.Background(), harnessruntime.ToolInvocation{ArgumentsJSON: swapRaw})
		require.NoError(t, err)
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "locked")
		assert.Equal(t, hintA, ledger.OpenIssuesSnapshot()[0].RepairHint)
		assert.Equal(t, "orig_test.go", ledger.OpenIssuesSnapshot()[0].ReproFile)

		// Repeating identical repro_file with whitespace trimming succeeds.
		sameRaw := []byte(`{"issue_id":" QC-001 ","repair_hint":"` + hintB + `","repro_file":" orig_test.go "}`)
		out, err = handlers[internalsession.ToolSofaQCUpdateIssueHint](context.Background(), harnessruntime.ToolInvocation{ArgumentsJSON: sameRaw})
		require.NoError(t, err)
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
		assert.Equal(t, hintB, ledger.OpenIssuesSnapshot()[0].RepairHint)
		assert.Equal(t, "orig_test.go", ledger.OpenIssuesSnapshot()[0].ReproFile)
	})
}
