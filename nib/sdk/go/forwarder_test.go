package sdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

type fakeTurnStream struct {
	ctx        context.Context
	mu         sync.Mutex
	frames     []*harnessv2.PluginTurnFrame
	sent       chan *harnessv2.PluginTurnFrame
	beforeSend func(*harnessv2.PluginTurnFrame)
}

func newFakeTurnStream(ctx context.Context) *fakeTurnStream {
	return &fakeTurnStream{ctx: ctx, sent: make(chan *harnessv2.PluginTurnFrame, 64)}
}

func (s *fakeTurnStream) Send(frame *harnessv2.PluginTurnFrame) error {
	if s.beforeSend != nil {
		s.beforeSend(frame)
	}
	s.mu.Lock()
	s.frames = append(s.frames, frame)
	s.mu.Unlock()
	s.sent <- frame
	return nil
}

func (s *fakeTurnStream) Context() context.Context { return s.ctx }

func (s *fakeTurnStream) snapshot() []*harnessv2.PluginTurnFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*harnessv2.PluginTurnFrame(nil), s.frames...)
}

func waitFrame(t *testing.T, stream *fakeTurnStream) *harnessv2.PluginTurnFrame {
	t.Helper()
	select {
	case frame := <-stream.sent:
		return frame
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for plugin frame")
		return nil
	}
}

func waitForFlushAck(t *testing.T, stream *fakeTurnStream, flushID string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case frame := <-stream.sent:
			if ack, ok := frame.Payload.(*harnessv2.PluginTurnFrame_FlushAck); ok && ack.FlushAck.GetFlushId() == flushID {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for FlushAck %q", flushID)
		}
	}
}

func TestTurnForwarder_CausalFlushOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stream := newFakeTurnStream(ctx)
	fwd := NewTurnForwarder(stream)
	t.Cleanup(fwd.Close)

	events := NewPipeChannel[*harnessv2.SessionEvent]()
	posts := NewPipeChannel[*harnessv2.PostToolUseRequest]()
	encodeEvent := func(ev *harnessv2.SessionEvent) (*harnessv2.PluginTurnFrame, error) {
		return &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_Event{Event: ev}}, nil
	}
	encodePost := func(req *harnessv2.PostToolUseRequest) (*harnessv2.PluginTurnFrame, error) {
		return &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_PostToolUse{PostToolUse: req}}, nil
	}
	if err := RegisterPipe(fwd, events, encodeEvent); err != nil {
		t.Fatalf("RegisterPipe(events): %v", err)
	}
	if err := RegisterPipe(fwd, posts, encodePost); err != nil {
		t.Fatalf("RegisterPipe(posts): %v", err)
	}

	if err := events.Push(&harnessv2.SessionEvent{EventId: "backlog-event"}); err != nil {
		t.Fatal(err)
	}
	if err := posts.Push(&harnessv2.PostToolUseRequest{ToolCallId: ""}); err != nil {
		t.Fatal(err)
	}

	hookStarted := make(chan struct{})
	releaseHook := make(chan struct{})
	fwd.AddPreFlushHook(func(hookCtx context.Context) error {
		close(hookStarted)
		select {
		case <-releaseHook:
		case <-hookCtx.Done():
			return hookCtx.Err()
		}
		if err := events.Push(&harnessv2.SessionEvent{EventId: "during-hook-event"}); err != nil {
			return err
		}
		return posts.Push(&harnessv2.PostToolUseRequest{ToolCallId: "during-hook-post"})
	})

	flush := &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_FlushRequest{
		FlushRequest: &harnessv2.FlushRequest{FlushId: "f1"},
	}}
	if err := fwd.HandleHostFrame(ctx, flush); err != nil {
		t.Fatalf("HandleHostFrame(flush): %v", err)
	}

	select {
	case <-hookStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("pre-flush hook did not start")
	}

	if err := events.Push(&harnessv2.SessionEvent{EventId: "slow-hook-event"}); err != nil {
		t.Fatal(err)
	}
	if err := posts.Push(&harnessv2.PostToolUseRequest{ToolCallId: "slow-hook-post"}); err != nil {
		t.Fatal(err)
	}
	for _, frame := range stream.snapshot() {
		if _, ok := frame.Payload.(*harnessv2.PluginTurnFrame_FlushAck); ok {
			t.Fatal("FlushAck emitted before PreFlushHook completed")
		}
	}

	close(releaseHook)
	waitForFlushAck(t, stream, "f1")

	frames := stream.snapshot()
	if len(frames) == 0 {
		t.Fatal("no frames sent")
	}
	last := frames[len(frames)-1]
	if ack, ok := last.Payload.(*harnessv2.PluginTurnFrame_FlushAck); !ok || ack.FlushAck.GetFlushId() != "f1" {
		t.Fatalf("last frame must be FlushAck{f1}, got %T", last.Payload)
	}

	var eventIDs, postOrder []string
	for _, frame := range frames[:len(frames)-1] {
		switch payload := frame.Payload.(type) {
		case *harnessv2.PluginTurnFrame_Event:
			eventIDs = append(eventIDs, payload.Event.GetEventId())
		case *harnessv2.PluginTurnFrame_PostToolUse:
			postOrder = append(postOrder, payload.PostToolUse.GetToolCallId())
		}
	}
	wantEvents := []string{"backlog-event", "slow-hook-event", "during-hook-event"}
	wantPosts := []string{"", "slow-hook-post", "during-hook-post"}
	if !slices.Equal(eventIDs, wantEvents) {
		t.Fatalf("event frames order = %v, want %v", eventIDs, wantEvents)
	}
	if !slices.Equal(postOrder, wantPosts) {
		t.Fatalf("post frames order = %v, want %v", postOrder, wantPosts)
	}
}

