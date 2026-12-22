package server

import (
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	resumeReplayTTL        = 10 * time.Minute
	resumeReplayMaxEntries = 1024
)

type resumeReplayKey struct {
	TaskID         string
	Generation     uint64
	ControlVersion uint64
}

type resumeReplayEntry struct {
	DecisionID string
	RecordedAt time.Time
}

func (s *Server) recordResumeCommit(req *task.ResumeTaskReq) {
	if s == nil || req == nil || req.ControlVersion == 0 {
		return
	}
	now := s.now()
	key := resumeReplayKey{
		TaskID:         req.TaskID,
		Generation:     req.Generation,
		ControlVersion: req.ControlVersion,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resumeReplays == nil {
		s.resumeReplays = make(map[resumeReplayKey]resumeReplayEntry)
	}
	s.pruneResumeReplaysLocked(now, len(s.resumeReplays) >= resumeReplayMaxEntries)
	s.resumeReplays[key] = resumeReplayEntry{DecisionID: req.DecisionID, RecordedAt: now}
}

func (s *Server) hasResumeCommit(req *task.ResumeTaskReq) bool {
	if s == nil || req == nil || req.ControlVersion == 0 {
		return false
	}
	now := s.now()
	key := resumeReplayKey{
		TaskID:         req.TaskID,
		Generation:     req.Generation,
		ControlVersion: req.ControlVersion,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.resumeReplays[key]
	if !ok {
		return false
	}
	if now.Sub(entry.RecordedAt) > resumeReplayTTL {
		delete(s.resumeReplays, key)
		return false
	}
	return entry.DecisionID == req.DecisionID
}

func (s *Server) pruneResumeReplaysLocked(now time.Time, evict bool) {
	for key, entry := range s.resumeReplays {
		if now.Sub(entry.RecordedAt) > resumeReplayTTL {
			delete(s.resumeReplays, key)
		}
	}
	if !evict || len(s.resumeReplays) < resumeReplayMaxEntries {
		return
	}
	var oldestKey resumeReplayKey
	var oldestAt time.Time
	for key, entry := range s.resumeReplays {
		if oldestAt.IsZero() || entry.RecordedAt.Before(oldestAt) {
			oldestKey, oldestAt = key, entry.RecordedAt
		}
	}
	delete(s.resumeReplays, oldestKey)
}

func (s *Server) isResumeReplay(req *task.ResumeTaskReq, snap *task.GetTaskResp) bool {
	if !resumeReplaySnapshotMatches(req, snap) {
		return false
	}
	if snap.Status == model.TaskStatusQueued || snap.Status == model.TaskStatusClaiming {
		return true
	}
	return s.hasResumeCommit(req)
}

func resumeReplaySnapshotMatches(req *task.ResumeTaskReq, snap *task.GetTaskResp) bool {
	if req == nil || snap == nil {
		return false
	}
	if req.Generation != snap.Generation || req.ControlVersion == 0 || req.ControlVersion != snap.ControlVersion {
		return false
	}
	if snap.ManualPaused || snap.Attempt < 2 || snap.PendingDecisionID != "" {
		return false
	}
	return isResumeReplayStatus(snap.Status)
}

func isResumeReplayStatus(status model.TaskStatus) bool {
	switch status {
	case model.TaskStatusQueued, model.TaskStatusClaiming, model.TaskStatusLaunching,
		model.TaskStatusRunning, model.TaskStatusSucceeded, model.TaskStatusFailed,
		model.TaskStatusCanceled:
		return true
	default:
		return false
	}
}
