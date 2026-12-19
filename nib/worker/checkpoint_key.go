package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"strings"
)

// checkpointBlobKey builds the canonical task-scoped checkpoint object key.
func checkpointBlobKey(runID, nodeAddr string, epoch, seq uint64) string {
	return "runs/" + sanitizeCheckpointRunSegment(runID) +
		"/checkpoints/" + sanitizeCheckpointNodeSegment(nodeAddr) +
		"/seq-" + leftPad6(seq) + "-e" + formatUint(epoch) + "-artifacts.zip"
}

func leftPad6(v uint64) string {
	const digits = "00000000000000000000"
	s := formatUint(v)
	if len(s) >= 6 {
		return s
	}
	return digits[:6-len(s)] + s
}

func formatUint(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func sanitizeCheckpointRunSegment(runID string) string {
	var b strings.Builder
	for _, r := range runID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
			continue
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "run"
	}
	return out
}

func sanitizeCheckpointNodeSegment(nodeAddr string) string {
	var b strings.Builder
	for _, r := range nodeAddr {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
			continue
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "_") {
			b.WriteByte('_')
		}
	}
	prefix := strings.Trim(b.String(), "_-")
	if prefix == "" {
		prefix = "node"
	}
	if len(prefix) > 64 {
		prefix = strings.TrimRight(prefix[:64], "_-")
		if prefix == "" {
			prefix = "node"
		}
	}
	sum := sha256.Sum256([]byte(nodeAddr))
	return prefix + "_" + hex.EncodeToString(sum[:4])
}

func isSofaNodeAssignment(assign executor.AssignedTask) bool {
	return assign.Spec.Owner.Namespace == "sofa" && assign.Spec.Owner.Kind == "sofa.node"
}
