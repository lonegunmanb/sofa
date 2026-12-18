package server

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncatePreservesValidUTF8(t *testing.T) {
	// Place a 3-byte en-dash ("–", \xe2\x80\x93) straddling the byte limit.
	input := strings.Repeat("a", 10) + "–" + "QC-015"
	for limit := 10; limit <= 14; limit++ {
		got := truncate(input, limit)
		if !utf8.ValidString(got) {
			t.Fatalf("truncate(limit=%d) produced invalid UTF-8: %q", limit, got)
		}
		if !strings.HasSuffix(got, "... (truncated)") {
			t.Fatalf("truncate(limit=%d) = %q, want truncation suffix", limit, got)
		}
	}

	// Invalid raw bytes must also be sanitized so gRPC proto3 string marshaling never fails.
	rawInvalid := "prefix\xff\xfe"
	if got := truncate(rawInvalid, 64); !utf8.ValidString(got) {
		t.Fatalf("truncate(invalid) produced invalid UTF-8: %q", got)
	}
}
