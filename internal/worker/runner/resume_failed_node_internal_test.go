package runner

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue157SofaWorkerTaskPayloadResumeRoundTrip(t *testing.T) {
	task := nibworker.AssignedTask{
		TaskID:     "task-1",
		Generation: 2,
		Spec:       model.TaskSpec{TaskID: "task-1", Generation: 2},
	}
	req := NodeExecutionRequest{
		RunID:                   "run-157",
		NodeAddr:                "worker.w1",
		Epoch:                   2,
		ResumeCheckpointSeq:     6,
		ResumeCheckpointDigest:  "digest-6",
		ResumeCheckpointBlobKey: "runs/run-157/checkpoints/worker.w1/seq-000006.json",
		ResetQCRounds:           true,
		QCRoundBudget:           6,
		ResumeGuidance:          "continue from checkpoint",
		ResumeGuidanceID:        "guidance-6",
		ResumeGuidanceSource:    session.CallerSource{Kind: session.CallerKindMCP, ClientName: "client-a"},
		ResumeNextTimelineSeq:   12,
		ResumeConsumedQCRound:   3,
		ResumeConversation: []session.ConversationEntry{{
			ID: "msg-1", TimelineSeq: 5, Kind: session.ConversationKindHumanMessage, Text: "earlier note",
			Source: session.CallerSource{Kind: session.CallerKindHuman},
		}},
	}
	raw, err := EncodeSofaWorkerTaskPayload(NewSofaWorkerTaskPayload(task, req))
	require.NoError(t, err)

	decoded, err := DecodeSofaWorkerTaskPayload(raw)
	require.NoError(t, err)
	assert.Equal(t, uint64(6), decoded.ResumeCheckpointSeq)
	assert.Equal(t, "digest-6", decoded.ResumeCheckpointDigest)
	assert.Equal(t, "runs/run-157/checkpoints/worker.w1/seq-000006.json", decoded.ResumeCheckpointBlobKey)
	assert.True(t, decoded.ResetQCRounds)
	assert.Equal(t, 6, decoded.QCRoundBudget)
	assert.Equal(t, "continue from checkpoint", decoded.ResumeGuidance)
	assert.Equal(t, "guidance-6", decoded.ResumeGuidanceID)
	assert.Equal(t, session.CallerKindMCP, decoded.ResumeGuidanceSource.Kind)
	assert.Equal(t, "client-a", decoded.ResumeGuidanceSource.ClientName)
	assert.Equal(t, uint64(12), decoded.ResumeNextTimelineSeq)
	assert.Equal(t, 3, decoded.ResumeConsumedQCRound)
	require.Len(t, decoded.ResumeConversation, 1)
	assert.Equal(t, "earlier note", decoded.ResumeConversation[0].Text)
}

func TestIssue157ApplyResumeCheckpointFallback(t *testing.T) {
	payload := SofaWorkerTaskPayload{
		ResumeCheckpointSeq:     6,
		ResumeCheckpointDigest:  "digest-6",
		ResumeCheckpointBlobKey: "runs/run-157/checkpoints/worker.w1/seq-000006.json",
	}

	t.Run("fresh generation inherits checkpoint", func(t *testing.T) {
		got := applyResumeCheckpointFallback(nibworker.AssignedTask{}, payload)
		assert.Equal(t, uint64(6), got.CheckpointSeq)
		assert.Equal(t, "digest-6", got.CheckpointDigest)
		assert.Equal(t, "runs/run-157/checkpoints/worker.w1/seq-000006.json", got.CheckpointBlobKey)
	})

	t.Run("existing task checkpoint wins", func(t *testing.T) {
		existing := nibworker.AssignedTask{
			CheckpointSeq:     2,
			CheckpointDigest:  "digest-2",
			CheckpointBlobKey: "runs/old/checkpoints/worker.w1/seq-000002.json",
		}
		got := applyResumeCheckpointFallback(existing, payload)
		assert.Equal(t, uint64(2), got.CheckpointSeq)
		assert.Equal(t, "digest-2", got.CheckpointDigest)
		assert.Equal(t, "runs/old/checkpoints/worker.w1/seq-000002.json", got.CheckpointBlobKey)
	})

	t.Run("no resume checkpoint is a no-op", func(t *testing.T) {
		task := nibworker.AssignedTask{CheckpointSeq: 1, CheckpointDigest: "d", CheckpointBlobKey: "k"}
		got := applyResumeCheckpointFallback(task, SofaWorkerTaskPayload{})
		assert.Equal(t, task, got)
	})
}

