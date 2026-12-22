package redact

import (
	"encoding/json"
	"strings"
)

// TruncationSuffix is appended when a RedactedString is shortened by Truncate.
const TruncationSuffix = "..."

// RedactedString is a string value that has passed through redaction. Its
// payload is unexported so callers cannot accidentally construct one from raw,
// unscrubbed text; use (*Redactor).ScrubString for runtime input and Literal
// only for compile-time constant messages.
type RedactedString struct {
	value string
}

// ScrubString scrubs raw with the receiver's registered patterns and returns
// the result as a RedactedString. A nil receiver behaves like an empty
// redactor and returns raw unchanged.
func (r *Redactor) ScrubString(raw string) RedactedString {
	return RedactedString{value: r.Scrub(raw)}
}

// Literal wraps a compile-time static/constant message that contains no
// runtime-derived secret material.
func Literal(s string) RedactedString {
	return RedactedString{value: s}
}

// String returns the underlying scrubbed text.
func (s RedactedString) String() string {
	return s.value
}

// Len reports the byte length of the scrubbed text.
func (s RedactedString) Len() int {
	return len(s.value)
}

// IsEmpty reports whether the scrubbed text is empty.
func (s RedactedString) IsEmpty() bool {
	return s.value == ""
}

// MarshalJSON encodes the scrubbed text as a JSON string.
func (s RedactedString) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.value)
}

// Truncate shortens an already-redacted string to at most maxBytes bytes. It
// never accepts a raw string, never splits a multi-byte UTF-8 rune, and counts
// any TruncationSuffix against maxBytes. A non-positive maxBytes yields the
// empty RedactedString.
func Truncate(s RedactedString, maxBytes int) RedactedString {
	if maxBytes <= 0 {
		return Literal("")
	}
	value := strings.ToValidUTF8(s.value, "\uFFFD")
	if len(value) <= maxBytes {
		return RedactedString{value: value}
	}
	if maxBytes <= len(TruncationSuffix) {
		cut := utf8PrefixCut(value, maxBytes)
		return RedactedString{value: value[:cut]}
	}
	cut := utf8PrefixCut(value, maxBytes-len(TruncationSuffix))
	return RedactedString{value: value[:cut] + TruncationSuffix}
}

// ScrubAndTruncate scrubs the full raw string first and only then applies
// UTF-8-safe truncation, so truncation can never expose a partial secret.
func (r *Redactor) ScrubAndTruncate(raw string, maxBytes int) RedactedString {
	return Truncate(r.ScrubString(raw), maxBytes)
}

// utf8PrefixCut returns the largest byte index <= limit that does not split a
// multi-byte UTF-8 rune in a valid UTF-8 string.
func utf8PrefixCut(s string, limit int) int {
	if limit >= len(s) {
		return len(s)
	}
	if limit <= 0 {
		return 0
	}
	if s[limit]&0xC0 != 0x80 {
		return limit
	}
	cut := limit
	for k := 0; k < 3 && cut > 0 && s[cut]&0xC0 == 0x80; k++ {
		cut--
	}
	if cut > 0 && s[cut]&0xC0 == 0x80 {
		// Fail closed on malformed input rather than emit a partial rune.
		return 0
	}
	return cut
}
