package server

import (
	"regexp"
	"sort"
	"strings"
)

// redactedValue is the placeholder substituted for credentials in tool
// observability text before it crosses the harness boundary.
const redactedValue = "[REDACTED]"

// maxEventFieldBytes bounds plain-text outbound SessionEvent fields at the
// TurnForwarder choke point after secrets have been scrubbed.
const maxEventFieldBytes = 8192

// credentialShapePatterns mirror the official harness plugins' token shapes.
// They are deliberately credential-shaped, never generic word matching, so
// ordinary command output stays readable.
var credentialShapePatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-ant-[A-Za-z0-9_\-]{8,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9_\-]{16,}`),
	regexp.MustCompile(`ghp_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{16,}`),
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=\-]{8,}`),
}

// secretScrubber removes registered provider secrets and credential-shaped
// tokens from text that codex reports back to the host. A nil scrubber is a
// harmless pass-through so tests and legacy sessions never need a guard.
type secretScrubber struct {
	literals []string
}

// newSecretScrubber builds a scrubber for the supplied literal secrets. Values
// shorter than eight bytes are ignored because replacing them would destroy
// readability without protecting a credential.
func newSecretScrubber(secrets []string) *secretScrubber {
	seen := map[string]struct{}{}
	for _, secret := range secrets {
		for _, candidate := range scrubLiteralCandidates(secret) {
			if len(candidate) < 8 {
				continue
			}
			seen[candidate] = struct{}{}
		}
	}
	literals := make([]string, 0, len(seen))
	for literal := range seen {
		literals = append(literals, literal)
	}
	// Longest first so a short registered secret can never split a longer one.
	sort.Slice(literals, func(i, j int) bool {
		if len(literals[i]) != len(literals[j]) {
			return len(literals[i]) > len(literals[j])
		}
		return literals[i] < literals[j]
	})
	return &secretScrubber{literals: literals}
}

// scrubLiteralCandidates keeps the raw value and, for an Authorization-style
// bearer value, the bare token after the scheme as well.
func scrubLiteralCandidates(secret string) []string {
	trimmed := strings.TrimSpace(secret)
	if trimmed == "" {
		return nil
	}
	out := []string{trimmed}
	if len(trimmed) > len("Bearer ") && strings.EqualFold(trimmed[:len("Bearer ")], "Bearer ") {
		if token := strings.TrimSpace(trimmed[len("Bearer "):]); token != "" {
			out = append(out, token)
		}
	}
	return out
}

// Scrub replaces every registered literal and credential-shaped token.
func (s *secretScrubber) Scrub(text string) string {
	if s == nil || text == "" {
		return text
	}
	out := text
	for _, literal := range s.literals {
		if strings.Contains(out, literal) {
			out = strings.ReplaceAll(out, literal, redactedValue)
		}
	}
	for _, pattern := range credentialShapePatterns {
		out = pattern.ReplaceAllString(out, redactedValue)
	}
	return out
}

// scrubText and scrubBytes keep callers nil-safe and centralise the placeholder
// contract for every observable codex field.
func (s *session) scrubText(text string) string {
	if s == nil || s.scrubber == nil {
		return text
	}
	return s.scrubber.Scrub(text)
}

func (s *session) scrubBytes(raw []byte) []byte {
	if len(raw) == 0 || s == nil || s.scrubber == nil {
		return raw
	}
	return []byte(s.scrubber.Scrub(string(raw)))
}
