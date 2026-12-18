package redact_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlaceholder(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "[redacted]", redact.Placeholder)
}

func TestScrubNilAndEmpty(t *testing.T) {
	t.Parallel()

	for _, r := range []*redact.Redactor{redact.New(nil), redact.New([]string{}), redact.New([]string{"   ", "\n\t", ""})} {
		require.NotNil(t, r)
		assert.Equal(t, "unchanged text", r.Scrub("unchanged text"))
		assert.Equal(t, "", r.Scrub(""))
	}

	var nilRedactor *redact.Redactor
	assert.Equal(t, "still here", nilRedactor.Scrub("still here"))
	assert.Equal(t, "", nilRedactor.Scrub(""))
}

func TestScrubShortSecretsUntouched(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"yes", "1", "dev"})
	assert.Equal(t, "yes please, dev 1", r.Scrub("yes please, dev 1"))
}

func TestScrubStrictRedactsShortSecretsAndPreservesPlaceholders(t *testing.T) {
	t.Parallel()

	r := redact.NewStrict([]string{"q", "z9", "x7k"})
	out := r.ScrubStrict("values: q z9 x7k")
	assert.NotContains(t, out, "q")
	assert.NotContains(t, out, "z9")
	assert.NotContains(t, out, "x7k")
	assert.Equal(t, "values: "+redact.Placeholder+" "+redact.Placeholder+" "+redact.Placeholder,
		out)
	assert.Equal(t, out, r.ScrubStrict(out), "placeholder tokens must survive repeated strict scrubbing")

	// A one-byte secret that is a substring of the placeholder itself must still be idempotent.
	single := redact.NewStrict([]string{"a"})
	scrubbed := single.ScrubStrict("a ok")
	assert.Equal(t, redact.Placeholder+" ok", scrubbed)
	assert.Equal(t, scrubbed, single.ScrubStrict(scrubbed))
}

func TestScrubRedactsJSONEscapedSingleLineSecrets(t *testing.T) {
	t.Parallel()

	const shortSecret = `q"`
	encoded, err := json.Marshal(map[string]string{"error": "failed " + shortSecret})
	require.NoError(t, err)
	require.Contains(t, string(encoded), `q\"`)

	strict := redact.NewStrict([]string{shortSecret})
	scrubbed := strict.ScrubStrict(string(encoded))
	assert.NotContains(t, scrubbed, `q\"`)
	var decoded map[string]string
	require.NoError(t, json.Unmarshal([]byte(scrubbed), &decoded))
	assert.Equal(t, "failed "+redact.Placeholder, decoded["error"])

	const longSecret = `ab"cd`
	longEncoded, err := json.Marshal(map[string]string{"error": longSecret})
	require.NoError(t, err)
	assert.Equal(t, `{"error":"`+redact.Placeholder+`"}`, redact.New([]string{longSecret}).Scrub(string(longEncoded)))

	const htmlSecret = `q<`
	htmlEncoded, err := json.Marshal(map[string]string{"error": "failed " + htmlSecret})
	require.NoError(t, err)
	require.Contains(t, string(htmlEncoded), `q\u003c`)
	assert.Equal(t, `{"error":"failed `+redact.Placeholder+`"}`, redact.NewStrict([]string{htmlSecret}).ScrubStrict(string(htmlEncoded)))
}

func TestScrubOverlappingKeepsNoSuffix(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"sk-abc", "sk-abcdef1234"})
	out := r.Scrub("key=sk-abcdef1234 done")
	assert.Equal(t, "key=[redacted] done", out)
	assert.NotContains(t, out, "def1234", "the tail of the longer key must never leak")
	assert.Equal(t, 1, strings.Count(out, redact.Placeholder), "the full key must be replaced exactly once")
}

func TestScrubOverlappingReverseInputOrder(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"sk-abcdef1234", "sk-abc"})
	assert.Equal(t, "key=[redacted]", r.Scrub("key=sk-abcdef1234"))
}

