package checkpoint_test

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckpointRecordJSONShapeAndTimelineSeq(t *testing.T) {
	ledger := []byte(`{"issues":[]}`)
	rec := checkpoint.CheckpointRecord{
		Seq:         2,
		TimelineSeq: 17,
		Epoch:       3,
		Branch:      "sofa/e3",
		BaseSHA:     "base",
		InitialSHA:  "initial",
		FinalSHA:    "final",
		CommitSHA:   "commit",
		ArtifactsSnapshot: &blob.ObjectMeta{
			Key:       "runs/r/checkpoints/seq.zip",
			SHA256:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			SizeBytes: 12,
		},
		QCReprosSnapshot: &blob.ObjectMeta{
			Key:       "runs/r/qc-repros/seq.zip",
			SHA256:    "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
			SizeBytes: 34,
		},
		Diary: checkpoint.DiaryInput{
			Completed:    []string{"done"},
			TestEvidence: []string{"go test ./..."},
			NextSteps:    []string{"next"},
		},
		Status:                    checkpoint.StatusComplete,
		ConsecutivePedanticRounds: 2,
		QCCircuitBroken:           true,
		QCLedgerSnapshot:          ledger,
	}

	data, err := json.Marshal(rec)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(data, &wire))

	assert.Len(t, wire, 15)
	assert.Equal(t, float64(2), wire["seq"])
	assert.Equal(t, float64(17), wire["timeline_seq"])
	assert.Equal(t, float64(3), wire["epoch"])
	assert.Equal(t, "sofa/e3", wire["branch"])
	assert.Equal(t, "base", wire["base_sha"])
	assert.Equal(t, "initial", wire["initial_sha"])
	assert.Equal(t, "final", wire["final_sha"])
	assert.Equal(t, "commit", wire["commit_sha"])
	assert.Equal(t, map[string]any{
		"key":        "runs/r/checkpoints/seq.zip",
		"sha256":     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"size_bytes": float64(12),
	}, wire["artifacts_snapshot"])
	assert.Equal(t, map[string]any{
		"key":        "runs/r/qc-repros/seq.zip",
		"sha256":     "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
		"size_bytes": float64(34),
	}, wire["qc_repros_snapshot"])
	diary, ok := wire["diary"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "done", diary["completed"].([]any)[0])
	assert.Equal(t, "COMPLETE", wire["status"])
	assert.Equal(t, float64(2), wire["consecutive_pedantic_rounds"])
	assert.Equal(t, true, wire["qc_circuit_broken"])
	assert.Equal(t, base64.StdEncoding.EncodeToString(ledger), wire["qc_ledger_snapshot"])

	var decoded checkpoint.CheckpointRecord
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, rec, decoded)
}

func TestCheckpointRecordCloneAndCloneRecordsAreDeep(t *testing.T) {
	rec := checkpoint.CheckpointRecord{
		Diary: checkpoint.DiaryInput{
			Completed:     []string{"done"},
			Hypotheses:    []string{"hypothesis"},
			Decisions:     []string{"decision"},
			TestEvidence:  []string{"evidence"},
			OpenQuestions: []string{"question"},
			NextSteps:     []string{"next"},
		},
		ArtifactsSnapshot: &blob.ObjectMeta{Key: "artifacts", SHA256: "sha-a"},
		QCReprosSnapshot:  &blob.ObjectMeta{Key: "repros", SHA256: "sha-q"},
		QCLedgerSnapshot:  []byte(`{"issues":[]}`),
	}

	got := rec.Clone()
	got.Diary.Completed[0] = "tampered"
	got.Diary.Hypotheses[0] = "tampered"
	got.Diary.Decisions[0] = "tampered"
	got.Diary.TestEvidence[0] = "tampered"
	got.Diary.OpenQuestions[0] = "tampered"
	got.Diary.NextSteps[0] = "tampered"
	got.ArtifactsSnapshot.Key = "changed"
	got.QCReprosSnapshot.Key = "changed"
	got.QCLedgerSnapshot[0] = 'X'
	assert.Equal(t, "done", rec.Diary.Completed[0])
	assert.Equal(t, "hypothesis", rec.Diary.Hypotheses[0])
	assert.Equal(t, "decision", rec.Diary.Decisions[0])
	assert.Equal(t, "evidence", rec.Diary.TestEvidence[0])
	assert.Equal(t, "question", rec.Diary.OpenQuestions[0])
	assert.Equal(t, "next", rec.Diary.NextSteps[0])
	assert.Equal(t, "artifacts", rec.ArtifactsSnapshot.Key)
	assert.Equal(t, "repros", rec.QCReprosSnapshot.Key)
	assert.Equal(t, byte('{'), rec.QCLedgerSnapshot[0])

	records := checkpoint.CloneRecords([]checkpoint.CheckpointRecord{rec})
	require.Len(t, records, 1)
	records[0].Diary.NextSteps[0] = "tampered"
	records[0].ArtifactsSnapshot.Key = "changed"
	records[0].QCLedgerSnapshot[0] = 'X'
	assert.Equal(t, "next", rec.Diary.NextSteps[0])
	assert.Equal(t, "artifacts", rec.ArtifactsSnapshot.Key)
	assert.Equal(t, byte('{'), rec.QCLedgerSnapshot[0])

	assert.Nil(t, checkpoint.CloneRecords(nil))
	assert.Nil(t, checkpoint.CloneRecords([]checkpoint.CheckpointRecord{}))
}