func TestIssue157ApplyResumeExecutionOverrides(t *testing.T) {
	t.Run("overrides QC budget on a copied config", func(t *testing.T) {
		qc := &workerspec.QCConfig{MaxQCRounds: 3}
		req := NodeExecutionRequest{ResumeInheritedCheckpoint: true, Worker: workerspec.Config{QC: qc}}
		applyResumeExecutionOverrides(&req, SofaWorkerTaskPayload{
			ResetQCRounds: true, QCRoundBudget: 6,
		})
		assert.True(t, req.ResetQCRounds)
		require.NotNil(t, req.Worker.QC)
		assert.Equal(t, 6, req.Worker.QC.MaxQCRounds)
		assert.Equal(t, 3, qc.MaxQCRounds, "original configuration must not be mutated")
	})

	t.Run("nil QC config stays nil", func(t *testing.T) {
		req := NodeExecutionRequest{ResumeInheritedCheckpoint: true}
		applyResumeExecutionOverrides(&req, SofaWorkerTaskPayload{
			ResetQCRounds: true, QCRoundBudget: 6,
		})
		assert.True(t, req.ResetQCRounds)
		assert.Nil(t, req.Worker.QC)
	})

	t.Run("same-generation reassignment keeps consumed QC accounting", func(t *testing.T) {
		req := NodeExecutionRequest{
			ResumeInheritedCheckpoint: false,
			ResumeConsumedQCRound:     2,
			Worker:                    workerspec.Config{QC: &workerspec.QCConfig{MaxQCRounds: 4}},
		}
		applyResumeExecutionOverrides(&req, SofaWorkerTaskPayload{
			ResetQCRounds: true, QCRoundBudget: 4,
		})
		assert.False(t, req.ResetQCRounds, "reset must not be reapplied on same-generation reassignment")
		assert.Equal(t, 0, req.ResumeConsumedQCRound)
		require.NotNil(t, req.Worker.QC)
		assert.Equal(t, 4, req.Worker.QC.MaxQCRounds)
	})

	t.Run("zero budget keeps configured rounds", func(t *testing.T) {
		req := NodeExecutionRequest{Worker: workerspec.Config{QC: &workerspec.QCConfig{MaxQCRounds: 4}}}
		applyResumeExecutionOverrides(&req, SofaWorkerTaskPayload{ResetQCRounds: false})
		assert.False(t, req.ResetQCRounds)
		require.NotNil(t, req.Worker.QC)
		assert.Equal(t, 4, req.Worker.QC.MaxQCRounds)
	})

	t.Run("nil request is safe", func(t *testing.T) {
		assert.NotPanics(t, func() {
			applyResumeExecutionOverrides(nil, SofaWorkerTaskPayload{ResetQCRounds: true})
		})
	})
}

func TestIssue157SeedResumeGuidance(t *testing.T) {
	base, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{
		InitialEpoch:        1,
		OwnerNode:           "worker.w1",
		CheckpointStatePath: filepath.Join(t.TempDir(), "checkpoint-state.json"),
	})
	require.NoError(t, err)

	require.NoError(t, seedResumeGuidance(base, SofaWorkerTaskPayload{ResumeGuidance: "  continue from checkpoint  "}))
	items, err := base.DrainInterjections(context.Background())
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "continue from checkpoint", items[0].Message)
	assert.Equal(t, session.InterjectionTargetBoth, items[0].Target)
	assert.Equal(t, session.CallerKindHuman, items[0].Source.Kind)

	require.NoError(t, seedResumeGuidance(base, SofaWorkerTaskPayload{ResumeGuidance: "   "}))
	require.NoError(t, seedResumeGuidance(nil, SofaWorkerTaskPayload{ResumeGuidance: "ignored without a control plane"}))
	empty, err := base.DrainInterjections(context.Background())
	require.NoError(t, err)
	assert.Empty(t, empty)
}

