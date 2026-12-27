package checkpoint

import (
	"encoding/json"
	"strings"
)

// GatekeeperMarkerSuffix is appended to a checkpoint blob key to address the sidecar blob
// recording that the gatekeeper verified that exact checkpoint artifact. Keeping the marker
// beside the checkpoint (instead of mutating it) preserves the task checkpoint digest.
const GatekeeperMarkerSuffix = ".gatekeeper"

// GatekeeperVerification binds a gatekeeper pass to one immutable checkpoint artifact and to the
// exact Git tree object the gatekeeper actually tested.
type GatekeeperVerification struct {
	Version       int    `json:"version"`
	Verified      bool   `json:"verified"`
	CheckpointSeq uint64 `json:"checkpoint_seq"`
	CheckpointSHA string `json:"checkpoint_sha"`
	TreeSHA       string `json:"tree_sha,omitempty"`
	Epoch         uint64 `json:"epoch,omitempty"`
}

// GatekeeperMarkerKey returns the sidecar marker key for checkpointBlobKey.
func GatekeeperMarkerKey(checkpointBlobKey string) string {
	return strings.TrimSpace(checkpointBlobKey) + GatekeeperMarkerSuffix
}

// EncodeGatekeeperVerification serializes a verified gatekeeper marker.
func EncodeGatekeeperVerification(v GatekeeperVerification) ([]byte, error) {
	if v.Version == 0 {
		v.Version = 1
	}
	return json.Marshal(v)
}

// DecodeGatekeeperVerification parses a marker and reports false for malformed or unverified data.
func DecodeGatekeeperVerification(raw []byte) (GatekeeperVerification, bool) {
	var v GatekeeperVerification
	if err := json.Unmarshal(raw, &v); err != nil {
		return GatekeeperVerification{}, false
	}
	if v.Version != 1 || !v.Verified || v.CheckpointSeq == 0 {
		return GatekeeperVerification{}, false
	}
	if !isValidLowerHexSHA(v.TreeSHA) {
		return GatekeeperVerification{}, false
	}
	return v, true
}

// isValidLowerHexSHA reports whether sha is an exact 40-character (SHA-1) or 64-character
// (SHA-256) lowercase hex Git object hash.
func isValidLowerHexSHA(sha string) bool {
	trimmed := strings.TrimSpace(sha)
	if len(trimmed) != 40 && len(trimmed) != 64 {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// GatekeeperVerificationMatches reports whether raw is a verified marker for (seq, sha) that also
// records the exact tested Git tree object.
func GatekeeperVerificationMatches(raw []byte, seq uint64, sha string) bool {
	v, ok := DecodeGatekeeperVerification(raw)
	if !ok || v.CheckpointSeq != seq {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(v.CheckpointSHA), strings.TrimSpace(sha))
}
