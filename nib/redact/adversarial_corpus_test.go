package redact_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/redact"
)

type corpusFile struct {
	Version int            `json:"version"`
	Vectors []corpusVector `json:"vectors"`
}

type corpusVector struct {
	ID                string   `json:"id"`
	Mode              string   `json:"mode"`
	Secrets           []string `json:"secrets"`
	Input             string   `json:"input"`
	MaxBytes          int      `json:"max_bytes"`
	MaxOutputBytes    int      `json:"max_output_bytes"`
	Expected          *string  `json:"expected"`
	MustContain       []string `json:"must_contain"`
	MustNotContain    []string `json:"must_not_contain"`
	MustContainNumber []string `json:"must_contain_numbers"`
	DecodedMustHave   []string `json:"decoded_must_contain"`
}

func loadAdversarialCorpus(tb testing.TB) corpusFile {
	tb.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "adversarial_scrub_corpus.json"))
	if err != nil {
		tb.Fatalf("read corpus: %v", err)
	}
	var corpus corpusFile
	if err := json.Unmarshal(raw, &corpus); err != nil {
		tb.Fatalf("decode corpus: %v", err)
	}
	if len(corpus.Vectors) == 0 {
		tb.Fatal("corpus has no vectors")
	}
	return corpus
}

func assertCommonVector(t *testing.T, vector corpusVector, out string) {
	t.Helper()
	if !utf8.ValidString(out) {
		t.Fatalf("%s: output is not valid UTF-8: %q", vector.ID, out)
	}
	for _, needle := range vector.MustNotContain {
		if strings.Contains(out, needle) {
			t.Fatalf("%s: leaked %q in %q", vector.ID, needle, out)
		}
	}
	for _, needle := range vector.MustContain {
		if !strings.Contains(out, needle) {
			t.Fatalf("%s: missing %q in %q", vector.ID, needle, out)
		}
	}
	for _, number := range vector.MustContainNumber {
		if !strings.Contains(out, number) {
			t.Fatalf("%s: lost verbatim number %q in %q", vector.ID, number, out)
		}
	}
	if vector.Expected != nil && out != *vector.Expected {
		t.Fatalf("%s: output mismatch\n got: %q\nwant: %q", vector.ID, out, *vector.Expected)
	}
}

func collectJSONStrings(value any, found map[string]struct{}) {
	switch typed := value.(type) {
	case string:
		found[typed] = struct{}{}
	case []any:
		for _, item := range typed {
			collectJSONStrings(item, found)
		}
	case map[string]any:
		for key, item := range typed {
			found[key] = struct{}{}
			collectJSONStrings(item, found)
		}
	}
}

func assertJSONVector(t *testing.T, vector corpusVector, out string) {
	t.Helper()
	assertCommonVector(t, vector, out)
	if !json.Valid([]byte(out)) {
		t.Fatalf("%s: output is not valid JSON: %q", vector.ID, out)
	}
	var decoded any
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("%s: decode scrubbed JSON: %v", vector.ID, err)
	}
	found := map[string]struct{}{}
	collectJSONStrings(decoded, found)
	for _, expected := range vector.DecodedMustHave {
		if _, ok := found[expected]; !ok {
			t.Fatalf("%s: decoded output missing %q in %q", vector.ID, expected, out)
		}
	}
}

func TestAdversarialScrubCorpus_GoRedactor(t *testing.T) {
	t.Parallel()
	corpus := loadAdversarialCorpus(t)
	modes := map[string]int{}
	for _, vector := range corpus.Vectors {
		vector := vector
		modes[vector.Mode]++
		t.Run(vector.ID, func(t *testing.T) {
			t.Parallel()
			r := redact.NewStrict(vector.Secrets)
			switch vector.Mode {
			case "json":
				assertJSONVector(t, vector, r.ScrubJSONValueOnly(vector.Input))
			case "text":
				assertCommonVector(t, vector, r.Scrub(vector.Input))
			case "truncate":
				out := r.ScrubAndTruncate(vector.Input, vector.MaxBytes).String()
				assertCommonVector(t, vector, out)
				if len(out) > vector.MaxOutputBytes {
					t.Fatalf("%s: output %d bytes exceeds max %d", vector.ID, len(out), vector.MaxOutputBytes)
				}
			default:
				t.Fatalf("unknown corpus mode %q", vector.Mode)
			}
		})
	}
	if modes["json"] < 8 || modes["text"] < 3 || modes["truncate"] < 4 {
		t.Fatalf("corpus coverage too small: %v", modes)
	}
}

