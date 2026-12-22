package checkpoint

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

var commitSHALowerPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// Candidate is one lineage-scoped checkpoint blob reference considered for resume or
// force-succeed promotion. It is shared by the RunActor mutation and the server projection so
// both select the exact same checkpoint.
type Candidate struct {
	Seq     uint64
	Digest  string
	BlobKey string
}

// IsValidCommitSHA reports whether sha is an exact 40-character (SHA-1) or 64-character
// (SHA-256) lowercase hex Git commit hash.
func IsValidCommitSHA(sha string) bool {
	return commitSHALowerPattern.MatchString(strings.TrimSpace(sha))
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

// ValidatePromotableRecord checks that record is a completed checkpoint with a valid commit SHA
// and returns that SHA. It is the single promotion validation shared by the RunActor mutation
// and the server projection.
func ValidatePromotableRecord(record CheckpointRecord) (commitSHA, cause string, ok bool) {
	if record.Seq == 0 {
		return "", "checkpoint record has no sequence", false
	}
	if record.Status != StatusComplete {
		return "", "checkpoint record is not a completed checkpoint", false
	}
	sha := strings.TrimSpace(record.CommitSHA)
	if sha == "" {
		sha = strings.TrimSpace(record.FinalSHA)
	}
	if !IsValidCommitSHA(sha) {
		return "", "checkpoint record has no valid commit sha", false
	}
	return sha, "", true
}
