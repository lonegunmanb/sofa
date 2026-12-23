package run

import (
	"sort"

	"github.com/lonegunmanb/sofa/nib/session"
)

// MergeNodeBoardTimeline returns a detached canonical node timeline combining the control-plane
// board conversation, the checkpoint timeline cursor, and actor-owned audit entries (for example
// Issue #167 writable_paths grant records exposed on NodeRunSummary.Conversation).
//
// Existing board entries keep their TimelineSeq. Actor audit entries are placed after every
// existing board entry and above checkpointCursor whenever their persisted sequence would collide
// with or precede that high-water mark; otherwise their persisted sequence is preserved. Every
// returned entry retains its persisted ID and Epoch, and input slices are never mutated.
func MergeNodeBoardTimeline(existingBoard []session.ConversationEntry, checkpointCursor uint64, actorAudit []session.ConversationEntry) []session.ConversationEntry {
	highWater := checkpointCursor
	used := make(map[uint64]struct{}, len(existingBoard))
	for i := range existingBoard {
		seq := existingBoard[i].TimelineSeq
		used[seq] = struct{}{}
		if seq > highWater {
			highWater = seq
		}
	}

	combined := make([]session.ConversationEntry, 0, len(existingBoard)+len(actorAudit))
	for i := range existingBoard {
		combined = append(combined, cloneConversationEntry(existingBoard[i]))
	}

	lastEffective := highWater
	for i := range actorAudit {
		entry := cloneConversationEntry(actorAudit[i])
		seq := entry.TimelineSeq
		if seq <= lastEffective {
			seq = lastEffective + 1
		}
		for {
			if _, taken := used[seq]; !taken {
				break
			}
			seq++
		}
		entry.TimelineSeq = seq
		used[seq] = struct{}{}
		lastEffective = seq
		combined = append(combined, entry)
	}

	sort.SliceStable(combined, func(i, j int) bool {
		return combined[i].TimelineSeq < combined[j].TimelineSeq
	})
	return combined
}

// MergeBoardTimeline projects this node summary's actor-owned audit conversation into an existing
// node board conversation and checkpoint cursor via MergeNodeBoardTimeline.
func (s NodeRunSummary) MergeBoardTimeline(existingBoard []session.ConversationEntry, checkpointCursor uint64) []session.ConversationEntry {
	return MergeNodeBoardTimeline(existingBoard, checkpointCursor, s.Conversation)
}

func cloneConversationEntry(entry session.ConversationEntry) session.ConversationEntry {
	cloned := entry
	if entry.Options != nil {
		cloned.Options = append([]string(nil), entry.Options...)
	}
	return cloned
}