func TestScrubPrefixOnly(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"sk-abc", "sk-abcdef1234"})
	assert.Equal(t, "token=[redacted]", r.Scrub("token=sk-abc"))
}

func TestScrubDeduplicatesPatterns(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"ghp_dupvalue", "ghp_dupvalue", "ghp_dupvalue"})
	assert.Equal(t, "x [redacted] y", r.Scrub("x ghp_dupvalue y"))
}

func TestScrubGitBasicBase64(t *testing.T) {
	t.Parallel()

	const secret = "ghp_abcdefghijklmnop1234567890"
	r := redact.New([]string{secret})

	for _, plain := range []string{
		"x-access-token:" + secret,
		"oauth2:" + secret,
		":" + secret,
		secret + ":",
	} {
		encoded := base64.StdEncoding.EncodeToString([]byte(plain))
		out := r.Scrub("Authorization: Basic " + encoded)
		assert.Equal(t, "Authorization: Basic [redacted]", out, "encoding of %q must be redacted", plain)
	}
}

func TestScrubURLEscaped(t *testing.T) {
	t.Parallel()

	const secret = "p@ss w/ord+123"
	require.NotEqual(t, secret, url.QueryEscape(secret))
	require.NotEqual(t, secret, url.PathEscape(secret))

	r := redact.New([]string{secret})
	assert.Equal(t, "https://x/[redacted]", r.Scrub("https://x/"+url.QueryEscape(secret)))
	assert.Equal(t, "https://x/[redacted]", r.Scrub("https://x/"+url.PathEscape(secret)))
	assert.Equal(t, "token=[redacted]", r.Scrub("token="+secret))
}

func TestScrubPlaceholderNotRegistered(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{redact.Placeholder})
	assert.Equal(t, "x [redacted] y", r.Scrub("x [redacted] y"))
}

// openSSHKey is a synthetic (non-functional) OpenSSH private key used to exercise multi-line
// redaction of whole text, CRLF, JSON-escaped and per-line forms.
const openSSHKey = `-----BEGIN OPENSSH PRIVATE KEY-----
b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAABlwAAAAdzc2gtcn
NhAAAAAwEAAQAAAYEAuK1vT3N0YXJ0b2ZrZXltYXRlcmlhbGxpbmUx
dE9GYWtlS2V5TWF0ZXJpYWxMaW5lVHdvVGhhdElzTG9uZ0Vub3VnaFRvQmVSZWRhY3Rl
-----END OPENSSH PRIVATE KEY-----`

func TestScrubMultilineWholeCRLFAndEscaped(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{openSSHKey})

	assert.Equal(t, redact.Placeholder, r.Scrub(openSSHKey))
	assert.Equal(t, redact.Placeholder, r.Scrub(strings.ReplaceAll(openSSHKey, "\n", "\r\n")))

	raw, err := json.Marshal(openSSHKey)
	require.NoError(t, err)
	escaped := strings.TrimSuffix(string(raw), "\n")
	escaped = escaped[1 : len(escaped)-1]
	require.Contains(t, escaped, `\n`)
	assert.Equal(t, redact.Placeholder, r.Scrub(escaped))
}

func TestScrubMultilineBodyLinesAndMarkers(t *testing.T) {
	t.Parallel()

	const (
		line1 = "b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAABlwAAAAdzc2gtcn"
		line2 = "dE9GYWtlS2V5TWF0ZXJpYWxMaW5lVHdvVGhhdElzTG9uZ0Vub3VnaFRvQmVSZWRhY3Rl"
	)
	key := "-----BEGIN OPENSSH PRIVATE KEY-----\n" + line1 + "\n" + line2 + "\n-----END OPENSSH PRIVATE KEY-----"
	r := redact.New([]string{key})

	assert.Equal(t, redact.Placeholder, r.Scrub(line1))
	assert.Equal(t, redact.Placeholder, r.Scrub(line2))

	// A marker followed by a single body line is not the whole key, so only the body is scrubbed.
	assert.Equal(t, "-----BEGIN OPENSSH PRIVATE KEY-----\n"+redact.Placeholder,
		r.Scrub("-----BEGIN OPENSSH PRIVATE KEY-----\n"+line1))
}