func TestIssue157ApplyResumeQCBudgetResetsRoundsAndLedger(t *testing.T) {
	ledger, err := session.NewQCLedger(map[string]string{"correctness": "tests pass"})
	require.NoError(t, err)
	ledger.SetCurrentRound(4)
	st := &runState{resumeRound: 4, qcRound: 4, qcLedger: ledger}

	applyResumeQCBudget(st, NodeExecutionRequest{ResetQCRounds: false})
	assert.Equal(t, 4, st.resumeRound)
	assert.Equal(t, 4, st.qcRound)

	applyResumeQCBudget(st, NodeExecutionRequest{ResumeInheritedCheckpoint: true, ResetQCRounds: true})
	assert.Equal(t, 0, st.resumeRound)
	assert.Equal(t, 0, st.qcRound)

	issues, err := ledger.OpenIssues([]session.QCIssueInput{{
		Criterion: "correctness", Code: "C1", Message: "test issue", Severity: "suggestion",
	}})
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, 0, issues[0].OpenedRound, "ledger current round must reset to zero")

	nilLedger := &runState{resumeRound: 2, qcRound: 2}
	applyResumeQCBudget(nilLedger, NodeExecutionRequest{ResumeInheritedCheckpoint: true, ResetQCRounds: true})
	assert.Equal(t, 0, nilLedger.resumeRound)
	assert.Equal(t, 0, nilLedger.qcRound)
	applyResumeQCBudget(nil, NodeExecutionRequest{ResumeInheritedCheckpoint: true, ResetQCRounds: true})

	nonInherited := &runState{resumeRound: 3, qcRound: 3}
	applyResumeQCBudget(nonInherited, NodeExecutionRequest{ResetQCRounds: true})
	assert.Equal(t, 3, nonInherited.resumeRound, "same-generation reassignment must not reset consumed rounds")
	assert.Equal(t, 3, nonInherited.qcRound)
}

func TestIssue157SeedResumeGuidancePreservesStableIdentityAndSource(t *testing.T) {
	base, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{
		InitialEpoch:        1,
		OwnerNode:           "worker.w1",
		CheckpointStatePath: filepath.Join(t.TempDir(), "checkpoint-state.json"),
	})
	require.NoError(t, err)
	payload := SofaWorkerTaskPayload{
		ResumeGuidance:       "operator follow-up",
		ResumeGuidanceID:     "resume-guidance-stable-1",
		ResumeGuidanceSource: session.CallerSource{Kind: session.CallerKindMCP, ClientName: "mcp-client"},
	}
	require.NoError(t, seedResumeGuidance(base, payload))
	require.NoError(t, seedResumeGuidance(base, payload), "duplicate bootstrap must be idempotent")
	items, err := base.DrainInterjections(context.Background())
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "resume-guidance-stable-1", items[0].ID)
	assert.Equal(t, session.CallerKindMCP, items[0].Source.Kind)
	assert.Equal(t, "mcp-client", items[0].Source.ClientName)
}

func TestIssue157RestoreResumeBoardHistoryPreservesConversation(t *testing.T) {
	base, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{
		InitialEpoch:        2,
		OwnerNode:           "worker.w1",
		CheckpointStatePath: filepath.Join(t.TempDir(), "checkpoint-state.json"),
	})
	require.NoError(t, err)
	prior := []session.ConversationEntry{
		{ID: "msg-2", TimelineSeq: 2, Epoch: 1, Kind: session.ConversationKindHumanMessage, Text: "second",
			Source: session.CallerSource{Kind: session.CallerKindMCP, ClientName: "client"}},
		{ID: "msg-1", TimelineSeq: 1, Epoch: 1, Kind: session.ConversationKindHumanMessage, Text: "first",
			Source: session.CallerSource{Kind: session.CallerKindHuman}},
	}
	require.NoError(t, base.RestoreResumeBoardState(context.Background(), ResumeBoardState{
		Conversation: prior, NextTimelineSeq: 7,
	}))
	bootstrap, err := base.BootstrapSessionContext(context.Background(), 2)
	require.NoError(t, err)
	require.Len(t, bootstrap.Conversation, 2)
	assert.Equal(t, "msg-1", bootstrap.Conversation[0].ID)
	assert.Equal(t, "msg-2", bootstrap.Conversation[1].ID)
	assert.Equal(t, session.CallerKindMCP, bootstrap.Conversation[1].Source.Kind)
	assert.Equal(t, "client", bootstrap.Conversation[1].Source.ClientName)
	assert.GreaterOrEqual(t, bootstrap.NextTimelineSeq, uint64(7))
}

