package sdk

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

func secretScrubber(secrets ...string) Scrubber {
	return ScrubberFunc(func(s string) string {
		for _, secret := range secrets {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
		return s
	})
}

func TestScrubSessionEventCoversAllFields(t *testing.T) {
	t.Parallel()

	desc := (&harnessv2.SessionEvent{}).ProtoReflect().Descriptor()
	if missing := unclassifiedSessionEventFields(desc); len(missing) != 0 {
		t.Fatalf("SessionEvent has unclassified string/bytes fields: %v", missing)
	}

	seen := map[string]int{}
	for _, set := range []map[string]struct{}{plainTextFields, jsonPayloadFields, safeMetadataFields} {
		for name := range set {
			seen[name]++
			if desc.Fields().ByName(protoreflect.Name(name)) == nil {
				t.Errorf("classified field %q does not exist on SessionEvent", name)
			}
		}
	}
	for name, count := range seen {
		if count != 1 {
			t.Errorf("field %q classified %d times; want exactly once", name, count)
		}
	}
}

func TestScrubJSONValueOnlyPreservesCollidingKeys(t *testing.T) {
	t.Parallel()

	out := ScrubJSONValueOnly(secretScrubber("token"), `{"token":1,"[redacted]":2}`)
	if !json.Valid([]byte(out)) {
		t.Fatalf("not valid JSON: %s", out)
	}
	if strings.Contains(out, "token") {
		t.Fatalf("secret key leaked: %s", out)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if len(parsed) != 2 {
		t.Fatalf("parsed %d keys, want 2: %s", len(parsed), out)
	}
	seenOne, seenTwo := false, false
	for _, value := range parsed {
		number, ok := value.(float64)
		if !ok {
			t.Fatalf("value %v is not a number", value)
		}
		switch number {
		case 1:
			seenOne = true
		case 2:
			seenTwo = true
		}
	}
	if !seenOne || !seenTwo {
		t.Fatalf("colliding key values dropped: %s", out)
	}
}

func TestScrubJSONValueOnlyDeeplyNestedSnapshot(t *testing.T) {
	t.Parallel()

	const depth = 500
	const secret = "sk-nested-secret"
	raw := strings.Repeat(`{"child":`, depth) +
		`{"token":"` + secret + `","keep":"ok"}` +
		strings.Repeat("}", depth)
	out := ScrubJSONValueOnly(secretScrubber(secret), raw)
	if !json.Valid([]byte(out)) {
		t.Fatalf("not valid JSON: %s", out)
	}
	if strings.Contains(out, secret) {
		t.Fatalf("secret leaked: %s", out)
	}

	var parsed any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	current := parsed
	for level := 0; level < depth; level++ {
		obj, ok := current.(map[string]any)
		if !ok {
			t.Fatalf("level %d is %T, want object", level, current)
		}
		current = obj["child"]
	}
	leaf, ok := current.(map[string]any)
	if !ok {
		t.Fatalf("leaf is %T, want object", current)
	}
	if leaf["token"] != "[redacted]" || leaf["keep"] != "ok" {
		t.Fatalf("leaf = %#v, want token=[redacted] keep=ok", leaf)
	}
}

func TestSessionEventClassificationRejectsUnclassifiedField(t *testing.T) {
	t.Parallel()

	fileProto := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("scrub_exhaustiveness_test.proto"),
		Package: proto.String("scrubtest"),
		Syntax:  proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("FakeEvent"),
			Field: []*descriptorpb.FieldDescriptorProto{{
				Name:   proto.String("mystery_field"),
				Number: proto.Int32(1),
				Label:  descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:   descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
			}},
		}},
	}
	file, err := protodesc.NewFile(fileProto, nil)
	if err != nil {
		t.Fatalf("build synthetic descriptor: %v", err)
	}
	missing := unclassifiedSessionEventFields(file.Messages().ByName("FakeEvent"))
	if len(missing) != 1 || missing[0] != "mystery_field" {
		t.Fatalf("missing = %v, want [mystery_field]", missing)
	}
}