func TestScrubSkipsPEMHeaders(t *testing.T) {
	t.Parallel()

	const body = "dGhpcy1pcy1hLWZha2UtYm9keS1saW5lLXdpdGgtZW5vdWdoLWxlbmd0aA=="
	key := "-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-256-CBC,0123456789ABCDEF\n\n" + body + "\n-----END RSA PRIVATE KEY-----"
	r := redact.New([]string{key})

	assert.Equal(t, redact.Placeholder, r.Scrub(body))

	// PEM header lines are never registered, so text that only carries them is untouched.
	assert.Equal(t, "Proc-Type: 4,ENCRYPTED", r.Scrub("Proc-Type: 4,ENCRYPTED"))
}

// TestScrubMultilineJSONEscapedCRLF is the exact-output guard for a key supplied with CRLF line
// endings: its JSON-escaped form keeps literal `\r\n` separators, so the whole escaped key must
// still collapse to one placeholder instead of leaving the separators and markers behind.
func TestScrubMultilineJSONEscapedCRLF(t *testing.T) {
	t.Parallel()

	crlfKey := strings.ReplaceAll(openSSHKey, "\n", "\r\n")
	r := redact.New([]string{crlfKey})

	raw, err := json.Marshal(crlfKey)
	require.NoError(t, err)
	escaped := strings.TrimSuffix(string(raw), "\n")
	escaped = escaped[1 : len(escaped)-1]
	require.Contains(t, escaped, `\r\n`, "the fixture must exercise JSON-escaped CRLF separators")

	assert.Equal(t, redact.Placeholder, r.Scrub(escaped),
		"the JSON-escaped CRLF key must collapse to a single placeholder")
}

// TestScrubMultilineJSONEscapedLFUnchanged pins the pre-existing LF behavior so registering the
// CRLF form cannot regress it.
func TestScrubMultilineJSONEscapedLFUnchanged(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{openSSHKey})

	raw, err := json.Marshal(openSSHKey)
	require.NoError(t, err)
	escaped := strings.TrimSuffix(string(raw), "\n")
	escaped = escaped[1 : len(escaped)-1]
	require.NotContains(t, escaped, `\r\n`)

	assert.Equal(t, redact.Placeholder, r.Scrub(escaped))
}

func TestMaxPatternLenReportsLongestDerivedPattern(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"tok-abcdefgh"})
	assert.GreaterOrEqual(t, r.MaxPatternLen(), len("tok-abcdefgh"))

	var nilRedactor *redact.Redactor
	assert.Equal(t, 0, nilRedactor.MaxPatternLen())
	assert.Equal(t, 0, redact.New(nil).MaxPatternLen())
}

func TestMergeKeepsExistingPatternsAndIsImmutable(t *testing.T) {
	t.Parallel()

	base := redact.New([]string{"first-secret"})
	merged := base.Merge([]string{"second-secret"})

	require.NotNil(t, merged)
	assert.Equal(t, "[redacted] [redacted]", merged.Scrub("first-secret second-secret"))
	assert.Equal(t, "second-secret", base.Scrub("second-secret"))
	assert.GreaterOrEqual(t, merged.MaxPatternLen(), len("second-secret"))

	assert.Same(t, base, base.Merge(nil))
	assert.NotNil(t, (*redact.Redactor)(nil).Merge([]string{"only-secret"}))
	assert.Equal(t, "[redacted]", (*redact.Redactor)(nil).Merge([]string{"only-secret"}).Scrub("only-secret"))
}

