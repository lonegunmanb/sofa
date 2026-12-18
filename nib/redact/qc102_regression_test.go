package redact_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQC102ScrubStrictRedactsSecretContainingLiteralPlaceholder(t *testing.T) {
	t.Parallel()

	const secret = "prefix[redacted]suffix"
	r := redact.NewStrict([]string{secret})
	out := r.ScrubStrict("before " + secret + " after")
	assert.NotContains(t, out, secret)
	assert.NotContains(t, out, "prefix")
	assert.NotContains(t, out, "suffix")
	assert.Equal(t, "before "+redact.Placeholder+" after", out)
	assert.Equal(t, out, r.ScrubStrict(out), "strict scrubbing must remain idempotent")
}

func TestQC102MultilineSecretRedactsBothJSONEncoders(t *testing.T) {
	t.Parallel()

	const secret = "line1<tag>&\"\nline2>secret"
	r := redact.New([]string{secret})
	for _, escapeHTML := range []bool{true, false} {
		var buf bytes.Buffer
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(escapeHTML)
		require.NoError(t, encoder.Encode(secret))
		encoded := strings.TrimSpace(buf.String())
		assert.Equal(t, `"`+redact.Placeholder+`"`, r.Scrub(encoded), "escapeHTML=%v", escapeHTML)
	}
}

func TestQC102StrictStreamHandlesShortAndMarkerContainingSecrets(t *testing.T) {
	t.Parallel()

	const markerSecret = "tok[redacted]tail"
	r := redact.NewStrict([]string{"q9z", markerSecret})

	emitted, held := r.ScrubStrictStreamPrefix([]byte("prefix q"), 8192)
	assert.Equal(t, "prefix ", emitted)
	assert.Equal(t, "q", string(held))

	emitted, held = r.ScrubStrictStreamPrefix(append(held, []byte("9z suffix [redacted] "+markerSecret+" end\n")...), 8192)
	assert.Equal(t, redact.Placeholder+" suffix "+redact.Placeholder+" "+redact.Placeholder+" end\n", emitted)
	assert.Empty(t, held)
}
