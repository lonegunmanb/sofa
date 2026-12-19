package server

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
)

type durableQCVerdictRecord struct {
	TaskID     string                          `json:"task_id,omitempty"`
	Generation uint64                          `json:"generation,omitempty"`
	Attempt    uint64                          `json:"attempt,omitempty"`
	LeaseID    string                          `json:"lease_id,omitempty"`
	EventID    string                          `json:"event_id,omitempty"`
	RunID      string                          `json:"run_id"`
	NodeAddr   string                          `json:"node_addr"`
	Epoch      uint64                          `json:"epoch"`
	Round      int                             `json:"round"`
	Summary    runner.QCRoundVerdictSummary    `json:"summary"`
	AcceptedAt time.Time                       `json:"accepted_at"`
}

type durableQCVerdictFile struct {
	Records []durableQCVerdictRecord `json:"records"`
}

func durableQCVerdictKey(runID, nodeAddr string) string {
	return "runs/" + sanitizeBlobSegment(runID) + "/qc-verdicts/" + sanitizeBlobSegment(nodeAddr) + "/records.json"
}

func (s *Server) readDurableQCVerdictRecords(ctx context.Context, runID, nodeAddr string) []durableQCVerdictRecord {
	if s == nil || ctx == nil {
		return nil
	}
	s.qcVerdictPersistMu.Lock()
	defer s.qcVerdictPersistMu.Unlock()
	return s.readDurableQCVerdictRecordsLocked(ctx, runID, nodeAddr)
}

func (s *Server) readDurableQCVerdictRecordsLocked(ctx context.Context, runID, nodeAddr string) []durableQCVerdictRecord {
	if s.cfg.BlobStore == nil {
		return nil
	}
	rc, _, err := s.cfg.BlobStore.Get(ctx, durableQCVerdictKey(runID, nodeAddr), "")
	if err != nil {
		return nil
	}
	defer func() { _ = rc.Close() }()
	var file durableQCVerdictFile
	if err := json.NewDecoder(rc).Decode(&file); err != nil {
		return nil
	}
	return file.Records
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
	records := s.readDurableQCVerdictRecordsLocked(ctx, record.RunID, record.NodeAddr)
	replaced := false
	for index := range records {
		if records[index].Epoch == record.Epoch && records[index].Round == record.Round {
			if records[index].EventID == record.EventID && sameQCVerdictSummary(records[index].Summary, record.Summary) {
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
	_, _ = s.cfg.BlobStore.Put(ctx, durableQCVerdictKey(record.RunID, record.NodeAddr), bytes.NewReader(encoded), "")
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
