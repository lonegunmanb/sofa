// Package redact replaces a fixed set of known secret values — and the encodings of those
// values that other packages in this repository produce — with a single placeholder. It is a
// known-secret allow-list scrub, never a heuristic secret detector.
package redact

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
)

// Placeholder is the exact text every matched pattern is replaced with.
const Placeholder = "[redacted]"

// minSecretBytes drops values that are too short to be credentials: replacing a 1-3 byte value
// inside free-form log text destroys readability without protecting anything.
const minSecretBytes = 4

// Redactor applies a pre-computed set of patterns to strings.
type Redactor struct {
	replacer *strings.Replacer
}

// New builds a Redactor for the supplied secrets. It never returns nil; a secret set with no
// usable entry yields a redactor whose Scrub is an exact pass-through.
func New(secrets []string) *Redactor {
	seen := make(map[string]struct{}, len(secrets))
	for _, secret := range secrets {
		for _, pattern := range derivePatterns(secret) {
			if pattern == "" || pattern == Placeholder {
				continue
			}
			seen[pattern] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return &Redactor{}
	}

	patterns := make([]string, 0, len(seen))
	for pattern := range seen {
		patterns = append(patterns, pattern)
	}
	// strings.Replacer prefers the earlier argument when several patterns match at the same
	// position, so ordering by byte length strictly descending makes a full key always win over
	// one of its own prefixes and leaves no suffix behind.
	sort.Slice(patterns, func(i, j int) bool {
		if len(patterns[i]) != len(patterns[j]) {
			return len(patterns[i]) > len(patterns[j])
		}
		return patterns[i] < patterns[j]
	})

	pairs := make([]string, 0, 2*len(patterns))
	for _, pattern := range patterns {
		pairs = append(pairs, pattern, Placeholder)
	}
	return &Redactor{replacer: strings.NewReplacer(pairs...)}
}

// Scrub replaces every known secret pattern in s. A nil receiver and an empty pattern set
// return s unchanged.
func (r *Redactor) Scrub(s string) string {
	if r == nil || r.replacer == nil || s == "" {
		return s
	}
	return r.replacer.Replace(s)
}

// derivePatterns returns the raw secret plus every encoding shape the rest of the repository is
// known to emit for it.
func derivePatterns(secret string) []string {
	if strings.TrimSpace(secret) == "" || len(secret) < minSecretBytes {
		return nil
	}
	patterns := []string{secret}
	if isMultiline(secret) {
		return append(patterns, multilinePatterns(secret)...)
	}
	for _, shape := range []string{
		"x-access-token:" + secret,
		"oauth2:" + secret,
		":" + secret,
		secret + ":",
	} {
		patterns = append(patterns, base64.StdEncoding.EncodeToString([]byte(shape)))
	}
	if encoded := url.QueryEscape(secret); encoded != secret {
		patterns = append(patterns, encoded)
	}
	if encoded := url.PathEscape(secret); encoded != secret {
		patterns = append(patterns, encoded)
	}
	return patterns
}

func isMultiline(secret string) bool {
	return strings.ContainsAny(secret, "\n\r")
}

func multilinePatterns(secret string) []string {
	normalized := strings.ReplaceAll(strings.ReplaceAll(secret, "\r\n", "\n"), "\r", "\n")
	// Both line endings are registered literally, so a key pasted verbatim with either ending is
	// replaced whole instead of line by line.
	patterns := []string{normalized, strings.ReplaceAll(normalized, "\n", "\r\n")}
	// The JSON-escaped form of a CRLF key keeps literal `\r\n` separators, while the escaped
	// form of the LF-normalized key uses `\n`; both must be registered so a whole escaped key
	// collapses to one placeholder instead of leaving the separators and markers behind.
	for _, candidate := range []string{normalized, secret} {
		escaped := jsonEscapedSingleLine(candidate)
		if escaped == "" {
			continue
		}
		patterns = append(patterns, escaped)
	}
	for _, line := range strings.Split(normalized, "\n") {
		line = strings.TrimSpace(line)
		if len(line) < minSecretBytes || isPEMHeader(line) {
			continue
		}
		patterns = append(patterns, line)
	}
	return patterns
}

// jsonEscapedSingleLine renders s the way a JSON or single-line log message carries a
// multi-line value, so the literal two-character `\n` sequences match too.
func jsonEscapedSingleLine(s string) string {
	var buf strings.Builder
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(s); err != nil {
		return ""
	}
	encoded := strings.TrimSuffix(buf.String(), "\n")
	if len(encoded) < 2 {
		return ""
	}
	return encoded[1 : len(encoded)-1]
}

// isPEMHeader reports whether a line must never become a pattern: the BEGIN/END markers stay
// readable for the operator, and PEM metadata lines (Proc-Type:, DEK-Info:) are not secret
// material and would redact unrelated log text.
func isPEMHeader(line string) bool {
	return strings.HasPrefix(line, "-----BEGIN") ||
		strings.HasPrefix(line, "-----END") ||
		strings.Contains(line, ":")
}
