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
	"unicode/utf8"
)

// Placeholder is the exact text every matched pattern is replaced with.
const Placeholder = "[redacted]"

// MaxStreamHoldbackBytes bounds how much raw input a streaming scrubber may hold to cover a
// registered pattern split across writes. Longer patterns fail closed by holding the whole chunk.
const MaxStreamHoldbackBytes = 1 << 20

// minSecretBytes drops values that are too short to be credentials: replacing a 1-3 byte value
// inside free-form log text destroys readability without protecting anything.
const minSecretBytes = 4

// Redactor applies a pre-computed set of patterns to strings.
type Redactor struct {
	replacer          *strings.Replacer
	markerReplacer    *strings.Replacer
	nonMarkerReplacer *strings.Replacer
	patterns          []string
	patternsByFirst   map[byte][]string
	// maxPatternLen is the byte length of the longest registered pattern. It bounds how many
	// trailing bytes a streaming caller must hold back before it can be sure no pattern is
	// split across the boundary.
	maxPatternLen int
}

// New builds a Redactor for the supplied secrets. It never returns nil; a secret set with no
// usable entry yields a redactor whose Scrub is an exact pass-through.
func New(secrets []string) *Redactor {
	return newWithMinBytes(secrets, minSecretBytes)
}

// NewStrict builds a Redactor that also registers accepted one- to three-byte secrets. It is
// intended for failure diagnostics that reach logs and durable state, where no accepted secret
// value may survive in plaintext. Normal log and event redaction should keep using New so short
// non-secret fragments do not destroy readability.
func NewStrict(secrets []string) *Redactor {
	return newWithMinBytes(secrets, 1)
}