func TestIssue157RestoreQCLedgerSnapshotPreservesConsumedRound(t *testing.T) {
	base, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{
		InitialEpoch:        2,
		OwnerNode:           "worker.w1",
		CheckpointStatePath: filepath.Join(t.TempDir(), "checkpoint-state.json"),
	})
	require.NoError(t, err)
	ledger, err := session.NewQCLedger(map[string]string{"correctness": "tests pass"})
	require.NoError(t, err)
	ledger.SetCurrentRound(3)
	snap, err := ledger.Snapshot()
	require.NoError(t, err)
	require.NoError(t, base.SaveQCLedgerSnapshot(context.Background(), 2, snap))
	r := &WorkerRunner{deps: WorkerRunnerDeps{ControlPlane: base}}
	const budget = 4
	for _, reset := range []bool{false, true} {
		req := NodeExecutionRequest{
			ResumeInheritedCheckpoint: true,
			ResetQCRounds:             reset,
			Worker: workerspec.Config{
				QC: &workerspec.QCConfig{MaxQCRounds: budget},
			},
		}
		st := &runState{req: req, qcLedger: ledger}
		require.NoError(t, r.restoreQCLedgerSnapshot(context.Background(), st))
		applyResumeQCBudget(st, req)
		st.initLoopState()
		if reset {
			assert.Equal(t, 0, st.qcRound)
		} else {
			assert.Equal(t, 3, st.qcRound, "consumed round must survive no-reset resume")
		}
		remaining := 0
		for st.qcRound < budget {
			st.qcRound++
			remaining++
		}
		if reset {
			assert.Equal(t, budget, remaining, "reset must grant the full QC round budget")
		} else {
			assert.Equal(t, 1, remaining, "no-reset must only grant the unconsumed QC rounds")
		}
		ledger.SetCurrentRound(3)
	}

	t.Run("same-generation reassignment preserves ledger consumed round", func(t *testing.T) {
		req := NodeExecutionRequest{
			ResumeInheritedCheckpoint: false,
			ResetQCRounds:             true,
			Worker: workerspec.Config{
				QC: &workerspec.QCConfig{MaxQCRounds: budget},
			},
		}
		st := &runState{req: req, qcLedger: ledger}
		require.NoError(t, r.restoreQCLedgerSnapshot(context.Background(), st))
		applyResumeQCBudget(st, req)
		st.initLoopState()
		assert.Equal(t, 3, st.qcRound, "replacement must keep the checkpoint's consumed QC round")
		remaining := 0
		for st.qcRound < budget {
			st.qcRound++
			remaining++
		}
		assert.Equal(t, 1, remaining, "same-generation reassignment must not grant a fresh budget")
	})
}

type issue157SecretAccess struct{ secret string }

func (s issue157SecretAccess) ValuesForScope(string) map[string]string { return nil }

func (s issue157SecretAccess) Scrub(value string) string {
	return s.ScrubStrict(value)
}

func (s issue157SecretAccess) ScrubStrict(value string) string {
	return strings.ReplaceAll(value, s.secret, "[REDACTED]")
}

func (s issue157SecretAccess) ScrubStreamChunk(raw []byte) (string, []byte) {
	return s.ScrubStrict(string(raw)), raw
}

