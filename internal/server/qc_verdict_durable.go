package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
)

type durableQCVerdictRecord struct {
	TaskID     string                       `json:"task_id,omitempty"`
	Generation uint64                       `json:"generation,omitempty"`
	Attempt    uint64                       `json:"attempt,omitempty"`
	LeaseID    string                       `json:"lease_id,omitempty"`
	EventID    string                       `json:"event_id,omitempty"`
	RunID      string                       `json:"run_id"`
	NodeAddr   string                       `json:"node_addr"`
	Epoch      uint64                       `json:"epoch"`
	Round      int                          `json:"round"`
	Summary    runner.QCRoundVerdictSummary `json:"summary"`
	AcceptedAt time.Time                    `json:"accepted_at"`
}

type durableQCVerdictFile struct {
	Records []durableQCVerdictRecord `json:"records"`
}

// durableQCVerdictKey encodes the run/node pair reversibly so distinct addresses that
// share a sanitized segment (for example `linux/arm64` and `linux_arm64`) never collide.
func durableQCVerdictKey(runID, nodeAddr string) string {
	return "runs/" + base64.RawURLEncoding.EncodeToString([]byte(runID)) +
		"/qc-verdicts/" + base64.RawURLEncoding.EncodeToString([]byte(nodeAddr)) + "/records.json"
}

func (s *Server) readDurableQCVerdictRecords(ctx context.Context, runID, nodeAddr string) []durableQCVerdictRecord {
	if s == nil || ctx == nil {
		return nil
	}
	s.qcVerdictPersistMu.Lock()
	defer s.qcVerdictPersistMu.Unlock()
	records, _, _ := s.loadDurableQCVerdictRecordsLocked(ctx, runID, nodeAddr)
	return records
}

// loadDurableQCVerdictRecordsLocked distinguishes a missing archive (found=false) from a
// read or decode failure (err != nil) so callers never treat a transient error as empty.
func (s *Server) loadDurableQCVerdictRecordsLocked(
	ctx context.Context,
	runID, nodeAddr string,
) ([]durableQCVerdictRecord, bool, error) {
	if s.cfg.BlobStore == nil {
		return nil, false, nil
	}
	rc, _, err := s.cfg.BlobStore.Get(ctx, durableQCVerdictKey(runID, nodeAddr), "")
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer func() { _ = rc.Close() }()
	var file durableQCVerdictFile
	if err := json.NewDecoder(rc).Decode(&file); err != nil {
		return nil, false, err
	}
	records := make([]durableQCVerdictRecord, 0, len(file.Records))
	for _, record := range file.Records {
		if strings.TrimSpace(record.RunID) != strings.TrimSpace(runID) ||
			strings.TrimSpace(record.NodeAddr) != strings.TrimSpace(nodeAddr) {
			continue
		}
		records = append(records, record)
	}
	return records, true, nil
}

func (s *Server) persistDurableQCVerdictRecord(ctx context.Context, record durableQCVerdictRecord) {
	if s == nil || s.cfg.BlobStore == nil || record.RunID == "" || record.NodeAddr == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.qcVerdictPersistMu.Lock()
	defer s.qcVerdictPersistMu.Unlock()
	records, _, err := s.loadDurableQCVerdictRecordsLocked(ctx, record.RunID, record.NodeAddr)
	if err != nil {
		// Leave the archive untouched on read/decode failures so a later retry can append.
		return
	}
	replaced := false
	for index := range records {
		if records[index].Epoch == record.Epoch && records[index].Round == record.Round {
			if records[index].EventID == record.EventID && sameQCVerdictSummary(records[index].Summary, record.Summary) {
				return
			}
			if durableQCVerdictFenceOlder(record, records[index]) {
				return
			}
			records[index] = record
			replaced = true
			break
		}
	}
	if !replaced {
		records = append(records, record)
	}
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].Epoch != records[j].Epoch {
			return records[i].Epoch < records[j].Epoch
		}
		return records[i].Round < records[j].Round
	})
	encoded, err := json.Marshal(durableQCVerdictFile{Records: records})
	if err != nil {
		return
	}
	_, _ = s.cfg.BlobStore.Put(ctx, durableQCVerdictKey(record.RunID, record.NodeAddr), bytes.NewReader(encoded), "") //nolint:tmgocheck // qcVerdictPersistMu intentionally serializes read-modify-write of durable QC verdict blob
}

