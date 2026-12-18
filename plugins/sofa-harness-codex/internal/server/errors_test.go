package server

import (
	"strings"
	"testing"
	"unicode/utf8"

	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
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

func TestErrorDetailSanitizesInvalidUTF8(t *testing.T) {
	detail := errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "open %s", "/home/\xff\xfe/codex")
	if detail == nil {
		t.Fatal("errorDetail returned nil")
	}
	if !utf8.ValidString(detail.GetMessage()) {
		t.Fatalf("errorDetail produced invalid UTF-8: %q", detail.GetMessage())
	}
	if !strings.Contains(detail.GetMessage(), "open ") || !strings.Contains(detail.GetMessage(), "\uFFFD") {
		t.Fatalf("errorDetail message = %q, want sanitized open path", detail.GetMessage())
	}
	if detail.GetCategory() != harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL {
		t.Fatalf("errorDetail category = %v", detail.GetCategory())
	}
	if detail.GetHttpStatusCode() != 500 {
		t.Fatalf("errorDetail status = %d", detail.GetHttpStatusCode())
	}
}