type preCallResult struct {
	decision *harnessv2.PreToolUseDecision
	err      error
}

type postCallResult struct {
	ack *harnessv2.PostToolUseAck
	err error
}

type invokeCallResult struct {
	resp *harnessv2.InvokeHostToolResponse
	err  error
}

func TestTurnForwarder_EmptyToolCallIDPassthrough(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stream := newFakeTurnStream(ctx)
	fwd := NewTurnForwarder(stream)
	t.Cleanup(fwd.Close)

	preCh := make(chan preCallResult, 1)
	go func() {
		decision, err := fwd.ObservePreTool(ctx, &harnessv2.PreToolUseRequest{ToolCallId: ""})
		preCh <- preCallResult{decision: decision, err: err}
	}()
	preFrame := waitFrame(t, stream)
	pre := preFrame.Payload.(*harnessv2.PluginTurnFrame_PreToolUse).PreToolUse
	if pre.GetToolCallId() != "" {
		t.Fatalf("pre tool_call_id = %q, want empty passthrough", pre.GetToolCallId())
	}
	if pre.GetHookCallId() == "" {
		t.Fatal("forwarder must generate hook_call_id for PreToolUse RPC frame")
	}
	preHookID := pre.GetHookCallId()
	decisionReply := &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_PreToolUseDecision{
		PreToolUseDecision: &harnessv2.PreToolUseDecision{HookCallId: preHookID},
	}}
	if err := fwd.HandleHostFrame(ctx, decisionReply); err != nil {
		t.Fatalf("HandleHostFrame(pre decision): %v", err)
	}
	select {
	case result := <-preCh:
		if result.err != nil {
			t.Fatalf("ObservePreTool: %v", result.err)
		}
		if result.decision.GetHookCallId() != preHookID {
			t.Fatalf("routed decision hook_call_id = %q, want %q", result.decision.GetHookCallId(), preHookID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pre decision")
	}

	postCh := make(chan postCallResult, 1)
	go func() {
		ack, err := fwd.ObservePostTool(ctx, &harnessv2.PostToolUseRequest{ToolCallId: ""})
		postCh <- postCallResult{ack: ack, err: err}
	}()
	postFrame := waitFrame(t, stream)
	post := postFrame.Payload.(*harnessv2.PluginTurnFrame_PostToolUse).PostToolUse
	if post.GetToolCallId() != "" {
		t.Fatalf("post tool_call_id = %q, want empty passthrough", post.GetToolCallId())
	}
	if post.GetHookCallId() == "" {
		t.Fatal("forwarder must generate hook_call_id for PostToolUse RPC frame")
	}
	if post.GetHookCallId() == preHookID {
		t.Fatal("hook_call_id must be unique per RPC frame")
	}
	postReply := &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_PostToolUseAck{
		PostToolUseAck: &harnessv2.PostToolUseAck{HookCallId: post.GetHookCallId()},
	}}
	if err := fwd.HandleHostFrame(ctx, postReply); err != nil {
		t.Fatalf("HandleHostFrame(post ack): %v", err)
	}
	select {
	case result := <-postCh:
		if result.err != nil {
			t.Fatalf("ObservePostTool: %v", result.err)
		}
		if result.ack.GetHookCallId() != post.GetHookCallId() {
			t.Fatalf("routed ack hook_call_id = %q, want %q", result.ack.GetHookCallId(), post.GetHookCallId())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for post ack")
	}

	firstCh := make(chan invokeCallResult, 1)
	go func() {
		resp, err := fwd.InvokeHostTool(ctx, &harnessv2.InvokeHostToolRequest{ToolCallId: ""})
		firstCh <- invokeCallResult{resp: resp, err: err}
	}()
	firstFrame := waitFrame(t, stream)
	firstReq := firstFrame.Payload.(*harnessv2.PluginTurnFrame_InvokeHostTool).InvokeHostTool
	if firstReq.GetToolCallId() != "" {
		t.Fatalf("invoke tool_call_id = %q, want empty passthrough", firstReq.GetToolCallId())
	}
	secondCh := make(chan invokeCallResult, 1)
	go func() {
		resp, err := fwd.InvokeHostTool(ctx, &harnessv2.InvokeHostToolRequest{ToolCallId: ""})
		secondCh <- invokeCallResult{resp: resp, err: err}
	}()
	waitFrame(t, stream)
	for i := 0; i < 2; i++ {
		reply := &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_InvokeHostToolResponse{
			InvokeHostToolResponse: &harnessv2.InvokeHostToolResponse{ToolCallId: ""},
		}}
		if err := fwd.HandleHostFrame(ctx, reply); err != nil {
			t.Fatalf("HandleHostFrame(invoke response %d): %v", i, err)
		}
	}
	for _, ch := range []chan invokeCallResult{firstCh, secondCh} {
		select {
		case result := <-ch:
			if result.err != nil {
				t.Fatalf("InvokeHostTool: %v", result.err)
			}
			if result.resp == nil {
				t.Fatal("InvokeHostTool returned nil response")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for invoke response")
		}
	}
}

func TestTurnForwarder_ErrorPathsAndIdempotency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stream := newFakeTurnStream(ctx)
	fwd := NewTurnForwarder(stream)
	t.Cleanup(fwd.Close)

	if _, err := fwd.ObservePreTool(ctx, nil); !errors.Is(err, ErrNilPreToolRequest) {
		t.Fatalf("ObservePreTool(nil) err = %v, want ErrNilPreToolRequest", err)
	}
	if _, err := fwd.ObservePostTool(ctx, nil); !errors.Is(err, ErrNilPostToolRequest) {
		t.Fatalf("ObservePostTool(nil) err = %v, want ErrNilPostToolRequest", err)
	}
	if _, err := fwd.InvokeHostTool(ctx, nil); !errors.Is(err, ErrNilInvokeHostToolRequest) {
		t.Fatalf("InvokeHostTool(nil) err = %v, want ErrNilInvokeHostToolRequest", err)
	}
	if err := fwd.EmitEvent(nil); !errors.Is(err, ErrNilSessionEvent) {
		t.Fatalf("EmitEvent(nil) err = %v, want ErrNilSessionEvent", err)
	}
	if err := fwd.FinishTurn(nil); !errors.Is(err, ErrNilTurnResult) {
		t.Fatalf("FinishTurn(nil) err = %v, want ErrNilTurnResult", err)
	}
	if err := fwd.HandleHostFrame(ctx, nil); !errors.Is(err, ErrNilHostFrame) {
		t.Fatalf("HandleHostFrame(nil) err = %v, want ErrNilHostFrame", err)
	}
	if err := fwd.HandleHostFrame(ctx, &harnessv2.HostTurnFrame{}); !errors.Is(err, ErrNilHostFrame) {
		t.Fatalf("HandleHostFrame(empty) err = %v, want ErrNilHostFrame", err)
	}
	if err := fwd.HandleFlushRequest(ctx, nil); !errors.Is(err, ErrNilFlushRequest) {
		t.Fatalf("HandleFlushRequest(nil) err = %v, want ErrNilFlushRequest", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := fwd.ObservePreTool(canceled, &harnessv2.PreToolUseRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ObservePreTool(canceled) err = %v, want context.Canceled", err)
	}
	if len(stream.snapshot()) != 0 {
		t.Fatalf("canceled ObservePreTool must not send a frame, got %d", len(stream.snapshot()))
	}

	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	firstCh := make(chan preCallResult, 1)
	go func() {
		decision, err := fwd.ObservePreTool(firstCtx, &harnessv2.PreToolUseRequest{HookCallId: "dup-hook"})
		firstCh <- preCallResult{decision: decision, err: err}
	}()
	waitFrame(t, stream)
	if _, err := fwd.ObservePreTool(ctx, &harnessv2.PreToolUseRequest{HookCallId: "dup-hook"}); !errors.Is(err, ErrDuplicateHookCallID) {
		t.Fatalf("duplicate hook_call_id err = %v, want ErrDuplicateHookCallID", err)
	}
	cancelFirst()
	select {
	case result := <-firstCh:
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("canceled ObservePreTool err = %v, want context.Canceled", result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for canceled ObservePreTool")
	}

	unknownReplies := []*harnessv2.HostTurnFrame{
		{Payload: &harnessv2.HostTurnFrame_PreToolUseDecision{PreToolUseDecision: &harnessv2.PreToolUseDecision{HookCallId: "unknown"}}},
		{Payload: &harnessv2.HostTurnFrame_PostToolUseAck{PostToolUseAck: &harnessv2.PostToolUseAck{HookCallId: "unknown"}}},
		{Payload: &harnessv2.HostTurnFrame_InvokeHostToolResponse{InvokeHostToolResponse: &harnessv2.InvokeHostToolResponse{ToolCallId: "unknown"}}},
	}
	for _, reply := range unknownReplies {
		if err := fwd.HandleHostFrame(ctx, reply); err != nil {
			t.Fatalf("late/unknown host reply must be ignored, got %v", err)
		}
	}

	if err := fwd.EmitModelStepStarted(); err != nil {
		t.Fatalf("EmitModelStepStarted: %v", err)
	}
	stepFrame := waitFrame(t, stream)
	event := stepFrame.Payload.(*harnessv2.PluginTurnFrame_Event).Event
	if event.GetKind() != harnessv2.SessionEventKind_SESSION_EVENT_KIND_MODEL_STEP_STARTED {
		t.Fatalf("EmitModelStepStarted kind = %v", event.GetKind())
	}
	if event.GetToolCallId() != "" {
		t.Fatalf("EmitModelStepStarted tool_call_id = %q, want empty", event.GetToolCallId())
	}
	if event.GetTimestampUnixNano() == 0 {
		t.Fatal("EmitModelStepStarted must set a timestamp")
	}
	if err := fwd.FinishTurn(&harnessv2.TurnResult{}); err != nil {
		t.Fatalf("FinishTurn: %v", err)
	}
	if frame := waitFrame(t, stream); frame.Payload == nil {
		t.Fatal("FinishTurn frame payload is nil")
	}

	fwd.Close()
	fwd.Close()
	if err := fwd.EmitEvent(&harnessv2.SessionEvent{}); !errors.Is(err, ErrForwarderClosed) {
		t.Fatalf("EmitEvent after Close err = %v, want ErrForwarderClosed", err)
	}

	hookErr := errors.New("fence failed")
	failing := NewTurnForwarder(newFakeTurnStream(ctx))
	t.Cleanup(failing.Close)
	failing.AddPreFlushHook(func(context.Context) error { return hookErr })
	err := failing.HandleFlushRequest(ctx, &harnessv2.FlushRequest{FlushId: "f-bad"})
	if !errors.Is(err, hookErr) {
		t.Fatalf("HandleFlushRequest hook err = %v, want %v", err, hookErr)
	}
	if err := failing.EmitEvent(&harnessv2.SessionEvent{}); !errors.Is(err, hookErr) {
		t.Fatalf("forwarder after failed flush err = %v, want %v", err, hookErr)
	}

	noStream := NewTurnForwarder(nil)
	t.Cleanup(noStream.Close)
	if err := noStream.EmitEvent(&harnessv2.SessionEvent{}); !errors.Is(err, ErrNilStream) {
		t.Fatalf("EmitEvent(nil stream) err = %v, want ErrNilStream", err)
	}
}

func TestHostToolNamespace_ResolveGenerateStrip(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		raw        string
		wantName   string
		wantPrefix string
	}{
		{name: "empty defaults to nib_host", raw: "", wantName: "nib_host", wantPrefix: "mcp__nib_host__"},
		{name: "blank defaults to nib_host", raw: "   ", wantName: "nib_host", wantPrefix: "mcp__nib_host__"},
		{name: "custom trimmed", raw: " acme_tools ", wantName: "acme_tools", wantPrefix: "mcp__acme_tools__"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ns := ResolveHostToolNamespace(tc.raw)
			if ns.Name() != tc.wantName {
				t.Fatalf("Name() = %q, want %q", ns.Name(), tc.wantName)
			}
			if ns.Prefix() != tc.wantPrefix {
				t.Fatalf("Prefix() = %q, want %q", ns.Prefix(), tc.wantPrefix)
			}
			canonical := ns.MCPToolName("read_file")
			if canonical != tc.wantPrefix+"read_file" {
				t.Fatalf("MCPToolName = %q", canonical)
			}
			if again := ns.MCPToolName(canonical); again != canonical {
				t.Fatalf("MCPToolName must be idempotent, got %q", again)
			}
			if !ns.IsHostTool(canonical) {
				t.Fatalf("%q must be recognized as host tool", canonical)
			}
			stripped, ok := ns.StripHostTool(canonical)
			if !ok || stripped != "read_file" {
				t.Fatalf("StripHostTool(%q) = (%q, %v)", canonical, stripped, ok)
			}
			legacy := "mcp_" + ns.Name() + "_read_file"
			if !ns.IsHostTool(legacy) {
				t.Fatalf("%q must be recognized as host tool", legacy)
			}
			if stripped, ok := ns.StripHostTool(legacy); !ok || stripped != "read_file" {
				t.Fatalf("StripHostTool(%q) = (%q, %v)", legacy, stripped, ok)
			}
			doubleWrapped := ns.Prefix() + canonical
			if _, ok := ns.StripHostTool(doubleWrapped); ok {
				t.Fatalf("double-wrapped %q must be rejected", doubleWrapped)
			}
			for _, bare := range []string{"mcp_status", "mcp_list_servers", "mcp__status"} {
				wrapped := ns.MCPToolName(bare)
				if !ns.IsHostTool(wrapped) {
					t.Fatalf("generated host tool %q must be recognized", wrapped)
				}
				if got, ok := ns.StripHostTool(wrapped); !ok || got != bare {
					t.Fatalf("StripHostTool(%q) = (%q, %v), want (%q, true)", wrapped, got, ok, bare)
				}
				if _, ok := ns.StripHostTool(ns.Prefix() + wrapped); ok {
					t.Fatalf("double-wrapped %q must be rejected", ns.Prefix()+wrapped)
				}
			}
			if ns.IsHostTool("mcp__other__read_file") {
				t.Fatal("foreign namespace must not be recognized")
			}
			if ns.IsHostTool("read_file") {
				t.Fatal("bare tool name must not be recognized as host tool")
			}
			if ns.MCPToolName("") != "" {
				t.Fatal("empty tool name must not produce an MCP prefix")
			}
		})
	}
	if DefaultHostToolNamespace == "sofa" {
		t.Fatal("default host tool namespace must not hardcode sofa")
	}
	unset := HostToolNamespace("  ")
	if unset.Name() != DefaultHostToolNamespace || unset.Prefix() != "mcp__nib_host__" {
		t.Fatalf("zero HostToolNamespace = (%q, %q)", unset.Name(), unset.Prefix())
	}
}

func TestCapabilitiesBuilder_StartupSelfCheck(t *testing.T) {
	t.Parallel()
	readTool := func(name string) *harnessv2.BuiltinToolSpec {
		return &harnessv2.BuiltinToolSpec{Name: name, Category: harnessv2.ToolCategory_TOOL_CATEGORY_READ}
	}
	invalid := []struct {
		name       string
		tools      []*harnessv2.BuiltinToolSpec
		wantSubstr string
	}{
		{name: "missing tools", tools: nil, wantSubstr: "at least one"},
		{name: "nil entry", tools: []*harnessv2.BuiltinToolSpec{nil}, wantSubstr: "nil"},
		{name: "empty name", tools: []*harnessv2.BuiltinToolSpec{{Category: harnessv2.ToolCategory_TOOL_CATEGORY_READ}}, wantSubstr: "empty name"},
		{name: "duplicate name", tools: []*harnessv2.BuiltinToolSpec{readTool("read_file"), readTool("read_file")}, wantSubstr: "duplicate"},
		{name: "unspecified category", tools: []*harnessv2.BuiltinToolSpec{readTool("ok"), {Name: "bad"}}, wantSubstr: "unspecified"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := (CapabilitiesBuilder{BuiltinTools: tc.tools}).Build()
			if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("Build() err = %v, want substring %q", err, tc.wantSubstr)
			}
		})
	}

	providers := []string{"openai", "anthropic"}
	tools := []*harnessv2.BuiltinToolSpec{
		{Name: "read_file", Category: harnessv2.ToolCategory_TOOL_CATEGORY_READ, PathArgKeys: []string{"path"}},
		{Name: "write_file", Category: harnessv2.ToolCategory_TOOL_CATEGORY_WRITE, PathArgKeys: []string{"path"}},
	}
	builder := CapabilitiesBuilder{
		HarnessName:             "test-harness",
		HarnessVersion:          "1.2.3",
		SupportedProviderTypes:  providers,
		SupportsSessionResume:   true,
		SupportsMcpServers:      true,
		SupportsMcpResources:    true,
		SupportsSkills:          true,
		SupportsSessionFork:     true,
		SupportsPostToolContext: true,
		BuiltinTools:            tools,
	}
	caps, err := builder.Build()
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}
	if caps.GetProtocolVersion() != ProtocolVersion {
		t.Fatalf("protocol_version = %d, want %d", caps.GetProtocolVersion(), ProtocolVersion)
	}
	if caps.GetHarnessName() != "test-harness" || caps.GetHarnessVersion() != "1.2.3" {
		t.Fatalf("harness identity = %q %q", caps.GetHarnessName(), caps.GetHarnessVersion())
	}
	if !caps.GetSupportsSessionResume() || !caps.GetSupportsMcpServers() || !caps.GetSupportsMcpResources() ||
		!caps.GetSupportsSkills() || !caps.GetSupportsSessionFork() || !caps.GetSupportsPostToolContext() {
		t.Fatal("capability flags not preserved")
	}
	if len(caps.GetBuiltinTools()) != 2 {
		t.Fatalf("builtin tools len = %d, want 2", len(caps.GetBuiltinTools()))
	}

	providers[0] = "mutated"
	tools[0].Name = "mutated"
	tools[0].PathArgKeys[0] = "mutated"
	if caps.GetSupportedProviderTypes()[0] != "openai" {
		t.Fatal("Build must defensively copy SupportedProviderTypes")
	}
	if caps.GetBuiltinTools()[0].GetName() != "read_file" || caps.GetBuiltinTools()[0].GetPathArgKeys()[0] != "path" {
		t.Fatal("Build must defensively copy BuiltinTools")
	}
}