// durableQCVerdictFenceOlder reports whether candidate belongs to an older or conflicting
// lease than the already stored record for the same (epoch, round).
func durableQCVerdictFenceOlder(candidate, stored durableQCVerdictRecord) bool {
	if stored.Generation != 0 {
		if candidate.Generation == 0 || candidate.Generation < stored.Generation {
			return true
		}
	}
	if candidate.Generation == stored.Generation && stored.Attempt != 0 {
		if candidate.Attempt == 0 || candidate.Attempt < stored.Attempt {
			return true
		}
	}
	if candidate.Generation == stored.Generation && candidate.Attempt == stored.Attempt {
		storedLease := strings.TrimSpace(stored.LeaseID)
		candidateLease := strings.TrimSpace(candidate.LeaseID)
		if storedLease != "" && candidateLease != storedLease {
			return true
		}
	}
	return false
}

func sameQCVerdictSummary(a, b runner.QCRoundVerdictSummary) bool {
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return bytes.Equal(left, right)
}

// persistNibQCVerdictEvents archives every QC verdict found in a fenced Nib event page.
func (s *Server) persistNibQCVerdictEvents(ctx context.Context, events []task.TaskEvent, fallbackRunID, fallbackNodeAddr string) {
	for _, event := range events {
		if taskEventToDaemonLog(event).Kind != runner.QCVerdictSummaryKind {
			continue
		}
		s.persistNibQCVerdictEvent(ctx, event, fallbackRunID, fallbackNodeAddr)
	}
}

// persistNibQCVerdictEvent archives an accepted, scoped Nib verdict independently of the bounded
// task event window and the MCP event journal. Fallback identifiers let projection backfill
// records from fenced Nib history even when the task event itself omits run/node metadata.
func (s *Server) persistNibQCVerdictEvent(ctx context.Context, event task.TaskEvent, fallbackRunID, fallbackNodeAddr string) {
	if s == nil || s.cfg.BlobStore == nil {
		return
	}
	logEvent := taskEventToDaemonLog(event)
	if logEvent.Kind != runner.QCVerdictSummaryKind {
		return
	}
	summary, ok := runner.ParseQCRoundVerdictSummary(logEvent.Text)
	if !ok || summary.Round <= 0 {
		return
	}
	runID := strings.TrimSpace(logEvent.RunID)
	if runID == "" {
		runID = strings.TrimSpace(fallbackRunID)
	}
	nodeAddr := strings.TrimSpace(logEvent.NodeAddr)
	if nodeAddr == "" {
		nodeAddr = strings.TrimSpace(fallbackNodeAddr)
	}
	if runID == "" || nodeAddr == "" {
		return
	}
	if !s.nibQCVerdictFenceAccepted(ctx, event) {
		return
	}
	epoch := logEvent.Epoch
	if epoch == 0 {
		epoch = 1
	}
	s.persistDurableQCVerdictRecord(ctx, durableQCVerdictRecord{
		TaskID:     strings.TrimSpace(event.TaskID),
		Generation: event.Generation,
		Attempt:    event.Attempt,
		LeaseID:    strings.TrimSpace(event.LeaseID),
		EventID:    strings.TrimSpace(event.EventID),
		RunID:      runID,
		NodeAddr:   nodeAddr,
		Epoch:      epoch,
		Round:      summary.Round,
		Summary:    summary,
		AcceptedAt: s.nibTaskEventClock(),
	})
}

// nibQCVerdictFenceAccepted compares an incoming task event's fence against the authoritative
// Nib task snapshot so a delayed verdict from a superseded lease cannot overwrite the archive.
func (s *Server) nibQCVerdictFenceAccepted(ctx context.Context, event task.TaskEvent) bool {
	if !s.nibProxy().hasClient() {
		return true
	}
	taskID := strings.TrimSpace(event.TaskID)
	if taskID == "" {
		return false
	}
	snapshot, err := s.nibTaskSnapshot(ctx, taskID, event.Generation)
	if err != nil || snapshot == nil || !snapshot.Found {
		return false
	}
	if snapshot.Generation != 0 && event.Generation != 0 && snapshot.Generation != event.Generation {
		return false
	}
	if snapshot.Attempt != 0 && event.Attempt != snapshot.Attempt {
		return false
	}
	if lease := strings.TrimSpace(snapshot.LeaseID); lease != "" && strings.TrimSpace(event.LeaseID) != lease {
		return false
	}
	return true
}