func TestIssue157ScrubQCLedgerSnapshotRedactsNestedSecrets(t *testing.T) {
	const secret = "sk-live-super-secret-value"
	ledger, err := session.NewQCLedger(map[string]string{"correctness": "secret=" + secret})
	require.NoError(t, err)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "correctness",
		Code:             "C1",
		Message:          "quoted secret " + secret,
		Evidence:         "output contained " + secret,
		Severity:         "blocker",
		RealisticTrigger: "runner leaked " + secret,
		ReproSnippet:     "fmt.Println(\"" + secret + "\")",
		RepairHint:       "Scrub the configured secret before persisting any ledger field.",
	}})
	require.NoError(t, err)
	snapshot, err := ledger.Snapshot()
	require.NoError(t, err)
	require.Contains(t, string(snapshot), secret)

	scrubbed, err := scrubQCLedgerSnapshot(issue157SecretAccess{secret: secret}, snapshot)
	require.NoError(t, err)
	assert.NotContains(t, string(scrubbed), secret)
	assert.Contains(t, string(scrubbed), "[REDACTED]")

	var decoded struct {
		Criteria map[string]string `json:"criteria"`
		History  []struct {
			Message  string `json:"message"`
			Evidence string `json:"evidence"`
		} `json:"history"`
	}
	require.NoError(t, json.Unmarshal(scrubbed, &decoded))
	assert.Equal(t, "secret=[REDACTED]", decoded.Criteria["correctness"])
	require.Len(t, decoded.History, 1)
	assert.NotContains(t, decoded.History[0].Message, secret)
	assert.NotContains(t, decoded.History[0].Evidence, secret)
}

type issue157MirrorControlPlane struct {
	NodeControlPlane
	records  []checkpoint.CheckpointRecord
	snapshot []byte
}

func (p *issue157MirrorControlPlane) ListCheckpoints(context.Context) ([]checkpoint.CheckpointRecord, error) {
	return p.records, nil
}

func (p *issue157MirrorControlPlane) LoadQCLedgerSnapshot(context.Context) ([]byte, error) {
	return p.snapshot, nil
}

type issue157CaptureCheckpointStore struct {
	saved nibworker.Checkpoint
}

func (s *issue157CaptureCheckpointStore) Save(_ context.Context, cp nibworker.Checkpoint) (uint64, error) {
	s.saved = cp
	return cp.Seq, nil
}

func TestIssue157MirrorCheckpointScrubsQCLedgerSnapshotBeforeStorage(t *testing.T) {
	const secret = "sk-live-checkpoint-secret-value"
	ledger, err := session.NewQCLedger(map[string]string{"correctness": "secret=" + secret})
	require.NoError(t, err)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "correctness",
		Code:             "C1",
		Message:          "quoted secret " + secret,
		Evidence:         "output contained " + secret,
		Severity:         "blocker",
		RealisticTrigger: "checkpoint mirror leaked " + secret,
		ReproSnippet:     "fmt.Println(\"" + secret + "\")",
		RepairHint:       "Scrub the configured secret before saving the mirror checkpoint snapshot.",
	}})
	require.NoError(t, err)
	snapshot, err := ledger.Snapshot()
	require.NoError(t, err)
	require.Contains(t, string(snapshot), secret)

	base := &issue157MirrorControlPlane{
		snapshot: snapshot,
		records: []checkpoint.CheckpointRecord{{
			Seq:              7,
			Epoch:            1,
			Branch:           "work",
			Status:           checkpoint.StatusComplete,
			Diary:            checkpoint.DiaryInput{Completed: []string{"completed work"}},
			QCLedgerSnapshot: snapshot,
		}},
	}
	store := &issue157CaptureCheckpointStore{}
	cp := NewAttemptScopedControlPlane(base, "run-157", "worker.w1", "task-157", 1, 1, nil, store, issue157SecretAccess{secret: secret})
	require.NoError(t, cp.mirrorCheckpoint(context.Background(), 7))
	require.NotEmpty(t, store.saved.Data)

	var stored checkpoint.CheckpointRecord
	require.NoError(t, json.Unmarshal(store.saved.Data, &stored))
	assert.NotContains(t, string(store.saved.Data), secret)
	require.NotEmpty(t, stored.QCLedgerSnapshot)
	assert.NotContains(t, string(stored.QCLedgerSnapshot), secret)
	assert.Contains(t, string(stored.QCLedgerSnapshot), "[REDACTED]")

	var decoded struct {
		Criteria map[string]string `json:"criteria"`
		History  []struct {
			Message  string `json:"message"`
			Evidence string `json:"evidence"`
		} `json:"history"`
	}
	require.NoError(t, json.Unmarshal(stored.QCLedgerSnapshot, &decoded))
	assert.Equal(t, "secret=[REDACTED]", decoded.Criteria["correctness"])
	require.Len(t, decoded.History, 1)
	assert.NotContains(t, decoded.History[0].Message, secret)
	assert.NotContains(t, decoded.History[0].Evidence, secret)
}