func TestScrubSessionEvent_Adversarial(t *testing.T) {
	t.Parallel()

	const secret = "sk-live-secret123"
	t.Run("truncate_before_scrub", func(t *testing.T) {
		t.Parallel()
		start := 1992
		raw := strings.Repeat("a", start) + secret + strings.Repeat("b", 2500-start-len(secret))
		ev := &harnessv2.SessionEvent{
			Kind:         harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING,
			ErrorMessage: raw,
		}
		ScrubSessionEvent(secretScrubber(secret), ev, 2000)
		if len(ev.GetErrorMessage()) > 2000 {
			t.Fatalf("len = %d, want <= 2000", len(ev.GetErrorMessage()))
		}
		if !utf8.ValidString(ev.GetErrorMessage()) {
			t.Fatal("error_message is not valid UTF-8")
		}
		if strings.Contains(ev.GetErrorMessage(), secret) ||
			strings.Contains(ev.GetErrorMessage(), "sk-li") ||
			strings.Contains(ev.GetErrorMessage(), "sk-") {
			t.Fatalf("secret prefix leaked at cutoff: %q", ev.GetErrorMessage())
		}
	})

	t.Run("json_value_only", func(t *testing.T) {
		t.Parallel()
		ev := &harnessv2.SessionEvent{
			ArgumentsJson:   []byte(`{"token":"sk-live-secret123"}`),
			ResultJson:      []byte(`{"nested":["sk-live-secret123",123456789012345678901234567890]}`),
			RawSdkEventJson: []byte(`{"sk-live-secret123":"sk-live-secret123"}`),
		}
		ScrubSessionEvent(secretScrubber(secret), ev, 20)
		for name, raw := range map[string][]byte{
			"arguments_json":     ev.GetArgumentsJson(),
			"result_json":        ev.GetResultJson(),
			"raw_sdk_event_json": ev.GetRawSdkEventJson(),
		} {
			if !json.Valid(raw) {
				t.Fatalf("%s is not valid JSON: %s", name, raw)
			}
			if strings.Contains(string(raw), secret) {
				t.Fatalf("%s leaked secret: %s", name, raw)
			}
		}
		var parsed map[string]any
		if err := json.Unmarshal(ev.GetArgumentsJson(), &parsed); err != nil {
			t.Fatalf("decode arguments_json: %v", err)
		}
		if parsed["token"] != "[redacted]" {
			t.Fatalf("token = %v, want [redacted]", parsed["token"])
		}
		if !strings.Contains(string(ev.GetResultJson()), "123456789012345678901234567890") {
			t.Fatalf("number was not preserved: %s", ev.GetResultJson())
		}
	})

	t.Run("short_secret_and_nil_safe", func(t *testing.T) {
		t.Parallel()
		ev := &harnessv2.SessionEvent{Text: "value ab here"}
		ScrubSessionEvent(secretScrubber("ab"), ev, 0)
		if ev.GetText() != "value [redacted] here" {
			t.Fatalf("text = %q", ev.GetText())
		}
		plain := &harnessv2.SessionEvent{Text: "value ab here"}
		ScrubSessionEvent(nil, plain, 10)
		if plain.GetText() != "value ab here" {
			t.Fatalf("nil scrubber mutated event: %q", plain.GetText())
		}
	})

	t.Run("utf8_truncation_boundaries", func(t *testing.T) {
		t.Parallel()
		for _, text := range []string{
			strings.Repeat("汉", 20),
			strings.Repeat("🙂", 20),
			"prefix" + strings.Repeat("é", 10),
		} {
			for maxBytes := 0; maxBytes <= len(text)+2; maxBytes++ {
				ev := &harnessv2.SessionEvent{ErrorMessage: text}
				ScrubSessionEvent(secretScrubber(secret), ev, maxBytes)
				got := ev.GetErrorMessage()
				if len(got) > maxBytes && maxBytes > 0 {
					t.Fatalf("len=%d max=%d", len(got), maxBytes)
				}
				if !utf8.ValidString(got) {
					t.Fatalf("invalid UTF-8 for max=%d: %q", maxBytes, got)
				}
			}
		}
	})

	t.Run("streaming_delta_not_truncated", func(t *testing.T) {
		t.Parallel()
		long := strings.Repeat("x", 300)
		ev := &harnessv2.SessionEvent{
			Kind: harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
			Text: long,
		}
		ScrubSessionEvent(secretScrubber("needle"), ev, 50)
		if ev.GetText() != long {
			t.Fatalf("delta text was truncated to %d bytes", len(ev.GetText()))
		}
	})
}

func TestTurnForwarderEmitEventScrubsWhenConfigured(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := newFakeTurnStream(ctx)
	fwd := NewTurnForwarder(stream, WithEventScrubber(secretScrubber("sk-live-secret123"), 2000))
	defer fwd.Close()

	ev := &harnessv2.SessionEvent{
		Text:          "token sk-live-secret123",
		ArgumentsJson: []byte(`{"token":"sk-live-secret123"}`),
	}
	if err := fwd.EmitEvent(ev); err != nil {
		t.Fatalf("EmitEvent: %v", err)
	}
	frames := stream.snapshot()
	if len(frames) != 1 {
		t.Fatalf("frames = %d, want 1", len(frames))
	}
	sent := frames[0].GetEvent()
	if strings.Contains(sent.GetText(), "sk-live-secret123") {
		t.Fatalf("event text leaked secret: %q", sent.GetText())
	}
	if !json.Valid(sent.GetArgumentsJson()) || strings.Contains(string(sent.GetArgumentsJson()), "sk-live-secret123") {
		t.Fatalf("event JSON not safely scrubbed: %s", sent.GetArgumentsJson())
	}
}