func TestScrubJSONValueOnly_NormalizesInvalidUTF8(t *testing.T) {
	t.Parallel()
	r := redact.NewStrict([]string{"sk-invalid-secret"})
	raw := "{\"bad\":\"\xff\xfe sk-invalid-secret\",\"emoji\":\"\xed\xa0\x80\"}"
	out := r.ScrubJSONValueOnly(raw)
	if !utf8.ValidString(out) {
		t.Fatalf("output is not valid UTF-8: %q", out)
	}
	if !json.Valid([]byte(out)) {
		t.Fatalf("output is not valid JSON: %q", out)
	}
	if strings.Contains(out, "sk-invalid-secret") {
		t.Fatalf("secret leaked: %q", out)
	}
	if truncated := r.ScrubAndTruncate("\xff\xfeabc", 5).String(); !utf8.ValidString(truncated) {
		t.Fatalf("truncated output is not valid UTF-8: %q", truncated)
	}
}

func splitFuzzSecrets(joined string) []string {
	parts := strings.Split(joined, "\x00")
	placeholder := redact.Placeholder
	secrets := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == placeholder || strings.Contains(placeholder, part) {
			continue
		}
		if len(part) > 256 {
			part = part[:256]
		}
		secrets = append(secrets, part)
		if len(secrets) == 32 {
			break
		}
	}
	return secrets
}

func assertNoSecretLeak(t *testing.T, out string, secrets []string) {
	t.Helper()
	for _, secret := range secrets {
		if len(secret) < 4 || secret == "true" || secret == "false" || secret == "null" {
			continue
		}
		if strings.Contains(out, secret) {
			t.Fatalf("secret %q leaked in %q", secret, out)
		}
	}
}

func FuzzScrubJSON(f *testing.F) {
	corpus := loadAdversarialCorpus(f)
	for _, vector := range corpus.Vectors {
		f.Add(vector.Input, strings.Join(vector.Secrets, "\x00"))
	}
	f.Fuzz(func(t *testing.T, raw, secretsJoined string) {
		secrets := splitFuzzSecrets(secretsJoined)
		r := redact.NewStrict(secrets)
		out := r.ScrubJSONValueOnly(raw)
		if !utf8.ValidString(out) {
			t.Fatalf("output is not valid UTF-8: %q", out)
		}
		if json.Valid([]byte(strings.ToValidUTF8(raw, "\uFFFD"))) && !json.Valid([]byte(out)) {
			t.Fatalf("valid JSON input produced invalid JSON: %q", out)
		}
		assertNoSecretLeak(t, out, secrets)
	})
}

func FuzzScrubAndTruncate(f *testing.F) {
	corpus := loadAdversarialCorpus(f)
	for _, vector := range corpus.Vectors {
		maxBytes := vector.MaxBytes
		if maxBytes == 0 {
			maxBytes = 64
		}
		f.Add(vector.Input, strings.Join(vector.Secrets, "\x00"), maxBytes)
	}
	f.Fuzz(func(t *testing.T, raw, secretsJoined string, maxBytes int) {
		if maxBytes > 1<<14 {
			maxBytes = 1 << 14
		}
		if maxBytes < -8 {
			maxBytes = -8
		}
		secrets := splitFuzzSecrets(secretsJoined)
		r := redact.NewStrict(secrets)
		out := r.ScrubAndTruncate(raw, maxBytes).String()
		if !utf8.ValidString(out) {
			t.Fatalf("output is not valid UTF-8: %q", out)
		}
		if maxBytes > 0 && len(out) > maxBytes {
			t.Fatalf("output length %d exceeds max %d", len(out), maxBytes)
		}
		if maxBytes <= 0 && out != "" {
			t.Fatalf("non-positive maxBytes produced %q", out)
		}
		assertNoSecretLeak(t, out, secrets)
	})
}