func TestScrubStreamChunkHoldsBackPartialSecret(t *testing.T) {
	t.Parallel()

	// A long companion pattern widens the hold-back window beyond the real secret, which is the
	// realistic shape: a stream of short writes must never flush the secret before it is whole.
	secret := "sk-live-0123456789abcdef"
	r := redact.New([]string{strings.Repeat("dummy-token-", 8), secret})
	require.Greater(t, r.MaxPatternLen(), len(secret))

	stream := "prefix ok\n" + secret + "\nsuffix ok\n"
	var emitted strings.Builder
	remaining := []byte{}
	for i := 0; i < len(stream); i += 7 {
		end := min(i+7, len(stream))
		chunk := append(append([]byte{}, remaining...), stream[i:end]...)
		out, rest := r.ScrubStreamChunk(chunk, 8192)
		assert.NotContains(t, out, secret[:12])
		emitted.WriteString(out)
		remaining = rest
	}
	out, rest := r.ScrubStreamChunk(remaining, 0)
	emitted.WriteString(out)
	assert.Empty(t, rest)
	assert.NotContains(t, emitted.String(), secret[:12])
	assert.Contains(t, emitted.String(), "[redacted]")
}

func TestScrubStreamChunkSlowPathKeepsStraddlingPattern(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"abcdef"})
	holdback := r.MaxPatternLen() - 1
	require.GreaterOrEqual(t, holdback, 5)
	// cut is len-holdback; the pattern starts before cut and ends after it.
	raw := []byte(strings.Repeat("X", 3) + "abcdef" + strings.Repeat("X", holdback-4))
	emitted, remaining := r.ScrubStreamChunk(raw, 8192)
	assert.Equal(t, "XXX", emitted)
	assert.True(t, strings.HasPrefix(string(remaining), "abcdef"))
	assert.Equal(t, raw, append([]byte(emitted), remaining...))
}

func TestScrubStreamChunkKeepsUTF8Boundary(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"0123456789"})
	holdback := r.MaxPatternLen() - 1
	// len-holdback == 3, which lands inside the three-byte rune 中.
	tail := max(holdback-2, 0)
	raw := []byte("ab" + "中" + strings.Repeat("X", tail))
	emitted, remaining := r.ScrubStreamChunk(raw, 8192)
	assert.Equal(t, "ab", emitted)
	assert.True(t, strings.HasPrefix(string(remaining), "中"))
	assert.True(t, utf8.ValidString(emitted))
	assert.True(t, utf8.Valid(remaining))
}

func TestScrubStreamChunkAdvancesOverBinaryNoise(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"0123456789"})
	raw := bytes.Repeat([]byte{0x80}, 24576)
	emitted, remaining := r.ScrubStreamChunk(raw, 8192)
	require.GreaterOrEqual(t, len(emitted), 16384)
	assert.Equal(t, len(raw), len(emitted)+len(remaining))

	nextEmitted, nextRemaining := r.ScrubStreamChunk(remaining, 8192)
	assert.Greater(t, len(nextEmitted)+len(nextRemaining), 0)
}

func TestScrubStreamChunkWithoutPatternsEmitsEverything(t *testing.T) {
	t.Parallel()

	raw := []byte("no secrets here")
	emitted, remaining := redact.New(nil).ScrubStreamChunk(raw, 8192)
	assert.Equal(t, string(raw), emitted)
	assert.Empty(t, remaining)
}

func TestScrubStreamPrefixEmitsUnrelatedTextWithoutHoldback(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"sk-live-0123456789abcdef"})
	emitted, remaining := r.ScrubStreamPrefix([]byte("status ok\n"), 8192)
	assert.Equal(t, "status ok\n", emitted)
	assert.Empty(t, remaining)
}

