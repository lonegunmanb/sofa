package redact_test

import (
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQC105StreamHoldbackCoversPatternsLargerThanWindow(t *testing.T) {
	t.Parallel()

	secret := "HEAD-" + strings.Repeat("A", 10000) + "-TAIL"
	require.Greater(t, len(secret), 8192)

	run := func(r *redact.Redactor, strict bool) string {
		var out strings.Builder
		var pending []byte
		for offset := 0; offset < len(secret); offset += 997 {
			end := offset + 997
			if end > len(secret) {
				end = len(secret)
			}
			pending = append(pending, secret[offset:end]...)
			var emitted string
			var rest []byte
			if strict {
				emitted, rest = r.ScrubStrictStreamPrefix(pending, 8192)
			} else {
				emitted, rest = r.ScrubStreamPrefix(pending, 8192)
			}
			out.WriteString(emitted)
			pending = append([]byte(nil), rest...)
		}
		if strict {
			out.WriteString(r.ScrubStrict(string(pending)))
		} else {
			out.WriteString(r.Scrub(string(pending)))
		}
		return out.String()
	}

	for _, tc := range []struct {
		name   string
		r      *redact.Redactor
		strict bool
	}{
		{name: "strict", r: redact.NewStrict([]string{secret}), strict: true},
		{name: "normal", r: redact.New([]string{secret}), strict: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := run(tc.r, tc.strict)
			assert.NotContains(t, got, "HEAD-")
			assert.NotContains(t, got, "-TAIL")
			assert.NotContains(t, got, strings.Repeat("A", 64))
			assert.Contains(t, got, redact.Placeholder)
		})
	}
}
