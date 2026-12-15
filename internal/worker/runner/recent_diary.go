package runner

import (
	"slices"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/session"
)

const maxRecentCheckpointDiaries = 2

func (s *runState) seedRecentDiariesFromRecords(records []checkpoint.CheckpointRecord) {
	entries := make([]session.TimelineCheckpoint, 0, len(records))
	for _, record := range records {
		if record.Status != checkpoint.StatusComplete {
			continue
		}
		entries = append(entries, timelineCheckpointFromRecord(record))
	}
	s.setRecentDiaryWindow(entries)
}

func timelineCheckpointFromRecord(record checkpoint.CheckpointRecord) session.TimelineCheckpoint {
	return session.TimelineCheckpoint{
		Seq:         record.Seq,
		TimelineSeq: record.TimelineSeq,
		Epoch:       record.Epoch,
		FinalSHA:    record.FinalSHA,
		Diary:       cloneDiaryInput(record.Diary),
	}
}

func (s *runState) seedRecentDiariesFromBootstrap(records []checkpoint.CheckpointRecord, restoredSeq uint64) {
	if restoredSeq == 0 {
		return
	}
	filtered := make([]checkpoint.CheckpointRecord, 0, len(records))
	for _, record := range records {
		if record.Seq <= restoredSeq {
			filtered = append(filtered, record)
		}
	}
	if len(filtered) > 0 {
		s.seedRecentDiariesFromRecords(filtered)
	}
}

func (s *runState) setRecentDiaryWindow(entries []session.TimelineCheckpoint) {
	if len(entries) == 0 {
		return
	}
	for _, entry := range entries {
		if entry.Seq > s.recentDiarySeq {
			s.recentDiarySeq = entry.Seq
		}
	}
	start := len(entries) - maxRecentCheckpointDiaries
	if start < 0 {
		start = 0
	}
	s.recentDiaries = cloneRecentDiaries(entries[start:])
}

func (s *runState) absorbRecentDiaryInputs(diaries []session.DiaryInput) {
	for _, diary := range diaries {
		s.recentDiarySeq++
		s.recentDiaries = append(s.recentDiaries, session.TimelineCheckpoint{
			Seq:   s.recentDiarySeq,
			Diary: cloneDiaryInput(diary),
		})
	}
	if len(s.recentDiaries) > maxRecentCheckpointDiaries {
		s.recentDiaries = s.recentDiaries[len(s.recentDiaries)-maxRecentCheckpointDiaries:]
	}
}

func (s *runState) copyRecentDiaries() []session.TimelineCheckpoint {
	return cloneRecentDiaries(s.recentDiaries)
}

func cloneRecentDiaries(entries []session.TimelineCheckpoint) []session.TimelineCheckpoint {
	if len(entries) == 0 {
		return nil
	}
	out := make([]session.TimelineCheckpoint, len(entries))
	for i, entry := range entries {
		out[i] = entry
		out[i].Diary = cloneDiaryInput(entry.Diary)
	}
	return out
}

func cloneDiaryInput(diary session.DiaryInput) session.DiaryInput {
	return session.DiaryInput{
		Completed:     slices.Clone(diary.Completed),
		Hypotheses:    slices.Clone(diary.Hypotheses),
		Decisions:     slices.Clone(diary.Decisions),
		TestEvidence:  slices.Clone(diary.TestEvidence),
		OpenQuestions: slices.Clone(diary.OpenQuestions),
		NextSteps:     slices.Clone(diary.NextSteps),
	}
}