func newWithMinBytes(secrets []string, minBytes int) *Redactor {
	seen := make(map[string]struct{}, len(secrets))
	for _, secret := range secrets {
		for _, pattern := range derivePatternsWithMinBytes(secret, minBytes) {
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
	return newRedactorFromPatterns(patterns)
}

func newRedactorFromPatterns(patterns []string) *Redactor {
	// strings.Replacer prefers the earlier argument when several patterns match at the same
	// position, so ordering by byte length strictly descending makes a full key always win over
	// one of its own prefixes and leaves no suffix behind.
	sort.Slice(patterns, func(i, j int) bool {
		if len(patterns[i]) != len(patterns[j]) {
			return len(patterns[i]) > len(patterns[j])
		}
		return patterns[i] < patterns[j]
	})

	allPairs := make([]string, 0, 2*len(patterns))
	var markerPatterns []string
	var nonMarkerPatterns []string
	byFirst := make(map[byte][]string)
	for _, pattern := range patterns {
		allPairs = append(allPairs, pattern, Placeholder)
		if pattern != "" {
			byFirst[pattern[0]] = append(byFirst[pattern[0]], pattern)
		}
		if strings.Contains(pattern, Placeholder) {
			markerPatterns = append(markerPatterns, pattern)
		} else {
			nonMarkerPatterns = append(nonMarkerPatterns, pattern)
		}
	}
	return &Redactor{
		replacer:          newStringReplacer(allPairs),
		markerReplacer:    newStringReplacer(markerPairs(markerPatterns)),
		nonMarkerReplacer: newStringReplacer(nonMarkerPairs(nonMarkerPatterns)),
		patterns:          patterns,
		patternsByFirst:   byFirst,
		maxPatternLen:     len(patterns[0]),
	}
}

func newStringReplacer(pairs []string) *strings.Replacer {
	if len(pairs) == 0 {
		return nil
	}
	return strings.NewReplacer(pairs...)
}

func markerPairs(patterns []string) []string {
	pairs := make([]string, 0, 2*len(patterns))
	for _, pattern := range patterns {
		pairs = append(pairs, pattern, Placeholder)
	}
	return pairs
}

func nonMarkerPairs(patterns []string) []string {
	return markerPairs(patterns)
}

// MaxPatternLen reports the byte length of the longest registered pattern. Streaming callers
// use it to derive a safe hold-back window for split-secret redaction.
func (r *Redactor) MaxPatternLen() int {
	if r == nil {
		return 0
	}
	return r.maxPatternLen
}

// Merge returns a new Redactor covering the receiver's patterns plus the patterns derived from
// extraSecrets. The receiver is left untouched so a long-lived observer redactor never grows.
func (r *Redactor) Merge(extraSecrets []string) *Redactor {
	var existing []string
	if r != nil {
		existing = r.patterns
	}
	if len(extraSecrets) == 0 {
		return r
	}
	seen := make(map[string]struct{}, len(existing)+len(extraSecrets)*4)
	for _, pattern := range existing {
		seen[pattern] = struct{}{}
	}
	for _, secret := range extraSecrets {
		for _, pattern := range derivePatternsWithMinBytes(secret, 1) {
			if pattern == "" || pattern == Placeholder {
				continue
			}
			seen[pattern] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return r
	}
	patterns := make([]string, 0, len(seen))
	for pattern := range seen {
		patterns = append(patterns, pattern)
	}
	return newRedactorFromPatterns(patterns)
}

// ScrubStreamChunk emits the largest prefix of raw that provably cannot contain the start of a
// registered pattern, so a secret split across two writes can never be flushed in cleartext.
// It returns the already-scrubbed prefix and the raw, still-unscrubbed tail that the caller must
// prepend to the next chunk.
//
// The fast path scrubs both sides of the natural cut and uses it only when the result equals
// scrubbing the whole chunk. Because replacement is context free, that equality proves no
// pattern straddles the cut. Otherwise a greedy left-to-right scan replays exactly the matching
// order strings.Replacer uses and stops at the first cut index that does not sit inside a match.
func (r *Redactor) ScrubStreamChunk(raw []byte, maxHoldback int) (string, []byte) {
	if len(raw) == 0 {
		return "", raw
	}
	if r == nil || len(r.patterns) == 0 || maxHoldback <= 0 {
		return r.Scrub(string(raw)), raw[len(raw):]
	}
	if r.maxPatternLen-1 > MaxStreamHoldbackBytes {
		return "", append([]byte(nil), raw...)
	}
	holdback := r.MaxPatternLen() - 1
	if holdback <= 0 {
		return r.Scrub(string(raw)), raw[len(raw):]
	}
	if len(raw) <= holdback {
		return "", append([]byte(nil), raw...)
	}

	cut := utf8SafeCutBefore(raw, len(raw)-holdback)
	if cut <= 0 {
		return "", append([]byte(nil), raw...)
	}

	rawStr := string(raw)
	left, right := rawStr[:cut], rawStr[cut:]
	leftScrubbed, rightScrubbed := r.Scrub(left), r.Scrub(right)
	if full := r.Scrub(rawStr); full == leftScrubbed+rightScrubbed {
		return leftScrubbed, append([]byte(nil), right...)
	}

	for idx := 0; idx < cut; idx++ {
		for _, pattern := range r.patterns {
			if idx+len(pattern) > len(rawStr) || rawStr[idx:idx+len(pattern)] != pattern {
				continue
			}
			if idx >= cut {
				return "", append([]byte(nil), raw...)
			}
			return r.Scrub(rawStr[:idx]), append([]byte(nil), raw[idx:]...)
		}
	}
	return leftScrubbed, append([]byte(nil), right...)
}

// ScrubStreamPrefix applies split-secret protection while emitting unrelated text immediately.
// It returns the scrubbed prefix of raw that cannot begin a registered pattern and retains only a
// trailing raw suffix that could still complete into one. The held suffix is bounded by
// min(MaxPatternLen()-1, maxHoldback); patterns longer than the window fall back to
// ScrubStreamChunk's fixed holdback.
func (r *Redactor) ScrubStreamPrefix(raw []byte, maxHoldback int) (string, []byte) {
	if len(raw) == 0 {
		return "", raw
	}
	if r == nil || len(r.patterns) == 0 || maxHoldback <= 0 {
		return r.Scrub(string(raw)), raw[len(raw):]
	}
	if r.maxPatternLen-1 > MaxStreamHoldbackBytes {
		return "", append([]byte(nil), raw...)
	}
	cut := r.streamPrefixCut(string(raw), false)
	return r.scrubStreamPrefix(raw, cut, r.Scrub)
}

// ScrubStrictStreamPrefix applies strict redaction across chunk boundaries while preserving
// existing Placeholder tokens and short accepted secrets split between writes.
func (r *Redactor) ScrubStrictStreamPrefix(raw []byte, maxHoldback int) (string, []byte) {
	if len(raw) == 0 {
		return "", raw
	}
	if r == nil || len(r.patterns) == 0 || maxHoldback <= 0 {
		return r.ScrubStrict(string(raw)), raw[len(raw):]
	}
	maxLen := r.maxPatternLen
	if len(Placeholder) > maxLen {
		maxLen = len(Placeholder)
	}
	if maxLen-1 > MaxStreamHoldbackBytes {
		return "", append([]byte(nil), raw...)
	}
	cut := r.streamPrefixCut(string(raw), true)
	return r.scrubStreamPrefix(raw, cut, r.ScrubStrict)
}

// ScrubStrictStreamChunk is the strict counterpart to ScrubStreamChunk.
func (r *Redactor) ScrubStrictStreamChunk(raw []byte, maxHoldback int) (string, []byte) {
	return r.ScrubStrictStreamPrefix(raw, maxHoldback)
}

func (r *Redactor) streamPrefixCut(text string, strict bool) int {
	cut := 0
	for cut < len(text) {
		next := r.streamTokenNext(text, cut, strict)
		if next < 0 {
			return cut
		}
		cut = next
	}
	return cut
}

// streamTokenNext returns the end of the longest pattern match starting at index, or -1 when the
// remaining bytes are a prefix of a longer pattern and must be held for the next chunk.
func (r *Redactor) streamTokenNext(text string, index int, strict bool) int {
	candidates := r.patternsByFirst[text[index]]
	remaining := text[index:]
	if strict {
		if next := r.streamStrictPlaceholderNext(remaining, index); next != -2 {
			return next
		}
	}
	for _, pattern := range candidates {
		if strict && strings.Contains(pattern, Placeholder) {
			continue
		}
		if len(pattern) > len(remaining) {
			if strings.HasPrefix(pattern, remaining) {
				return -1
			}
			continue
		}
		if strings.HasPrefix(remaining, pattern) {
			return index + len(pattern)
		}
	}
	return index + 1
}

func (r *Redactor) streamStrictPlaceholderNext(remaining string, index int) int {
	for _, pattern := range r.patternsByFirst[remaining[0]] {
		if !strings.Contains(pattern, Placeholder) {
			continue
		}
		if len(pattern) > len(remaining) {
			if strings.HasPrefix(pattern, remaining) {
				return -1
			}
			continue
		}
		if strings.HasPrefix(remaining, pattern) {
			return index + len(pattern)
		}
	}
	if len(remaining) < len(Placeholder) {
		if strings.HasPrefix(Placeholder, remaining) {
			return -1
		}
	} else if strings.HasPrefix(remaining, Placeholder) {
		return index + len(Placeholder)
	}
	return -2
}

func (r *Redactor) scrubStreamPrefix(raw []byte, cut int, scrub func(string) string) (string, []byte) {
	for steps := 0; steps < 3; steps++ {
		if cut <= 0 {
			return "", append([]byte(nil), raw...)
		}
		emitted := scrub(string(raw[:cut]))
		trim := invalidUTF8TailLen(emitted)
		if trim == 0 {
			return emitted, append([]byte(nil), raw[cut:]...)
		}
		if trim > cut {
			trim = cut
		}
		cut -= trim
	}
	if cut <= 0 {
		return "", append([]byte(nil), raw...)
	}
	return scrub(string(raw[:cut])), append([]byte(nil), raw[cut:]...)
}

// invalidUTF8TailLen reports how many trailing bytes of s are an incomplete or orphaned UTF-8
// sequence, bounded to a three-byte lookback so binary noise always makes forward progress.
func invalidUTF8TailLen(s string) int {
	n := len(s)
	if n == 0 || s[n-1] < utf8.RuneSelf {
		return 0
	}
	start := n - 1
	for start > 0 && n-start <= 3 && s[start]&0xC0 == 0x80 {
		start--
	}
	if s[start] < utf8.RuneSelf {
		return n - 1 - start
	}
	if s[start]&0xC0 == 0x80 {
		return min(3, n)
	}
	if utf8.FullRuneInString(s[start:]) {
		return 0
	}
	return n - start
}

// utf8SafeCutBefore lowers limit until it no longer sits inside a multi-byte rune, so the emitted
// prefix is always valid UTF-8. The lookback is bounded to three bytes — the maximum size of a
// UTF-8 continuation sequence — and only applies when the byte at the limit really is a
// continuation byte.
func utf8SafeCutBefore(b []byte, limit int) int {
	if limit >= len(b) {
		return len(b)
	}
	if limit <= 0 {
		return 0
	}
	if b[limit]&0xC0 != 0x80 {
		return limit
	}
	for k := 1; k <= 3 && limit-k >= 0; k++ {
		if b[limit-k]&0xC0 != 0x80 {
			if utf8.FullRune(b[limit-k : limit]) {
				return limit
			}
			return limit - k
		}
	}
	return limit
}

// Scrub replaces every known secret pattern in s. A nil receiver and an empty pattern set
// return s unchanged.
func (r *Redactor) Scrub(s string) string {
	if r == nil || r.replacer == nil || s == "" {
		return s
	}
	return r.replacer.Replace(s)
}

// ScrubStrict replaces every registered pattern while preserving existing Placeholder tokens.
// Preserving placeholders keeps repeated strict scrubbing idempotent even when an accepted short
// secret is a substring of the placeholder text.
func (r *Redactor) ScrubStrict(s string) string {
	if r == nil || s == "" {
		return s
	}
	if r.markerReplacer != nil {
		s = r.markerReplacer.Replace(s)
	}
	if r.nonMarkerReplacer == nil {
		return s
	}
	if !strings.Contains(s, Placeholder) {
		return r.nonMarkerReplacer.Replace(s)
	}
	parts := strings.Split(s, Placeholder)
	for index, part := range parts {
		if part != "" {
			parts[index] = r.nonMarkerReplacer.Replace(part)
		}
	}
	return strings.Join(parts, Placeholder)
}

// derivePatterns returns the raw secret plus every encoding shape the rest of the repository is
// known to emit for it.
func derivePatterns(secret string) []string {
	return derivePatternsWithMinBytes(secret, minSecretBytes)
}

func derivePatternsWithMinBytes(secret string, minBytes int) []string {
	if minBytes < 1 {
		minBytes = 1
	}
	if strings.TrimSpace(secret) == "" || len(secret) < minBytes {
		return nil
	}
	patterns := []string{secret}
	if isMultiline(secret) {
		return append(patterns, multilinePatterns(secret, minBytes)...)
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
	patterns = append(patterns, jsonEscapedSingleLineVariants(secret)...)
	return patterns
}

func isMultiline(secret string) bool {
	return strings.ContainsAny(secret, "\n\r")
}

func multilinePatterns(secret string, minBytes int) []string {
	normalized := strings.ReplaceAll(strings.ReplaceAll(secret, "\r\n", "\n"), "\r", "\n")
	// Both line endings are registered literally, so a key pasted verbatim with either ending is
	// replaced whole instead of line by line.
	patterns := []string{normalized, strings.ReplaceAll(normalized, "\n", "\r\n")}
	// The JSON-escaped form of a CRLF key keeps literal `\r\n` separators, while the escaped
	// form of the LF-normalized key uses `\n`; both must be registered so a whole escaped key
	// collapses to one placeholder instead of leaving the separators and markers behind.
	for _, candidate := range []string{normalized, secret} {
		patterns = append(patterns, jsonEscapedSingleLineVariants(candidate)...)
	}
	for _, line := range strings.Split(normalized, "\n") {
		line = strings.TrimSpace(line)
		if len(line) < minBytes || isPEMHeader(line) {
			continue
		}
		patterns = append(patterns, line)
	}
	return patterns
}

func jsonEscapedSingleLineVariants(s string) []string {
	var variants []string
	for _, escapeHTML := range []bool{true, false} {
		encoded := jsonEscapedSingleLineWithHTML(s, escapeHTML)
		if encoded == "" || encoded == s {
			continue
		}
		if len(variants) > 0 && variants[0] == encoded {
			continue
		}
		variants = append(variants, encoded)
	}
	return variants
}

func jsonEscapedSingleLineWithHTML(s string, escapeHTML bool) string {
	var buf strings.Builder
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(escapeHTML)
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
