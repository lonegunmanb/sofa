package runner

import (
	"strings"

	"github.com/lonegunmanb/sofa/internal/sandbox"
)

// hostChildReservedEnvKeys are the exact, case-insensitive reserved verifier
// keys removed from host and sidecar subprocess environments at the launch
// boundary. The documented host environment contract relies on exact
// exclusions, so unrelated ambient credentials such as GH_TOKEN and
// GOOGLE_APPLICATION_CREDENTIALS remain inherited.
var hostChildReservedEnvKeys = map[string]struct{}{
	"NIB_CONFORMANCE_TOKEN":   {},
	"NIB_CONFORMANCE_API_KEY": {},
	"NIB_CONFORMANCE_SECRET":  {},
}

// SanitizeHostChildBaseEnv applies the sofa host policy and removes ambient
// conformance verifier secrets before launching a host subprocess.
func SanitizeHostChildBaseEnv(environ []string) []string {
	sanitized := sandbox.SanitizeSofaHostBaseEnv(environ)
	out := make([]string, 0, len(sanitized))
	for _, entry := range sanitized {
		key, _, hasValue := strings.Cut(entry, "=")
		if hasValue && isHostChildReservedEnvKey(key) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func isHostChildReservedEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	_, reserved := hostChildReservedEnvKeys[upper]
	return reserved
}