func TestTurnForwarderSetEventScrubberUpdatesSubsequentEvents(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := newFakeTurnStream(ctx)
	fwd := NewTurnForwarder(stream)
	defer fwd.Close()
	fwd.SetEventScrubber(secretScrubber("sk-live-secret123"), 2000)

	if err := fwd.EmitEvent(&harnessv2.SessionEvent{Text: "token sk-live-secret123"}); err != nil {
		t.Fatalf("EmitEvent with scrubber: %v", err)
	}
	frames := stream.snapshot()
	if len(frames) != 1 {
		t.Fatalf("frames = %d, want 1", len(frames))
	}
	if strings.Contains(frames[0].GetEvent().GetText(), "sk-live-secret123") {
		t.Fatalf("event text leaked secret: %q", frames[0].GetEvent().GetText())
	}

	fwd.SetEventScrubber(nil, 0)
	if err := fwd.EmitEvent(&harnessv2.SessionEvent{EventId: "2", Text: "token sk-live-secret123"}); err != nil {
		t.Fatalf("EmitEvent without scrubber: %v", err)
	}
	frames = stream.snapshot()
	if len(frames) != 2 || frames[1].GetEvent().GetText() != "token sk-live-secret123" {
		t.Fatalf("nil scrubber did not disable scrubbing: %v", frames)
	}
}

func TestTurnForwarderRegisteredPipesScrubEvents(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const secret = "sk-live-secret123"
	stream := newFakeTurnStream(ctx)
	fwd := NewTurnForwarder(stream, WithEventScrubber(secretScrubber(secret), 2000))
	t.Cleanup(fwd.Close)

	event := func(id string) *harnessv2.SessionEvent {
		return &harnessv2.SessionEvent{
			EventId:         id,
			Text:            "token " + secret,
			ErrorMessage:    "warn " + secret,
			ArgumentsJson:   []byte(`{"token":"` + secret + `"}`),
			RawSdkEventJson: []byte(`{"` + secret + `":"` + secret + `"}`),
		}
	}
	assertScrubbed := func(t *testing.T, frame *harnessv2.PluginTurnFrame) {
		t.Helper()
		sent := frame.GetEvent()
		if sent == nil {
			t.Fatalf("payload = %T, want event", frame.GetPayload())
		}
		for name, value := range map[string]string{
			"text":               sent.GetText(),
			"error_message":      sent.GetErrorMessage(),
			"arguments_json":     string(sent.GetArgumentsJson()),
			"raw_sdk_event_json": string(sent.GetRawSdkEventJson()),
		} {
			if strings.Contains(value, secret) ||
				strings.Contains(value, "sk-li") ||
				strings.Contains(value, "sk-") {
				t.Fatalf("%s leaked secret: %q", name, value)
			}
		}
		if !json.Valid(sent.GetArgumentsJson()) || !json.Valid(sent.GetRawSdkEventJson()) {
			t.Fatalf("event JSON not safely scrubbed: args=%s raw=%s",
				sent.GetArgumentsJson(), sent.GetRawSdkEventJson())
		}
	}

	t.Run("frame_pipe", func(t *testing.T) {
		pipe := NewPipeChannel[*harnessv2.PluginTurnFrame]()
		if err := fwd.RegisterFramePipe(pipe); err != nil {
			t.Fatalf("RegisterFramePipe: %v", err)
		}
		ev := event("frame-pipe")
		if err := pipe.Push(&harnessv2.PluginTurnFrame{
			Payload: &harnessv2.PluginTurnFrame_Event{Event: ev},
		}); err != nil {
			t.Fatalf("Push: %v", err)
		}
		assertScrubbed(t, waitFrame(t, stream))
	})

	t.Run("generic_pipe", func(t *testing.T) {
		pipe := NewPipeChannel[*harnessv2.SessionEvent]()
		encode := func(ev *harnessv2.SessionEvent) (*harnessv2.PluginTurnFrame, error) {
			return &harnessv2.PluginTurnFrame{
				Payload: &harnessv2.PluginTurnFrame_Event{Event: ev},
			}, nil
		}
		if err := RegisterPipe(fwd, pipe, encode); err != nil {
			t.Fatalf("RegisterPipe: %v", err)
		}
		if err := pipe.Push(event("generic-pipe")); err != nil {
			t.Fatalf("Push: %v", err)
		}
		assertScrubbed(t, waitFrame(t, stream))
	})
}
