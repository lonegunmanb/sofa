package redact_test

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedactedStringAccessorsAndJSON(t *testing.T) {
	t.Parallel()

	r := redact.New([]string{"sk-secret123"})
	s := r.ScrubString("token sk-secret123")
	assert.Equal(t, "token "+redact.Placeholder, s.String())
	assert.Equal(t, len("token "+redact.Placeholder), s.Len())
	assert.False(t, s.IsEmpty())

	empty := r.ScrubString("")
	assert.True(t, empty.IsEmpty())
	assert.Equal(t, 0, empty.Len())

	lit := redact.Literal("static message")
	assert.Equal(t, "static message", lit.String())
	encoded, err := json.Marshal(lit)
	require.NoError(t, err)
	assert.Equal(t, `"static message"`, string(encoded))

	var nilRedactor *redact.Redactor
	assert.Equal(t, "raw", nilRedactor.ScrubString("raw").String())
	assert.Equal(t, "raw", nilRedactor.ScrubAndTruncate("raw", 10).String())
}

func TestTruncateRespectsMaxBytesIncludingEllipsis(t *testing.T) {
	t.Parallel()

	source := redact.Literal("abcdefghijklmnopqrstuvwxyz")
	for maxBytes := 0; maxBytes <= source.Len()+2; maxBytes++ {
		got := redact.Truncate(source, maxBytes)
		assert.LessOrEqual(t, got.Len(), maxBytes)
		if maxBytes >= source.Len() {
			assert.Equal(t, source.String(), got.String())
		}
		if maxBytes <= len(redact.TruncationSuffix) {
			assert.NotContains(t, got.String(), redact.TruncationSuffix)
		} else if got.Len() == maxBytes && got.String() != source.String() {
			assert.True(t, strings.HasSuffix(got.String(), redact.TruncationSuffix))
		}
	}
}

func TestTruncateUTF8MultiByteBoundaries(t *testing.T) {
	t.Parallel()

	for _, text := range []string{
		strings.Repeat("汉", 30),
		strings.Repeat("🙂", 30),
		"prefix" + strings.Repeat("é", 20),
	} {
		source := redact.Literal(text)
		for maxBytes := 0; maxBytes <= source.Len()+2; maxBytes++ {
			got := redact.Truncate(source, maxBytes)
			assert.LessOrEqual(t, got.Len(), maxBytes)
			assert.True(t, utf8.ValidString(got.String()), "invalid UTF-8 at maxBytes=%d: %q", maxBytes, got.String())
			assert.NotContains(t, got.String(), "\uFFFD")
		}
	}
}

func TestScrubAndTruncateScrubsBeforeTruncating(t *testing.T) {
	t.Parallel()

	const secret = "sk-secret-123456"
	prefix := strings.Repeat("a", 1992)
	raw := prefix + secret + strings.Repeat("b", 2500-1992-len(secret))
	r := redact.New([]string{secret})

	got := r.ScrubAndTruncate(raw, 2000)
	assert.LessOrEqual(t, got.Len(), 2000)
	assert.True(t, utf8.ValidString(got.String()))
	assert.NotContains(t, got.String(), secret)
	assert.NotContains(t, got.String(), "sk-se")
	assert.NotContains(t, got.String(), "sk-")
}

func TestScrubAndTruncateShortSecrets(t *testing.T) {
	t.Parallel()

	r := redact.NewStrict([]string{"q9", "x7k"})
	got := r.ScrubAndTruncate(strings.Repeat("pad ", 500)+"q9 and x7k", 120)
	assert.LessOrEqual(t, got.Len(), 120)
	assert.NotContains(t, got.String(), "q9")
	assert.NotContains(t, got.String(), "x7k")
}

func TestScrubJSONValueOnlyPreservesValidJSON(t *testing.T) {
	t.Parallel()

	const secret = "sk-secret123"
	r := redact.New([]string{secret})
	cases := []struct {
		name string
		raw  string
	}{
		{name: "quoted_neighbor", raw: `{"token":"` + secret + `"}`},
		{name: "nested", raw: `{"a":["` + secret + `",{"b":"` + secret + `"}],"n":123456789012345678901234567890}`},
		{name: "escaped_quotes", raw: `{"msg":"before \"` + secret + `\" after"}`},
		{name: "key", raw: `{"` + secret + `":"ok"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := r.ScrubJSONValueOnly(tc.raw)
			require.True(t, json.Valid([]byte(out)), "not valid JSON: %s", out)
			assert.NotContains(t, out, secret)
		})
	}

	quoted := r.ScrubJSONValueOnly(`{"token":"` + secret + `"}`)
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(quoted), &parsed))
	assert.Equal(t, redact.Placeholder, parsed["token"])

	numeric := r.ScrubJSONValueOnly(`{"n":123456789012345678901234567890}`)
	assert.Contains(t, numeric, "123456789012345678901234567890")

	assert.Equal(t, "", r.ScrubJSONValueOnly(""))
	assert.Equal(t, "prefix "+redact.Placeholder, r.ScrubJSONValueOnly("prefix "+secret))
	assert.Equal(t, "not json "+redact.Placeholder, r.ScrubJSONValueOnly("not json "+secret))

	var nilRedactor *redact.Redactor
	require.True(t, json.Valid([]byte(nilRedactor.ScrubJSONValueOnly(`{"a":"b"}`))))
}

func TestScrubJSONValueOnlyDeeplyNestedSnapshot(t *testing.T) {
	t.Parallel()

	const depth = 500
	const secret = "sk-nested-secret"
	raw := strings.Repeat(`{"child":`, depth) +
		`{"token":"` + secret + `","keep":"ok"}` +
		strings.Repeat("}", depth)
	r := redact.New([]string{secret})
	out := r.ScrubJSONValueOnly(raw)
	require.True(t, json.Valid([]byte(out)), "not valid JSON")
	assert.NotContains(t, out, secret)

	var parsed any
	require.NoError(t, json.Unmarshal([]byte(out), &parsed))
	current := parsed
	for level := 0; level < depth; level++ {
		obj, ok := current.(map[string]any)
		require.True(t, ok, "level %d is %T, want object", level, current)
		current = obj["child"]
	}
	assert.Equal(t, map[string]any{"token": redact.Placeholder, "keep": "ok"}, current)
}

func TestScrubJSONValueOnlyPreservesCollidingKeys(t *testing.T) {
	t.Parallel()

	r := redact.NewStrict([]string{"token"})
	out := r.ScrubJSONValueOnly(`{"token":1,"[redacted]":2}`)
	require.True(t, json.Valid([]byte(out)), "not valid JSON: %s", out)
	assert.NotContains(t, out, "token")

	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &parsed))
	require.Len(t, parsed, 2)
	values := make([]any, 0, len(parsed))
	for _, value := range parsed {
		values = append(values, value)
	}
	assert.ElementsMatch(t, []any{float64(1), float64(2)}, values)
}