func TestScrubStreamPrefixHoldsOnlyPartialSecretTail(t *testing.T) {
	t.Parallel()

	const secret = "sk-live-0123456789abcdef"
	r := redact.New([]string{secret})

	emitted, remaining := r.ScrubStreamPrefix([]byte("status "+secret[:10]), 8192)
	assert.Equal(t, "status ", emitted)
	assert.Equal(t, secret[:10], string(remaining))

	next, rest := r.ScrubStreamPrefix(append(remaining, []byte(secret[10:]+" done")...), 8192)
	combined := next + r.Scrub(string(rest))
	assert.Equal(t, "[redacted] done", combined)
	assert.NotContains(t, combined, secret)
}

func TestScrubStreamPrefixDoesNotPrematurelyRedactPrefixOverlappingPattern(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"abcd", "abcdefgh"})

	emitted, remaining := r.ScrubStreamPrefix([]byte("abcd"), 8192)
	assert.Empty(t, emitted, "a shorter pattern that is a prefix of a longer one must be held")
	assert.Equal(t, "abcd", string(remaining))

	next, rest := r.ScrubStreamPrefix(append(remaining, []byte("efgh")...), 8192)
	assert.Equal(t, "[redacted]", next)
	assert.Empty(t, rest)

	emitted, remaining = r.ScrubStreamPrefix([]byte("abcd"), 8192)
	require.Empty(t, emitted)
	next, rest = r.ScrubStreamPrefix(append(remaining, []byte("xy")...), 8192)
	assert.Equal(t, "[redacted]xy", next)
	assert.Empty(t, rest)
}

func TestScrubStreamPrefixHandles8KiBBoundary(t *testing.T) {
	t.Parallel()

	const secret = "sk-live-boundary-0123456789ABCDEFGHIJ"
	r := redact.New([]string{secret})
	prefix := strings.Repeat("x", 8192-len(secret)/2)
	stream := prefix + secret + "\ntail\n"
	chunks := []string{stream[:8192], stream[8192:8195], stream[8195:]}

	var emitted strings.Builder
	remaining := []byte{}
	for _, chunk := range chunks {
		out, rest := r.ScrubStreamPrefix(append(append([]byte(nil), remaining...), []byte(chunk)...), 8192)
		assert.NotContains(t, out, secret[:12])
		emitted.WriteString(out)
		remaining = rest
	}
	emitted.WriteString(r.Scrub(string(remaining)))

	out := emitted.String()
	assert.NotContains(t, out, secret)
	assert.NotContains(t, out, secret[:12])
	assert.Equal(t, 1, strings.Count(out, "[redacted]"))
	assert.True(t, strings.HasSuffix(out, "\ntail\n"))
}

func TestScrubStreamPrefixMatchesScrubAcrossArbitraryChunkings(t *testing.T) {
	t.Parallel()

	const (
		llmSecret = "sk-live-0123456789abcdef"
		gitSecret = "ghp_abcdefgh12345678"
	)
	r := redact.New([]string{llmSecret, gitSecret, "prefix-secret-overlap"})
	stream := "log1 " + llmSecret + " log2 " + gitSecret + " log3 prefix-secret-overlap end"
	want := r.Scrub(stream)

	for _, size := range []int{1, 2, 3, 5, 7, 13, 64, 8192} {
		var emitted strings.Builder
		remaining := []byte{}
		for start := 0; start < len(stream); start += size {
			end := min(start+size, len(stream))
			chunk := append(append([]byte(nil), remaining...), []byte(stream[start:end])...)
			out, rest := r.ScrubStreamPrefix(chunk, 8192)
			emitted.WriteString(out)
			remaining = rest
		}
		emitted.WriteString(r.Scrub(string(remaining)))
		assert.Equal(t, want, emitted.String(), "chunk size %d", size)
	}
}

func TestScrubStreamPrefixBinaryNoiseAdvancesBounded(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"0123456789"})
	raw := bytes.Repeat([]byte{0x80}, 24576)
	emitted, remaining := r.ScrubStreamPrefix(raw, 8192)
	assert.Equal(t, len(raw), len(emitted)+len(remaining))
	assert.Greater(t, len(emitted), 16384)
	assert.LessOrEqual(t, len(remaining), 16)
}
