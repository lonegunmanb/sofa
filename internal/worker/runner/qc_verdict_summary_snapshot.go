package runner

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/nib/redact"
)

const (
	// qcLedgerPrevVerdictSummaryDigestField stores only a fixed-size comparison token,
	// never rationale text, in the runner-owned portion of the persisted QC ledger snapshot.
	qcLedgerPrevVerdictSummaryDigestField = "runner_prev_qc_verdict_summary_digest"
	// qcLedgerPrevVerdictSummaryLegacyField is read for compatibility with snapshots written
	// before the comparison token was introduced. New snapshots never write this field.
	qcLedgerPrevVerdictSummaryLegacyField = "runner_prev_qc_verdict_summary"
)

// qcVerdictSummaryDigest returns a fixed-size comparison token for the complete normalized
// verdict rationale after strict secret scrubbing. The digest covers the full normalized
// summary, not just the prompt-sized prefix, so edits beyond the prompt byte cap still
// reopen revise-triage while unchanged oversized rationales keep skipping it.
func qcVerdictSummaryDigest(summary string, redactor *redact.Redactor) string {
	if redactor != nil && summary != "" {
		summary = redactor.ScrubStrict(summary)
	}
	normalized := normalizeReviseTriageVerdictSummary(summary)
	if normalized == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

func isQCVerdictSummaryDigest(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

// attachPrevQCVerdictSummaryDigest injects the runner-owned previous-round verdict summary
// digest into the session QC ledger snapshot JSON without altering any session-owned field.
func attachPrevQCVerdictSummaryDigest(snapshot []byte, digest string) ([]byte, error) {
	digest = strings.TrimSpace(digest)
	if len(bytes.TrimSpace(snapshot)) == 0 || digest == "" {
		return snapshot, nil
	}
	if !isQCVerdictSummaryDigest(digest) {
		return nil, fmt.Errorf("worker runner: invalid qc verdict summary digest")
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(snapshot, &object); err != nil {
		return nil, fmt.Errorf("worker runner: decode qc ledger snapshot for verdict summary digest: %w", err)
	}
	if object == nil {
		return snapshot, nil
	}
	delete(object, qcLedgerPrevVerdictSummaryLegacyField)
	encoded, err := json.Marshal(digest)
	if err != nil {
		return nil, fmt.Errorf("worker runner: encode qc verdict summary digest: %w", err)
	}
	object[qcLedgerPrevVerdictSummaryDigestField] = encoded
	merged, err := json.Marshal(object)
	if err != nil {
		return nil, fmt.Errorf("worker runner: encode qc ledger snapshot with verdict summary digest: %w", err)
	}
	return merged, nil
}

// extractPrevQCVerdictSummaryDigest recovers the runner-owned previous-round verdict summary
// digest from a persisted QC ledger snapshot. Older snapshots carrying the legacy bounded
// summary are converted to a digest on restore; snapshots without either field return empty.
func extractPrevQCVerdictSummaryDigest(snapshot []byte, redactor *redact.Redactor) string {
	if len(bytes.TrimSpace(snapshot)) == 0 {
		return ""
	}
	var envelope struct {
		Digest        string `json:"runner_prev_qc_verdict_summary_digest"`
		LegacySummary string `json:"runner_prev_qc_verdict_summary"`
	}
	if err := json.Unmarshal(snapshot, &envelope); err != nil {
		return ""
	}
	if digest := strings.TrimSpace(envelope.Digest); isQCVerdictSummaryDigest(digest) {
		return digest
	}
	if legacy := strings.TrimSpace(envelope.LegacySummary); legacy != "" {
		return qcVerdictSummaryDigest(legacy, redactor)
	}
	return ""
}
