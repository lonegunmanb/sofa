package verify

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

const processMarkerEnvKey = "SOFA_VERIFY_PROCESS_TOKEN"

var processMarkerSequence atomic.Uint64

// withProcessMarkerEnv stamps every launched plugin process and its
// descendants with a unique token. Cleanup scans surviving processes for this
// token so wrapper-spawned workers remain owned even after their launcher
// exits or they create a new session/process group.
func withProcessMarkerEnv(env []string) []string {
	token := fmt.Sprintf("sofa-verify-%d-%d-%d", os.Getpid(), processMarkerSequence.Add(1), time.Now().UnixNano())
	prefix := processMarkerEnvKey + "="
	merged := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			if !replaced {
				merged = append(merged, prefix+token)
				replaced = true
			}
			continue
		}
		merged = append(merged, entry)
	}
	if !replaced {
		merged = append(merged, prefix+token)
	}
	return merged
}

func processMarkerFromEnv(env []string) string {
	prefix := processMarkerEnvKey + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	return ""
}