func TestPipeChannelAndDrainBarrier_FIFOAndBarriers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pipe := NewPipeChannel[int]()
	for i := 1; i <= 3; i++ {
		if err := pipe.Push(i); err != nil {
			t.Fatalf("Push(%d): %v", i, err)
		}
	}
	for want := 1; want <= 3; want++ {
		got, err := pipe.Next(ctx)
		if err != nil || got != want {
			t.Fatalf("Next() = (%d, %v), want (%d, nil)", got, err, want)
		}
	}
	if err := pipe.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	if err := pipe.Close(); err != nil {
		t.Fatalf("second Close(): %v", err)
	}
	if err := pipe.Push(4); !errors.Is(err, ErrPipeClosed) {
		t.Fatalf("Push after Close err = %v, want ErrPipeClosed", err)
	}
	if _, err := pipe.Next(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("Next after Close+empty err = %v, want io.EOF", err)
	}
	select {
	case <-pipe.InjectBarrier():
	default:
		t.Fatal("InjectBarrier after consumer exited must already be closed")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	blocked := NewPipeChannel[int]()
	if _, err := blocked.Next(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next(canceled) err = %v, want context.Canceled", err)
	}

	barrier := NewDrainBarrier()
	first := NewPipeChannel[string]()
	second := NewPipeChannel[int]()
	if err := barrier.Register(first); err != nil {
		t.Fatalf("Register(first): %v", err)
	}
	if err := barrier.Register(first); !errors.Is(err, ErrDuplicatePipe) {
		t.Fatalf("duplicate Register err = %v, want ErrDuplicatePipe", err)
	}
	if err := barrier.Register(second); err != nil {
		t.Fatalf("Register(second): %v", err)
	}
	if err := barrier.Register(nil); !errors.Is(err, ErrNilPipeRegistration) {
		t.Fatalf("Register(nil) err = %v, want ErrNilPipeRegistration", err)
	}

	if err := first.Push("a"); err != nil {
		t.Fatal(err)
	}
	if err := second.Push(7); err != nil {
		t.Fatal(err)
	}
	drainDone := make(chan error, 1)
	go func() { drainDone <- barrier.Drain(ctx) }()

	gotFirst, err := first.Next(ctx)
	if err != nil || gotFirst != "a" {
		t.Fatalf("first.Next = (%q, %v), want (a, nil)", gotFirst, err)
	}
	gotSecond, err := second.Next(ctx)
	if err != nil || gotSecond != 7 {
		t.Fatalf("second.Next = (%d, %v), want (7, nil)", gotSecond, err)
	}
	firstTail := make(chan error, 1)
	go func() {
		_, nextErr := first.Next(ctx)
		firstTail <- nextErr
	}()
	secondTail := make(chan error, 1)
	go func() {
		_, nextErr := second.Next(ctx)
		secondTail <- nextErr
	}()
	select {
	case err := <-drainDone:
		if err != nil {
			t.Fatalf("Drain(): %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Drain did not complete after both pipes consumed barriers")
	}
	_ = first.Close()
	_ = second.Close()
	for name, tail := range map[string]chan error{"first": firstTail, "second": secondTail} {
		select {
		case err := <-tail:
			if !errors.Is(err, io.EOF) {
				t.Fatalf("%s.Next after close err = %v, want io.EOF", name, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s.Next did not observe close", name)
		}
	}

	stuck := NewDrainBarrier()
	stuckPipe := NewPipeChannel[int]()
	if err := stuck.Register(stuckPipe); err != nil {
		t.Fatal(err)
	}
	timeoutCtx, timeoutCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer timeoutCancel()
	if err := stuck.Drain(timeoutCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Drain without consumer err = %v, want context.DeadlineExceeded", err)
	}
}

func TestPipeChannel_EOFBarrierRace(t *testing.T) {
	t.Parallel()

	t.Run("barrier queued before consumer reaches EOF", func(t *testing.T) {
		pipe := NewPipeChannel[int]()
		if err := pipe.Close(); err != nil {
			t.Fatalf("Close(): %v", err)
		}
		barrier := pipe.InjectBarrier()
		start := make(chan struct{})
		exited := make(chan error, 1)
		go func() {
			<-start
			_, err := pipe.Next(context.Background())
			exited <- err
		}()
		close(start)
		if err := <-exited; !errors.Is(err, io.EOF) {
			t.Fatalf("Next() err = %v, want io.EOF", err)
		}
		select {
		case <-barrier:
		default:
			t.Fatal("barrier queued before EOF was stranded")
		}
	})

	t.Run("barrier injected after consumer observed EOF", func(t *testing.T) {
		pipe := NewPipeChannel[int]()
		if err := pipe.Close(); err != nil {
			t.Fatalf("Close(): %v", err)
		}
		if _, err := pipe.Next(context.Background()); !errors.Is(err, io.EOF) {
			t.Fatalf("Next() err = %v, want io.EOF", err)
		}
		barrier := pipe.InjectBarrier()
		select {
		case <-barrier:
		default:
			t.Fatal("barrier injected after consumer exited must already be closed")
		}
	})

	t.Run("concurrent barrier injection and EOF rendezvous", func(t *testing.T) {
		const rounds = 3
		for round := 0; round < rounds; round++ {
			pipe := NewPipeChannel[int]()
			if err := pipe.Close(); err != nil {
				t.Fatalf("round %d Close(): %v", round, err)
			}
			start := make(chan struct{})
			ready := make(chan struct{}, 2)
			exited := make(chan error, 1)
			barriers := make(chan (<-chan struct{}), 1)
			go func() {
				ready <- struct{}{}
				<-start
				_, err := pipe.Next(context.Background())
				exited <- err
			}()
			go func() {
				ready <- struct{}{}
				<-start
				barriers <- pipe.InjectBarrier()
			}()
			<-ready
			<-ready
			close(start)
			if err := <-exited; !errors.Is(err, io.EOF) {
				t.Fatalf("round %d Next() err = %v, want io.EOF", round, err)
			}
			barrier := <-barriers
			select {
			case <-barrier:
			default:
				t.Fatalf("round %d barrier stranded after sole consumer returned EOF", round)
			}
		}
	})
}

func TestTurnForwarder_ConcurrentEmptyToolCallIDsFollowWireOrder(t *testing.T) {
	t.Parallel()
	type toolCallResult struct {
		name string
		resp *harnessv2.InvokeHostToolResponse
		err  error
	}

	t.Run("bounded concurrent calls match wire order", func(t *testing.T) {
		ctx := context.Background()
		stream := newFakeTurnStream(ctx)
		fwd := NewTurnForwarder(stream)
		t.Cleanup(fwd.Close)

		const (
			rounds          = 3
			concurrentCalls = 3
		)
		for round := 0; round < rounds; round++ {
			start := make(chan struct{})
			ready := make(chan struct{}, concurrentCalls)
			results := make(chan toolCallResult, concurrentCalls)
			for i := 0; i < concurrentCalls; i++ {
				name := fmt.Sprintf("tool_%d_%d", round, i)
				go func() {
					ready <- struct{}{}
					<-start
					callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					resp, err := fwd.InvokeHostTool(callCtx, &harnessv2.InvokeHostToolRequest{ToolName: name})
					results <- toolCallResult{name: name, resp: resp, err: err}
				}()
			}
			for i := 0; i < concurrentCalls; i++ {
				<-ready
			}
			close(start)

			// Collect every in-flight request before replying so all waiters are
			// registered in wire order, then answer using that same order with the
			// empty tool_call_id preserved. FIFO routing must return each caller the
			// response produced by its own request.
			wireOrder := make([]string, 0, concurrentCalls)
			seen := make(map[string]struct{}, concurrentCalls)
			for i := 0; i < concurrentCalls; i++ {
				frame := waitFrame(t, stream)
				req := frame.GetInvokeHostTool()
				if req == nil {
					t.Fatalf("round %d frame %d: expected InvokeHostTool, got %T", round, i, frame.Payload)
				}
				if req.GetToolCallId() != "" {
					t.Fatalf("round %d frame %d: tool_call_id = %q, want empty", round, i, req.GetToolCallId())
				}
				if _, duplicate := seen[req.GetToolName()]; duplicate {
					t.Fatalf("round %d duplicate tool name on wire: %q", round, req.GetToolName())
				}
				seen[req.GetToolName()] = struct{}{}
				wireOrder = append(wireOrder, req.GetToolName())
			}
			for _, name := range wireOrder {
				reply := &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_InvokeHostToolResponse{
					InvokeHostToolResponse: &harnessv2.InvokeHostToolResponse{
						ToolCallId:       "",
						TextResultForLlm: name,
					},
				}}
				if err := fwd.HandleHostFrame(ctx, reply); err != nil {
					t.Fatalf("round %d HandleHostFrame(%q): %v", round, name, err)
				}
			}
			for i := 0; i < concurrentCalls; i++ {
				result := <-results
				if result.err != nil {
					t.Fatalf("round %d %s: %v", round, result.name, result.err)
				}
				if got := result.resp.GetTextResultForLlm(); got != result.name {
					t.Fatalf("round %d %s received %q", round, result.name, got)
				}
			}
		}
	})

	t.Run("response delivery interleaves with later in-flight send", func(t *testing.T) {
		ctx := context.Background()
		stream := newFakeTurnStream(ctx)
		fwd := NewTurnForwarder(stream)
		t.Cleanup(fwd.Close)

		secondSendEntered := make(chan struct{})
		releaseSecondSend := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(releaseSecondSend) })
		var sendSeq atomic.Int32
		stream.beforeSend = func(*harnessv2.PluginTurnFrame) {
			if sendSeq.Add(1) == 2 {
				close(secondSendEntered)
				<-releaseSecondSend
			}
		}

		start := make(chan struct{})
		ready := make(chan struct{}, 2)
		results := make(chan toolCallResult, 2)
		var wg sync.WaitGroup
		defer func() {
			releaseOnce()
			wg.Wait()
		}()
		for _, name := range []string{"first-tool", "second-tool"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ready <- struct{}{}
				<-start
				callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				resp, err := fwd.InvokeHostTool(callCtx, &harnessv2.InvokeHostToolRequest{ToolName: name})
				results <- toolCallResult{name: name, resp: resp, err: err}
			}()
		}
		<-ready
		<-ready
		close(start)

		// The second sender is paused inside Send while holding sendMu, after its
		// waiter was registered. Delivering the first response in this window must
		// reach the FIFO head waiter without waiting on the in-flight send.
		select {
		case <-secondSendEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("second send did not reach the rendezvous hook")
		}
		firstFrame := waitFrame(t, stream)
		firstReq := firstFrame.GetInvokeHostTool()
		if firstReq == nil || firstReq.GetToolCallId() != "" {
			t.Fatalf("first request must preserve empty tool_call_id, got %T", firstFrame.Payload)
		}
		if err := fwd.HandleHostFrame(ctx, &harnessv2.HostTurnFrame{
			Payload: &harnessv2.HostTurnFrame_InvokeHostToolResponse{
				InvokeHostToolResponse: &harnessv2.InvokeHostToolResponse{
					ToolCallId:       "",
					TextResultForLlm: firstReq.GetToolName(),
				},
			},
		}); err != nil {
			t.Fatalf("HandleHostFrame(first response): %v", err)
		}
		select {
		case result := <-results:
			if result.err != nil {
				t.Fatalf("%s: %v", result.name, result.err)
			}
			if result.name != firstReq.GetToolName() || result.resp.GetTextResultForLlm() != result.name {
				t.Fatalf("first response routed to %s (%q), want %s",
					result.name, result.resp.GetTextResultForLlm(), firstReq.GetToolName())
			}
		case <-time.After(3 * time.Second):
			t.Fatal("first response did not reach the head waiter while the second send was in flight")
		}

		releaseOnce()
		secondFrame := waitFrame(t, stream)
		secondReq := secondFrame.GetInvokeHostTool()
		if secondReq == nil || secondReq.GetToolCallId() != "" {
			t.Fatalf("second request must preserve empty tool_call_id, got %T", secondFrame.Payload)
		}
		if err := fwd.HandleHostFrame(ctx, &harnessv2.HostTurnFrame{
			Payload: &harnessv2.HostTurnFrame_InvokeHostToolResponse{
				InvokeHostToolResponse: &harnessv2.InvokeHostToolResponse{
					ToolCallId:       "",
					TextResultForLlm: secondReq.GetToolName(),
				},
			},
		}); err != nil {
			t.Fatalf("HandleHostFrame(second response): %v", err)
		}
		select {
		case result := <-results:
			if result.err != nil {
				t.Fatalf("%s: %v", result.name, result.err)
			}
			if result.name != secondReq.GetToolName() || result.resp.GetTextResultForLlm() != result.name {
				t.Fatalf("second response routed to %s (%q), want %s",
					result.name, result.resp.GetTextResultForLlm(), secondReq.GetToolName())
			}
		case <-time.After(3 * time.Second):
			t.Fatal("second response did not reach its waiter")
		}
		wg.Wait()
	})
}

