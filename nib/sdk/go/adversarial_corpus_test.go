package sdk

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

type sdkCorpusFile struct {
	Version int              `json:"version"`
	Vectors []sdkCorpusEntry `json:"vectors"`
}

type sdkCorpusEntry struct {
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

func loadSDKCorpus(tb testing.TB) sdkCorpusFile {
	tb.Helper()
	path := filepath.Join("..", "..", "redact", "testdata", "adversarial_scrub_corpus.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		tb.Fatalf("read corpus %s: %v", path, err)
	}
	var corpus sdkCorpusFile
	if err := json.Unmarshal(raw, &corpus); err != nil {
		tb.Fatalf("decode corpus: %v", err)
	}
	if len(corpus.Vectors) == 0 {
		tb.Fatal("corpus has no vectors")
	}
	return corpus
}

func literalCorpusScrubber(secrets []string) Scrubber {
	ordered := append([]string(nil), secrets...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return len(ordered[i]) > len(ordered[j])
	})
	return ScrubberFunc(func(text string) string {
		for _, secret := range ordered {
			if secret == "" || secret == "[redacted]" {
				continue
			}
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
		return text
	})
}

func assertSDKVectorCommon(t *testing.T, vector sdkCorpusEntry, out string) {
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

func sdkCollectJSONStrings(value any, found map[string]struct{}) {
	switch typed := value.(type) {
	case string:
		found[typed] = struct{}{}
	case []any:
		for _, item := range typed {
			sdkCollectJSONStrings(item, found)
		}
	case map[string]any:
		for key, item := range typed {
			found[key] = struct{}{}
			sdkCollectJSONStrings(item, found)
		}
	}
}

func assertSDKJSONVector(t *testing.T, vector sdkCorpusEntry, out string) {
	t.Helper()
	assertSDKVectorCommon(t, vector, out)
	if !json.Valid([]byte(out)) {
		t.Fatalf("%s: output is not valid JSON: %q", vector.ID, out)
	}
	var decoded any
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("%s: decode scrubbed JSON: %v", vector.ID, err)
	}
	found := map[string]struct{}{}
	sdkCollectJSONStrings(decoded, found)
	for _, expected := range vector.DecodedMustHave {
		if _, ok := found[expected]; !ok {
			t.Fatalf("%s: decoded output missing %q in %q", vector.ID, expected, out)
		}
	}
}

func TestSDKAdversarialScrubCorpus(t *testing.T) {
	t.Parallel()
	corpus := loadSDKCorpus(t)
	for _, vector := range corpus.Vectors {
		vector := vector
		t.Run(vector.ID, func(t *testing.T) {
			t.Parallel()
			scrubber := literalCorpusScrubber(vector.Secrets)
			switch vector.Mode {
			case "json":
				testSDKJSONVector(t, vector, scrubber)
			case "text":
				event := &harnessv2.SessionEvent{
					Kind: harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING,
					Text: vector.Input,
				}
				ScrubSessionEvent(scrubber, event, 0)
				assertSDKVectorCommon(t, vector, event.GetText())
				assertSDKPlainParity(t, vector, scrubber)
			case "truncate":
				event := &harnessv2.SessionEvent{
					Kind:         harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING,
					ErrorMessage: vector.Input,
				}
				ScrubSessionEvent(scrubber, event, vector.MaxBytes)
				assertSDKVectorCommon(t, vector, event.GetErrorMessage())
				if got := len(event.GetErrorMessage()); got > vector.MaxOutputBytes {
					t.Fatalf("%s: output %d bytes exceeds max %d", vector.ID, got, vector.MaxOutputBytes)
				}
			default:
				t.Fatalf("unknown corpus mode %q", vector.Mode)
			}
		})
	}
}

func testSDKJSONVector(t *testing.T, vector sdkCorpusEntry, scrubber Scrubber) {
	t.Helper()
	assertSDKJSONVector(t, vector, ScrubJSONValueOnly(scrubber, vector.Input))
	event := &harnessv2.SessionEvent{
		Kind:            harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE,
		ArgumentsJson:   []byte(vector.Input),
		ResultJson:      []byte(vector.Input),
		RawSdkEventJson: []byte(vector.Input),
	}
	ScrubSessionEvent(scrubber, event, 0)
	assertSDKJSONVector(t, vector, string(event.GetArgumentsJson()))
	assertSDKJSONVector(t, vector, string(event.GetResultJson()))
	assertSDKJSONVector(t, vector, string(event.GetRawSdkEventJson()))
}

func assertSDKPlainParity(t *testing.T, vector sdkCorpusEntry, scrubber Scrubber) {
	t.Helper()
	if out := scrubber.Scrub(vector.Input); !utf8.ValidString(out) {
		t.Fatalf("%s: literal scrub output is not valid UTF-8: %q", vector.ID, out)
	}
}

func TestSDKScrubSessionEvent_NormalizesInvalidUTF8(t *testing.T) {
	t.Parallel()
	const secret = "sk-invalid-sdk-secret"
	scrubber := literalCorpusScrubber([]string{secret})
	text := "bad \xff\xfe " + secret + " tail"
	event := &harnessv2.SessionEvent{
		Kind:            harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING,
		Text:            text,
		ErrorMessage:    text,
		ArgumentsJson:   []byte("{\"bad\":\"\xff\xfe " + secret + "\"}"),
		ResultJson:      []byte("{\"bad\":\"\xff\xfe " + secret + "\"}"),
		RawSdkEventJson: []byte("{\"bad\":\"\xff\xfe " + secret + "\"}"),
	}
	ScrubSessionEvent(scrubber, event, 64)
	fields := []string{event.GetText(), event.GetErrorMessage()}
	for _, raw := range [][]byte{event.GetArgumentsJson(), event.GetResultJson(), event.GetRawSdkEventJson()} {
		if !json.Valid(raw) {
			t.Fatalf("JSON field is not valid JSON: %q", raw)
		}
		fields = append(fields, string(raw))
	}
	for _, out := range fields {
		if !utf8.ValidString(out) {
			t.Fatalf("field is not valid UTF-8: %q", out)
		}
		if strings.Contains(out, secret) {
			t.Fatalf("secret leaked: %q", out)
		}
	}
}
