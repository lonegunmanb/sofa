package checkpoint

import (
	"encoding/json"
	"sort"
	"strings"
)

// Candidate is one lineage-scoped checkpoint blob reference considered for resume or
// force-succeed promotion. It is shared by the RunActor mutation and the server projection so
// both select the exact same checkpoint.
type Candidate struct {
	Seq     uint64
	Digest  string
	BlobKey string
}

// IsLifecycleMarker reports whether raw carries a top-level `kind` value. Structured checkpoint
// records never have one, so such a payload is a worker lifecycle marker (for example the
// cooperative pause marker), not a promotable diary.
func IsLifecycleMarker(raw []byte) bool {
	var marker struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &marker); err != nil {
		return false
	}
	return strings.TrimSpace(marker.Kind) != ""
}

// OrderedCandidates merges the current task watermark, the task checkpoint history, and any
// extra inherited/lineage-scoped references into a deterministic deduplicated list ordered
// newest-first by sequence. The watermark stays first, history is sorted descending by Seq, and
// extra candidates keep their caller-supplied order after the history.
func OrderedCandidates(watermark Candidate, history []Candidate, extra ...Candidate) []Candidate {
	capacity := len(history) + 1 + len(extra)
	out := make([]Candidate, 0, capacity)
	seen := make(map[string]struct{}, capacity)
	add := func(c Candidate) {
		digest := strings.TrimSpace(c.Digest)
		blobKey := strings.TrimSpace(c.BlobKey)
		if digest == "" || blobKey == "" {
			return
		}
		key := blobKey + "|" + digest
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, Candidate{Seq: c.Seq, Digest: digest, BlobKey: blobKey})
	}
	add(watermark)
	sorted := append([]Candidate(nil), history...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Seq > sorted[j].Seq })
	for _, c := range sorted {
		add(c)
	}
	for _, c := range extra {
		add(c)
	}
	return out
}