func TestTurnForwarder_CanceledEmptyToolCallIDPreservesResponsePosition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stream := newFakeTurnStream(ctx)
	fwd := NewTurnForwarder(stream)
	t.Cleanup(fwd.Close)

	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	firstCh := make(chan invokeCallResult, 1)
	go func() {
		resp, err := fwd.InvokeHostTool(firstCtx, &harnessv2.InvokeHostToolRequest{ToolName: "first"})
		firstCh <- invokeCallResult{resp: resp, err: err}
	}()
	firstFrame := waitFrame(t, stream)
	firstReq := firstFrame.GetInvokeHostTool()
	if firstReq == nil || firstReq.GetToolCallId() != "" {
		t.Fatalf("first request must preserve empty tool_call_id, got %T", firstFrame.Payload)
	}
	cancelFirst()
	select {
	case result := <-firstCh:
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("first InvokeHostTool err = %v, want context.Canceled", result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for canceled first InvokeHostTool")
	}

	secondCtx, cancelSecond := context.WithTimeout(ctx, 3*time.Second)
	defer cancelSecond()
	secondCh := make(chan invokeCallResult, 1)
	go func() {
		resp, err := fwd.InvokeHostTool(secondCtx, &harnessv2.InvokeHostToolRequest{ToolName: "second"})
		secondCh <- invokeCallResult{resp: resp, err: err}
	}()
	secondFrame := waitFrame(t, stream)
	secondReq := secondFrame.GetInvokeHostTool()
	if secondReq == nil || secondReq.GetToolCallId() != "" {
		t.Fatalf("second request must preserve empty tool_call_id, got %T", secondFrame.Payload)
	}
	for _, text := range []string{"first-result", "second-result"} {
		reply := &harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_InvokeHostToolResponse{
			InvokeHostToolResponse: &harnessv2.InvokeHostToolResponse{ToolCallId: "", TextResultForLlm: text},
		}}
		if err := fwd.HandleHostFrame(ctx, reply); err != nil {
			t.Fatalf("HandleHostFrame(%q): %v", text, err)
		}
	}
	select {
	case result := <-secondCh:
		if result.err != nil {
			t.Fatalf("second InvokeHostTool: %v", result.err)
		}
		if got := result.resp.GetTextResultForLlm(); got != "second-result" {
			t.Fatalf("second InvokeHostTool received %q, want second-result", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second InvokeHostTool")
	}
}

func TestRegisterPipe_ValidationAndNilFrames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stream := newFakeTurnStream(ctx)
	fwd := NewTurnForwarder(stream)
	t.Cleanup(fwd.Close)

	identity := func(frame *harnessv2.PluginTurnFrame) (*harnessv2.PluginTurnFrame, error) {
		return frame, nil
	}
	pipe := NewPipeChannel[*harnessv2.PluginTurnFrame]()
	if err := RegisterPipe[int](nil, nil, nil); !errors.Is(err, ErrNilPipeRegistration) {
		t.Fatalf("RegisterPipe(nil) err = %v, want ErrNilPipeRegistration", err)
	}
	if err := RegisterPipe(fwd, (*PipeChannel[int])(nil), func(int) (*harnessv2.PluginTurnFrame, error) {
		return nil, nil
	}); !errors.Is(err, ErrNilPipeRegistration) {
		t.Fatalf("RegisterPipe(nil pipe) err = %v, want ErrNilPipeRegistration", err)
	}
	if err := RegisterPipe(fwd, pipe, nil); !errors.Is(err, ErrNilPipeRegistration) {
		t.Fatalf("RegisterPipe(nil encode) err = %v, want ErrNilPipeRegistration", err)
	}
	if err := RegisterPipe(fwd, pipe, identity); err != nil {
		t.Fatalf("RegisterPipe: %v", err)
	}
	if err := RegisterPipe(fwd, pipe, identity); !errors.Is(err, ErrDuplicatePipe) {
		t.Fatalf("duplicate RegisterPipe err = %v, want ErrDuplicatePipe", err)
	}
	if err := pipe.Push(nil); err != nil {
		t.Fatal(err)
	}
	if err := pipe.Push(&harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_Event{
		Event: &harnessv2.SessionEvent{EventId: "after-nil"},
	}}); err != nil {
		t.Fatal(err)
	}
	frame := waitFrame(t, stream)
	if event, ok := frame.Payload.(*harnessv2.PluginTurnFrame_Event); !ok || event.Event.GetEventId() != "after-nil" {
		t.Fatalf("nil encoded frame must be skipped, got %T", frame.Payload)
	}
}
