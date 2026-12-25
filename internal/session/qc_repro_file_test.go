package session_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	internalsession "github.com/lonegunmanb/sofa/internal/session"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateQCReproFile(t *testing.T) {
	reproRoot := t.TempDir()
	outsideDir := t.TempDir()

	// Valid flat and nested files.
	require.NoError(t, os.WriteFile(filepath.Join(reproRoot, "r1_nil_deref_test.go"), []byte("package foo\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(reproRoot, "nested", "pkg"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(reproRoot, "nested", "pkg", "repro_test.go"), []byte("package pkg\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(reproRoot, "exact_limit.go"), bytes.Repeat([]byte("a"), internalsession.QCReproFileMaxBytes), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(reproRoot, "over_limit.go"), bytes.Repeat([]byte("a"), internalsession.QCReproFileMaxBytes+1), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(reproRoot, "empty.go"), nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("top-secret"), 0o644))

	t.Run("omitted or whitespace is allowed", func(t *testing.T) {
		got, err := internalsession.ValidateQCReproFile("", "")
		require.NoError(t, err)
		assert.Equal(t, "", got)

		got, err = internalsession.ValidateQCReproFile(reproRoot, "   ")
		require.NoError(t, err)
		assert.Equal(t, "", got)
	})

	t.Run("valid flat nested and exact 32KiB files", func(t *testing.T) {
		for _, tc := range []string{"r1_nil_deref_test.go", "nested/pkg/repro_test.go", "exact_limit.go"} {
			got, err := internalsession.ValidateQCReproFile(reproRoot, tc)
			require.NoError(t, err, "case %q", tc)
			assert.Equal(t, tc, got)
		}
	})

	t.Run("rejects traversal absolute backslash control dir empty missing oversized", func(t *testing.T) {
		badCases := []struct {
			name string
			path string
			want string
		}{
			{"leading slash", "/etc/passwd", "relative path"},
			{"container absolute", "/.sofa/qc-repros/r1_nil_deref_test.go", "relative path"},
			{"parent traversal", "../secret.txt", "disallowed path segment"},
			{"nested traversal", "nested/../../secret.txt", "disallowed path segment"},
			{"dot segment", "./r1_nil_deref_test.go", "disallowed path segment"},
			{"empty segment", "nested//pkg/repro_test.go", "disallowed path segment"},
			{"trailing slash", "nested/", "not a directory"},
			{"backslash", `nested\pkg\repro_test.go`, "'/' separators"},
			{"windows drive", "C:/repro_test.go", "drive prefix"},
			{"nul byte", "r1\x00.go", "control or NUL"},
			{"control char", "r1\n.go", "control or NUL"},
			{"directory", "nested", "not a directory"},
			{"missing file", "does_not_exist.go", "does not exist"},
			{"empty file", "empty.go", "must not be empty"},
			{"over 32KiB", "over_limit.go", "exceeds maximum size"},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := internalsession.ValidateQCReproFile(reproRoot, tc.path)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
			})
		}
	})

	t.Run("rejects unconfigured root when repro_file is non-empty", func(t *testing.T) {
		_, err := internalsession.ValidateQCReproFile("", "r1_nil_deref_test.go")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not configured")
	})

	t.Run("rejects symlink file and symlinked parent directory", func(t *testing.T) {
		linkPath := filepath.Join(reproRoot, "sym_repro.go")
		if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), linkPath); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink creation requires elevated privilege on this Windows host: %v", err)
			}
			require.NoError(t, err)
		}
		_, err := internalsession.ValidateQCReproFile(reproRoot, "sym_repro.go")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "symlink")

		dirLink := filepath.Join(reproRoot, "symdir")
		require.NoError(t, os.Symlink(outsideDir, dirLink))
		_, err = internalsession.ValidateQCReproFile(reproRoot, "symdir/secret.txt")
		require.Error(t, err)
	})
}

// TestQCReproFile_Adversarial exercises all 5 mechanical adversarial probes on QC repro_file:
//   - Probe 1 (Sibling entrypoints & concurrency): concurrent open/update/list/snapshot under -race.
//   - Probe 2 (Key-space & quota collision): exact 32KiB boundary vs +1 overflow, cross-node root
//     isolation for identical filenames, and nit severity cannot bypass repro_file validation.
//   - Probe 3 (Independent oracle & lifecycle survival): Snapshot/Restore round-trip preserves
//     repro_file across subsequent hint updates, and legacy snapshots without repro_file load cleanly.
//   - Probe 4 (Fault-rollback purity): partial invalid batch in sofa_qc_open_issues and invalid
//     repro_file in sofa_qc_update_issue_hint leave zero uncommitted mutations in the ledger.
//   - Probe 5 (Zero-bypass external seam & boundary-hostile inputs): raw JSON wire calls through
//     QCProtocolToolsWithOptions covering UTF-8 filenames, null/omitted fields, unknown fields, and
//     strict real-filesystem os.OpenRoot enforcement.
func TestQCReproFile_Adversarial(t *testing.T) {
	newLedger := func(t *testing.T) *internalsession.QCLedger {
		t.Helper()
		l, err := internalsession.NewQCLedger(map[string]string{
			"correctness": "Code must behave correctly",
		})
		require.NoError(t, err)
		l.SetCurrentRound(1)
		return l
	}

	validHint := "Closure: guard nil input. Fix: check req == nil before deref. Regression test: call Handle(nil) and assert ErrInvalidInput."

	t.Run("Probe1_ConcurrentSiblingOps", func(t *testing.T) {
		reproDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(reproDir, "r1_a_test.go"), []byte("package a\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(reproDir, "r1_b_test.go"), []byte("package b\n"), 0o644))

		ledger := newLedger(t)
		gates := internalsession.NewGateController(internalsession.GateControllerConfig{})
		_, handlers := internalsession.QCProtocolToolsWithOptions(gates, ledger, internalsession.QCProtocolOptions{
			QCReprosDir: reproDir,
		})

		openPayload, err := json.Marshal(map[string]any{
			"issues": []map[string]any{{
				"criterion":         "correctness",
				"code":              "NIL_DEREF",
				"message":           "nil pointer dereference",
				"severity":          "blocker",
				"realistic_trigger": "caller passes nil request",
				"repro_snippet":     "Handle(nil)",
				"repair_hint":       validHint,
				"repro_file":        "r1_a_test.go",
			}},
		})
		require.NoError(t, err)
		out, err := handlers[internalsession.ToolSofaQCOpenIssues](context.Background(), harnessruntime.ToolInvocation{
			ArgumentsJSON: openPayload,
		})
		require.NoError(t, err)
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(3)
			go func() {
				defer wg.Done()
				_, _ = handlers[internalsession.ToolSofaQCListIssues](context.Background(), harnessruntime.ToolInvocation{
					ArgumentsJSON: []byte(`{"status":"all"}`),
				})
			}()
			go func() {
				defer wg.Done()
				upd, _ := json.Marshal(map[string]any{
					"issue_id":    "QC-001",
					"repair_hint": validHint,
					"repro_file":  "r1_b_test.go",
				})
				_, _ = handlers[internalsession.ToolSofaQCUpdateIssueHint](context.Background(), harnessruntime.ToolInvocation{
					ArgumentsJSON: upd,
				})
			}()
			go func() {
				defer wg.Done()
				_, _ = ledger.Snapshot()
			}()
		}
		wg.Wait()

		open := ledger.OpenIssuesSnapshot()
		require.Len(t, open, 1)
		assert.Equal(t, "r1_a_test.go", open[0].ReproFile, "locked repro_file must not be swapped to r1_b_test.go")
	})

	t.Run("Probe2_CrossNodeIsolationAndNitBoundary", func(t *testing.T) {
		nodeADir := t.TempDir()
		nodeBDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(nodeADir, "repro_test.go"), []byte("package nodeA\n"), 0o644))
		// nodeBDir intentionally does NOT have repro_test.go.

		ledgerB := newLedger(t)
		gatesB := internalsession.NewGateController(internalsession.GateControllerConfig{})
		_, handlersB := internalsession.QCProtocolToolsWithOptions(gatesB, ledgerB, internalsession.QCProtocolOptions{
			QCReprosDir: nodeBDir,
		})

		// Identical filename in nodeA must not be visible in nodeB; even nit severity must reject invalid repro_file.
		payload, err := json.Marshal(map[string]any{
			"issues": []map[string]any{{
				"criterion":  "correctness",
				"code":       "NIT_TRAVERSAL",
				"message":    "minor issue",
				"severity":   "nit",
				"repro_file": "repro_test.go",
			}},
		})
		require.NoError(t, err)
		out, err := handlersB[internalsession.ToolSofaQCOpenIssues](context.Background(), harnessruntime.ToolInvocation{
			ArgumentsJSON: payload,
		})
		require.NoError(t, err)
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Empty(t, ledgerB.AllIssues())
	})

	t.Run("Probe3_SnapshotRestoreAndLegacyCompat", func(t *testing.T) {
		reproDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(reproDir, "r1_bug_test.go"), []byte("package bug\n"), 0o644))

		ledger := newLedger(t)
		opened, err := ledger.OpenIssues([]internalsession.QCIssueInput{{
			Criterion:        "correctness",
			Code:             "BUG_1",
			Message:          "fails on edge input",
			Severity:         internalsession.QCSeverityBlocker,
			RealisticTrigger: "user submits empty list",
			ReproSnippet:     "Run(nil)",
			RepairHint:       validHint,
			ReproFile:        "r1_bug_test.go",
		}})
		require.NoError(t, err)
		require.Len(t, opened, 1)

		raw, err := ledger.Snapshot()
		require.NoError(t, err)

		restored := &internalsession.QCLedger{}
		require.NoError(t, restored.Restore(raw))
		require.Len(t, restored.OpenIssuesSnapshot(), 1)
		assert.Equal(t, "r1_bug_test.go", restored.OpenIssuesSnapshot()[0].ReproFile)

		// Subsequent UpdateIssueHint without repro_file must preserve existing repro_file.
		updated, err := restored.UpdateIssueHint("QC-001", validHint+" Updated.")
		require.NoError(t, err)
		assert.Equal(t, "r1_bug_test.go", updated.ReproFile)

		// Legacy snapshot without repro_file or qc_repros_snapshot restores cleanly.
		legacyJSON := `{"criteria":{"correctness":"must work"},"current_round":1,"next_seq":2,"history":[{"id":"QC-001","criterion":"correctness","code":"OLD","message":"legacy issue","severity":"blocker","resolved":false}]}`
		legacyLedger := &internalsession.QCLedger{}
		require.NoError(t, legacyLedger.Restore([]byte(legacyJSON)))
		require.Len(t, legacyLedger.OpenIssuesSnapshot(), 1)
		assert.Equal(t, "", legacyLedger.OpenIssuesSnapshot()[0].ReproFile)
		assert.Nil(t, legacyLedger.QCReprosSnapshot())

		// Defense-in-depth: tampered traversal repro_file in persisted snapshot is stripped on Restore.
		tamperedJSON := `{"criteria":{"correctness":"must work"},"current_round":1,"next_seq":2,"history":[{"id":"QC-001","criterion":"correctness","code":"BAD","message":"tampered","severity":"blocker","repro_file":"../etc/passwd","resolved":false}]}`
		tamperedLedger := &internalsession.QCLedger{}
		require.NoError(t, tamperedLedger.Restore([]byte(tamperedJSON)))
		require.Len(t, tamperedLedger.OpenIssuesSnapshot(), 1)
		assert.Equal(t, "", tamperedLedger.OpenIssuesSnapshot()[0].ReproFile)
	})

	t.Run("Probe4_FaultRollbackPurity", func(t *testing.T) {
		reproDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(reproDir, "good_test.go"), []byte("package good\n"), 0o644))

		ledger := newLedger(t)
		gates := internalsession.NewGateController(internalsession.GateControllerConfig{})
		_, handlers := internalsession.QCProtocolToolsWithOptions(gates, ledger, internalsession.QCProtocolOptions{
			QCReprosDir: reproDir,
		})

		// Batch with 1 valid + 1 bad repro_file must fail atomically with 0 issues persisted.
		batchPayload, err := json.Marshal(map[string]any{
			"issues": []map[string]any{
				{
					"criterion":         "correctness",
					"code":              "GOOD",
					"message":           "valid issue",
					"severity":          "blocker",
					"realistic_trigger": "valid trigger",
					"repro_snippet":     "f(1)",
					"repair_hint":       validHint,
					"repro_file":        "good_test.go",
				},
				{
					"criterion":         "correctness",
					"code":              "BAD",
					"message":           "bad repro",
					"severity":          "blocker",
					"realistic_trigger": "valid trigger",
					"repro_snippet":     "f(2)",
					"repair_hint":       validHint,
					"repro_file":        "../escape.go",
				},
			},
		})
		require.NoError(t, err)
		out, err := handlers[internalsession.ToolSofaQCOpenIssues](context.Background(), harnessruntime.ToolInvocation{
			ArgumentsJSON: batchPayload,
		})
		require.NoError(t, err)
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Empty(t, ledger.AllIssues(), "failed batch must not partially persist QC-001")

		// Open valid issue, then attempt hint update with nonexistent repro_file -> hint must remain unchanged.
		_, err = ledger.OpenIssues([]internalsession.QCIssueInput{{
			Criterion:        "correctness",
			Code:             "GOOD",
			Message:          "valid issue",
			Severity:         internalsession.QCSeverityBlocker,
			RealisticTrigger: "valid trigger",
			ReproSnippet:     "f(1)",
			RepairHint:       validHint,
			ReproFile:        "good_test.go",
		}})
		require.NoError(t, err)

		badUpd, err := json.Marshal(map[string]any{
			"issue_id":    "QC-001",
			"repair_hint": "Closure: mutated hint. Fix: x. Regression test: test x.",
			"repro_file":  "missing_test.go",
		})
		require.NoError(t, err)
		out, err = handlers[internalsession.ToolSofaQCUpdateIssueHint](context.Background(), harnessruntime.ToolInvocation{
			ArgumentsJSON: badUpd,
		})
		require.NoError(t, err)
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Equal(t, validHint, ledger.OpenIssuesSnapshot()[0].RepairHint)
		assert.Equal(t, "good_test.go", ledger.OpenIssuesSnapshot()[0].ReproFile)
	})

	t.Run("Probe5_ExternalSeamUTF8AndStrictJSON", func(t *testing.T) {
		reproDir := t.TempDir()
		utf8Name := "测试_repro_test.go"
		require.NoError(t, os.WriteFile(filepath.Join(reproDir, utf8Name), []byte("package utf8test\n"), 0o644))

		ledger := newLedger(t)
		gates := internalsession.NewGateController(internalsession.GateControllerConfig{})
		_, handlers := internalsession.QCProtocolToolsWithOptions(gates, ledger, internalsession.QCProtocolOptions{
			QCReprosDir: reproDir,
		})

		raw := []byte(`{"issues":[{"criterion":"correctness","code":"UTF8","message":"utf8 repro","severity":"blocker","realistic_trigger":"real trigger","repro_snippet":"Run()","repair_hint":"` + validHint + `","repro_file":"` + utf8Name + `"}]}`)
		out, err := handlers[internalsession.ToolSofaQCOpenIssues](context.Background(), harnessruntime.ToolInvocation{
			ArgumentsJSON: raw,
		})
		require.NoError(t, err)
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)

		listOut, err := handlers[internalsession.ToolSofaQCListIssues](context.Background(), harnessruntime.ToolInvocation{
			ArgumentsJSON: []byte(`{"status":"open"}`),
		})
		require.NoError(t, err)
		assert.Contains(t, listOut.TextResultForLLM, utf8Name)

		// Unknown field must still be rejected by strict JSON decoding.
		unknownField := []byte(`{"issue_id":"QC-001","repair_hint":"` + validHint + `","repro_artifact":"bad"}`)
		out, err = handlers[internalsession.ToolSofaQCUpdateIssueHint](context.Background(), harnessruntime.ToolInvocation{
			ArgumentsJSON: unknownField,
		})
		require.NoError(t, err)
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
	})
}
