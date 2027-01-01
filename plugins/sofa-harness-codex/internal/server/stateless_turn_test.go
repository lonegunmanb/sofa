package server

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	nibsdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
)

// startTestTurn installs a real TurnForwarder and frame pipe for direct
// session tests, matching the production RunTurn wiring.
func startTestTurn(t *testing.T, sess *session, stream *fakeStream, turnID string) (*nibsdk.TurnForwarder, *nibsdk.PipeChannel[*harnessv2.PluginTurnFrame]) {
	t.Helper()
	forwarder := nibsdk.NewTurnForwarder(stream)
	pipe := nibsdk.NewPipeChannel[*harnessv2.PluginTurnFrame]()
	if err := forwarder.RegisterFramePipe(pipe); err != nil {
		t.Fatalf("RegisterFramePipe: %v", err)
	}
	forwarder.AddPreFlushHook(sess.flushPreFlush)
	gen := sess.beginTurn(stream, forwarder, pipe, turnID)
	t.Cleanup(func() {
		sess.endTurnFor(gen)
		forwarder.Close()
		_ = pipe.Close()
	})
	return forwarder, pipe
}

// newStatelessSession builds a minimal session without any in-flight ledger.
func newStatelessSession(t *testing.T, stream *fakeStream) *session {
	t.Helper()
	return &session{
		server:             newTestServer(t),
		id:                 "thread-stateless",
		scrubber:           newSecretScrubber(nil),
		toolNames:          map[string]string{},
		toolOutputStreamed: map[string]bool{},
	}
}

func drainSessionEvents(t *testing.T, sess *session, stream *fakeStream) []*harnessv2.PluginTurnFrame {
	t.Helper()
	sess.drainEvents(context.Background())
	return drainPluginFrames(stream)
}

func preToolFrame(t *testing.T, stream *fakeStream) *harnessv2.PreToolUseRequest {
	t.Helper()
	return stream.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
		return f.GetPreToolUse() != nil
	}).GetPreToolUse()
}

func postToolFrame(t *testing.T, stream *fakeStream) *harnessv2.PostToolUseRequest {
	t.Helper()
	return stream.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
		return f.GetPostToolUse() != nil
	}).GetPostToolUse()
}

func deliverPreDecision(forwarder *nibsdk.TurnForwarder, hookCallID string, allow bool) error {
	return forwarder.HandleHostFrame(context.Background(), &harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_PreToolUseDecision{
			PreToolUseDecision: &harnessv2.PreToolUseDecision{HookCallId: hookCallID, Allow: allow},
		},
	})
}

func deliverPostAck(forwarder *nibsdk.TurnForwarder, hookCallID, contextText string) error {
	return forwarder.HandleHostFrame(context.Background(), &harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_PostToolUseAck{
			PostToolUseAck: &harnessv2.PostToolUseAck{HookCallId: hookCallID, AdditionalContext: contextText},
		},
	})
}

func deliverHostToolResponse(forwarder *nibsdk.TurnForwarder, toolCallID string) error {
	return forwarder.HandleHostFrame(context.Background(), &harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_InvokeHostToolResponse{
			InvokeHostToolResponse: &harnessv2.InvokeHostToolResponse{
				ToolCallId:       toolCallID,
				ResultType:       harnessv2.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS,
				TextResultForLlm: `{"accepted":true}`,
			},
		},
	})
}

func TestStatelessNativeToolCallIDForwardedVerbatim(t *testing.T) {
	base := newFakeStream(context.Background())
	sess := newStatelessSession(t, base)
	forwarder, _ := startTestTurn(t, sess, base, "turn-native")

	done := make(chan controlResponse, 1)
	go func() {
		done <- sess.gateTool(context.Background(), controlRequest{
			Op: opPreToolUse, Tool: "shell", CallID: "hook-pre-7", HookID: "",
			Args: json.RawMessage(`{"cmd":"make test"}`),
		})
	}()
	pre := preToolFrame(t, base)
	if pre.GetToolCallId() != "hook-pre-7" {
		t.Fatalf("pre tool_call_id = %q, want hook-pre-7", pre.GetToolCallId())
	}
	if pre.GetHookCallId() == "" {
		t.Fatal("SDK must assign an RPC hook_call_id when the hook passes empty")
	}
	if err := deliverPreDecision(forwarder, pre.GetHookCallId(), true); err != nil {
		t.Fatalf("deliverPreDecision: %v", err)
	}
	resp := <-done
	if !resp.Allow || !resp.OK {
		t.Fatalf("gate response = %+v", resp)
	}

	postDone := make(chan controlResponse, 1)
	go func() {
		postDone <- sess.afterTool(context.Background(), controlRequest{
			Op: opPostToolUse, Tool: "shell", CallID: "hook-pre-7", HookID: "",
			Args: json.RawMessage(`{"cmd":"make test"}`),
		})
	}()
	post := postToolFrame(t, base)
	if post.GetToolCallId() != "hook-pre-7" {
		t.Fatalf("post tool_call_id = %q, want hook-pre-7", post.GetToolCallId())
	}
	if post.GetHookCallId() == pre.GetHookCallId() {
		t.Fatalf("post reused hook_call_id %q", post.GetHookCallId())
	}
	if string(post.GetArgumentsJson()) != `{"cmd":"make test"}` {
		t.Fatalf("post args = %s", post.GetArgumentsJson())
	}
	if err := deliverPostAck(forwarder, post.GetHookCallId(), "remember"); err != nil {
		t.Fatalf("deliverPostAck: %v", err)
	}
	postResp := <-postDone
	if !postResp.OK || postResp.Context != "remember" {
		t.Fatalf("afterTool = %+v, want additional context", postResp)
	}
}

func TestStatelessEmptyToolCallIDNeverForged(t *testing.T) {
	base := newFakeStream(context.Background())
	sess := newStatelessSession(t, base)
	forwarder, _ := startTestTurn(t, sess, base, "turn-empty")

	results := make(chan controlResponse, 2)
	for i := 0; i < 2; i++ {
		go func() {
			results <- sess.gateTool(context.Background(), controlRequest{
				Op: opPreToolUse, Tool: "shell", CallID: "", HookID: "",
			})
		}()
	}
	hookIDs := make([]string, 0, 2)
	for i := 0; i < 2; i++ {
		pre := preToolFrame(t, base)
		if pre.GetToolCallId() != "" {
			t.Fatalf("empty tool_call_id was forged as %q", pre.GetToolCallId())
		}
		if pre.GetHookCallId() == "" {
			t.Fatal("empty tool_call_id must still get a unique RPC hook_call_id")
		}
		hookIDs = append(hookIDs, pre.GetHookCallId())
		if err := deliverPreDecision(forwarder, pre.GetHookCallId(), i == 0); err != nil {
			t.Fatalf("deliverPreDecision: %v", err)
		}
	}
	if hookIDs[0] == hookIDs[1] {
		t.Fatalf("concurrent empty hook_call_ids collided: %q", hookIDs[0])
	}
	allowed := 0
	for i := 0; i < 2; i++ {
		resp := <-results
		if resp.Allow {
			allowed++
		}
	}
	if allowed != 1 {
		t.Fatalf("decisions routed incorrectly: allowed=%d, want 1", allowed)
	}

	postDone := make(chan controlResponse, 1)
	go func() {
		postDone <- sess.afterTool(context.Background(), controlRequest{
			Op: opPostToolUse, Tool: "shell", CallID: "", HookID: "",
		})
	}()
	post := postToolFrame(t, base)
	if post.GetToolCallId() != "" {
		t.Fatalf("empty post tool_call_id was forged as %q", post.GetToolCallId())
	}
	if post.GetHookCallId() == "" {
		t.Fatal("post must receive an SDK-generated hook_call_id")
	}
	if err := deliverPostAck(forwarder, post.GetHookCallId(), ""); err != nil {
		t.Fatalf("deliverPostAck: %v", err)
	}
	<-postDone
}

func TestStatelessHookObservationsUseHookChannelAndSubagentID(t *testing.T) {
	base := newFakeStream(context.Background())
	sess := newStatelessSession(t, base)
	forwarder, _ := startTestTurn(t, sess, base, "turn-subagent")

	done := make(chan controlResponse, 1)
	go func() {
		done <- sess.gateTool(context.Background(), controlRequest{
			Op: opPreToolUse, Tool: "shell", CallID: "call-child", HookID: "hook-child",
			SessionID: "child-thread-1",
		})
	}()
	pre := preToolFrame(t, base)
	if pre.GetChannel() != harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK {
		t.Fatalf("channel = %v, want HOOK", pre.GetChannel())
	}
	if pre.GetSubagentId() != "child-thread-1" {
		t.Fatalf("subagent_id = %q, want child-thread-1", pre.GetSubagentId())
	}
	if err := deliverPreDecision(forwarder, pre.GetHookCallId(), true); err != nil {
		t.Fatalf("deliverPreDecision: %v", err)
	}
	<-done

	mainDone := make(chan controlResponse, 1)
	go func() {
		mainDone <- sess.gateTool(context.Background(), controlRequest{
			Op: opPreToolUse, Tool: "shell", CallID: "call-main", HookID: "hook-main",
			SessionID: "thread-stateless",
		})
	}()
	mainPre := preToolFrame(t, base)
	if mainPre.GetSubagentId() != "" {
		t.Fatalf("main-thread subagent_id = %q, want empty", mainPre.GetSubagentId())
	}
	if err := deliverPreDecision(forwarder, mainPre.GetHookCallId(), true); err != nil {
		t.Fatalf("deliverPreDecision: %v", err)
	}
	<-mainDone
}

func TestStatelessHostToolInvokePreservesNativeIDAndFIFO(t *testing.T) {
	base := newFakeStream(context.Background())
	sess := newStatelessSession(t, base)
	forwarder, _ := startTestTurn(t, sess, base, "turn-host-tool")
	sess.hostTools = []*harnessv2.HostToolSpec{{Name: "sofa_complete_work"}}

	first := make(chan controlResponse, 1)
	second := make(chan controlResponse, 1)
	go func() {
		first <- sess.callHostTool(controlRequest{
			Op: opCallTool, Tool: "sofa_complete_work", CallID: "", Args: json.RawMessage(`{"summary":"empty-id"}`),
		})
	}()
	invokeEmpty := base.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
		return f.GetInvokeHostTool() != nil
	}).GetInvokeHostTool()
	if invokeEmpty.GetToolCallId() != "" {
		t.Fatalf("empty host-tool id was forged as %q", invokeEmpty.GetToolCallId())
	}

	go func() {
		second <- sess.callHostTool(controlRequest{
			Op: opCallTool, Tool: "sofa_complete_work", CallID: "complete-1", Args: json.RawMessage(`{"summary":"native-id"}`),
		})
	}()
	invokeNative := base.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
		return f.GetInvokeHostTool() != nil
	}).GetInvokeHostTool()
	if invokeNative.GetToolCallId() != "complete-1" {
		t.Fatalf("native host-tool id = %q, want complete-1", invokeNative.GetToolCallId())
	}

	if err := deliverHostToolResponse(forwarder, ""); err != nil {
		t.Fatalf("deliverHostToolResponse(empty): %v", err)
	}
	if err := deliverHostToolResponse(forwarder, "complete-1"); err != nil {
		t.Fatalf("deliverHostToolResponse(native): %v", err)
	}
	for _, ch := range []chan controlResponse{first, second} {
		select {
		case resp := <-ch:
			if !resp.OK || resp.Error != "" {
				t.Fatalf("callHostTool = %+v", resp)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("callHostTool did not complete")
		}
	}
}

func TestStatelessItemEventsUseNativeIDWithoutSyntheticPostToolUse(t *testing.T) {
	base := newFakeStream(context.Background())
	sess := newStatelessSession(t, base)
	_, _ = startTestTurn(t, sess, base, "turn-items")

	sess.handleItem(true, appserver.ThreadItem{
		ID: "item-99", Type: "commandExecution", Command: json.RawMessage(`["ls"]`), Status: "inProgress",
	})
	sess.handleItem(false, appserver.ThreadItem{
		ID: "item-99", Type: "commandExecution", Command: json.RawMessage(`["ls"]`), Status: "completed", ExitCode: intPtr(0),
	})
	frames := drainSessionEvents(t, sess, base)
	var sawStart, sawComplete bool
	for _, frame := range frames {
		if post := frame.GetPostToolUse(); post != nil {
			t.Fatalf("item lifecycle synthesized PostToolUse: %+v", post)
		}
		event := frame.GetEvent()
		if event == nil {
			continue
		}
		switch event.GetKind() {
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START:
			sawStart = sawStart || event.GetToolCallId() == "item-99"
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE:
			sawComplete = sawComplete || event.GetToolCallId() == "item-99"
		}
	}
	if !sawStart || !sawComplete {
		t.Fatalf("missing native item events: start=%v complete=%v", sawStart, sawComplete)
	}
}

func TestStatelessHandleItemEmitsNoPreToolWarning(t *testing.T) {
	base := newFakeStream(context.Background())
	sess := newStatelessSession(t, base)
	_, _ = startTestTurn(t, sess, base, "turn-warning")
	sess.handleItem(true, appserver.ThreadItem{ID: "item-no-hook", Type: "commandExecution", Status: "inProgress"})
	for _, frame := range drainSessionEvents(t, sess, base) {
		event := frame.GetEvent()
		if event == nil {
			continue
		}
		if event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING {
			t.Fatalf("local pre-tool ledger warning emitted: %+v", event)
		}
	}
}

func TestStatelessObservePostToolContextReturnedPerCall(t *testing.T) {
	base := newFakeStream(context.Background())
	sess := newStatelessSession(t, base)
	forwarder, _ := startTestTurn(t, sess, base, "turn-post-context")

	for i, want := range []string{"first", "second"} {
		done := make(chan controlResponse, 1)
		go func() {
			done <- sess.afterTool(context.Background(), controlRequest{
				Op: opPostToolUse, Tool: "Bash", CallID: "call-c", HookID: "",
			})
		}()
		post := postToolFrame(t, base)
		if post.GetToolCallId() != "call-c" {
			t.Fatalf("post tool_call_id = %q, want call-c", post.GetToolCallId())
		}
		if err := deliverPostAck(forwarder, post.GetHookCallId(), want); err != nil {
			t.Fatalf("deliverPostAck: %v", err)
		}
		resp := <-done
		if resp.Context != want {
			t.Fatalf("context[%d] = %q, want %q", i, resp.Context, want)
		}
	}
}

type flushFenceProbe struct {
	entered chan struct{}
	release chan struct{}
}

func (p *flushFenceProbe) FlushStdoutFence(context.Context) error {
	close(p.entered)
	<-p.release
	return nil
}

func (p *flushFenceProbe) Call(context.Context, string, any, any) error { return nil }
func (p *flushFenceProbe) CallLocked(context.Context, string, any, any, sync.Locker, func() bool) error {
	return nil
}
func (p *flushFenceProbe) Close() error   { return nil }
func (p *flushFenceProbe) Stderr() string { return "" }
func (p *flushFenceProbe) Alive() bool    { return true }

func TestCodexStatelessForwarding_Adversarial(t *testing.T) {
	const secret = "sk-live-forwarding-secret-1234567890"

	t.Run("pre_and_post_scrub_identically_and_default_empty_args", func(t *testing.T) {
		base := newFakeStream(context.Background())
		sess := newStatelessSession(t, base)
		sess.scrubber = newSecretScrubber([]string{secret})
		forwarder, _ := startTestTurn(t, sess, base, "turn-scrub")

		rawArgs := json.RawMessage(`{"cmd":"echo ` + secret + `"}`)
		preDone := make(chan controlResponse, 1)
		go func() {
			preDone <- sess.gateTool(context.Background(), controlRequest{
				Op: opPreToolUse, Tool: "shell", CallID: "call-scrub", Args: rawArgs,
				Error: "failed with " + secret,
			})
		}()
		pre := preToolFrame(t, base)
		preArgs := string(pre.GetArgumentsJson())
		if strings.Contains(preArgs, secret) || !strings.Contains(preArgs, "[REDACTED]") {
			t.Fatalf("pre args leaked secret: %s", preArgs)
		}
		if err := deliverPreDecision(forwarder, pre.GetHookCallId(), true); err != nil {
			t.Fatalf("deliverPreDecision: %v", err)
		}
		<-preDone

		postDone := make(chan controlResponse, 1)
		go func() {
			postDone <- sess.afterTool(context.Background(), controlRequest{
				Op: opPostToolUse, Tool: "shell", CallID: "call-scrub", Args: rawArgs,
				Error: "failed with " + secret,
			})
		}()
		post := postToolFrame(t, base)
		if string(post.GetArgumentsJson()) != preArgs {
			t.Fatalf("pre args %q != post args %q", preArgs, post.GetArgumentsJson())
		}
		if strings.Contains(post.GetErrorMessage(), secret) || !strings.Contains(post.GetErrorMessage(), "[REDACTED]") {
			t.Fatalf("post error leaked secret: %q", post.GetErrorMessage())
		}
		if err := deliverPostAck(forwarder, post.GetHookCallId(), ""); err != nil {
			t.Fatalf("deliverPostAck: %v", err)
		}
		<-postDone

		emptyDone := make(chan controlResponse, 1)
		go func() {
			emptyDone <- sess.afterTool(context.Background(), controlRequest{
				Op: opPostToolUse, Tool: "shell", CallID: "call-empty-args",
			})
		}()
		emptyPost := postToolFrame(t, base)
		if string(emptyPost.GetArgumentsJson()) != `{}` {
			t.Fatalf("empty post args = %q, want {}", emptyPost.GetArgumentsJson())
		}
		if err := deliverPostAck(forwarder, emptyPost.GetHookCallId(), ""); err != nil {
			t.Fatalf("deliverPostAck(empty): %v", err)
		}
		<-emptyDone
	})

	t.Run("host_tool_args_forwarded_unmodified_and_empty_defaults", func(t *testing.T) {
		base := newFakeStream(context.Background())
		sess := newStatelessSession(t, base)
		sess.scrubber = newSecretScrubber([]string{secret})
		forwarder, _ := startTestTurn(t, sess, base, "turn-host-scrub")
		sess.hostTools = []*harnessv2.HostToolSpec{{Name: "sofa_complete_work"}}

		call := func(args json.RawMessage, wantArgs string) {
			done := make(chan controlResponse, 1)
			go func() {
				done <- sess.callHostTool(controlRequest{
					Op: opCallTool, Tool: "sofa_complete_work", CallID: "host-scrub", Args: args,
				})
			}()
			invoke := base.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool {
				return f.GetInvokeHostTool() != nil
			}).GetInvokeHostTool()
			got := string(invoke.GetArgumentsJson())
			if got != wantArgs {
				t.Fatalf("host tool args = %q, want %q verbatim", got, wantArgs)
			}
			if err := deliverHostToolResponse(forwarder, invoke.GetToolCallId()); err != nil {
				t.Fatalf("deliverHostToolResponse: %v", err)
			}
			if resp := <-done; !resp.OK {
				t.Fatalf("callHostTool = %+v", resp)
			}
		}
		call(json.RawMessage(`{"summary":"`+secret+`"}`), `{"summary":"`+secret+`"}`)
		call(json.RawMessage(`{"path":"ghp_abcdefghijklmnopqrstuvwxyz0123456789.txt"}`), `{"path":"ghp_abcdefghijklmnopqrstuvwxyz0123456789.txt"}`)
		call(nil, `{}`)
	})

	t.Run("repeated_native_id_is_never_deduplicated_or_suppressed", func(t *testing.T) {
		base := newFakeStream(context.Background())
		sess := newStatelessSession(t, base)
		forwarder, _ := startTestTurn(t, sess, base, "turn-dedup")

		hookIDs := make([]string, 0, 2)
		for i := 0; i < 2; i++ {
			done := make(chan controlResponse, 1)
			go func() {
				done <- sess.gateTool(context.Background(), controlRequest{
					Op: opPreToolUse, Tool: "shell", CallID: "call-repeat",
				})
			}()
			pre := preToolFrame(t, base)
			if pre.GetToolCallId() != "call-repeat" {
				t.Fatalf("tool_call_id = %q", pre.GetToolCallId())
			}
			hookIDs = append(hookIDs, pre.GetHookCallId())
			if err := deliverPreDecision(forwarder, pre.GetHookCallId(), true); err != nil {
				t.Fatalf("deliverPreDecision: %v", err)
			}
			<-done
		}
		if hookIDs[0] == hookIDs[1] {
			t.Fatalf("repeated hook calls reused hook_call_id %q", hookIDs[0])
		}

		postDone := make(chan struct{}, 2)
		for i := 0; i < 2; i++ {
			go func() {
				_ = sess.afterTool(context.Background(), controlRequest{
					Op: opPostToolUse, Tool: "shell", CallID: "call-repeat",
				})
				postDone <- struct{}{}
			}()
			post := postToolFrame(t, base)
			if err := deliverPostAck(forwarder, post.GetHookCallId(), ""); err != nil {
				t.Fatalf("deliverPostAck: %v", err)
			}
			<-postDone
		}

		sess.handleItem(false, appserver.ThreadItem{
			ID: "call-repeat", Type: "commandExecution", Command: json.RawMessage(`["ls"]`),
			Status: "completed", Output: json.RawMessage(`{"exitCode":0}`),
		})
		sawComplete := false
		for _, frame := range drainSessionEvents(t, sess, base) {
			if event := frame.GetEvent(); event != nil &&
				event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE &&
				event.GetToolCallId() == "call-repeat" {
				sawComplete = true
			}
		}
		if !sawComplete {
			t.Fatal("item completion was suppressed because the native ID repeated")
		}
	})

	t.Run("nil_forwarder_fails_open_for_gates_and_errors_host_tool", func(t *testing.T) {
		base := newFakeStream(context.Background())
		sess := newStatelessSession(t, base)
		sess.hostTools = []*harnessv2.HostToolSpec{{Name: "sofa_complete_work"}}

		if resp := sess.gateTool(context.Background(), controlRequest{Op: opPreToolUse, Tool: "shell"}); !resp.Allow || !resp.OK {
			t.Fatalf("gate without turn = %+v, want fail-open allow", resp)
		}
		if resp := sess.afterTool(context.Background(), controlRequest{Op: opPostToolUse, Tool: "shell"}); !resp.OK {
			t.Fatalf("post without turn = %+v, want OK", resp)
		}
		if resp := sess.callHostTool(controlRequest{Op: opCallTool, Tool: "sofa_complete_work"}); resp.OK || !strings.Contains(resp.Error, "no active turn") {
			t.Fatalf("host tool without turn = %+v, want no-active-turn error", resp)
		}
		sess.handleItem(true, appserver.ThreadItem{ID: "item-no-turn", Type: "commandExecution", Status: "inProgress"})
	})

	t.Run("subagent_id_is_trimmed_and_utf8_sanitized", func(t *testing.T) {
		base := newFakeStream(context.Background())
		sess := newStatelessSession(t, base)
		forwarder, _ := startTestTurn(t, sess, base, "turn-sub-sanitize")
		done := make(chan controlResponse, 1)
		go func() {
			done <- sess.gateTool(context.Background(), controlRequest{
				Op: opPreToolUse, Tool: "shell", CallID: "call-sub",
				SessionID: " child-bad-\xff ",
			})
		}()
		pre := preToolFrame(t, base)
		if pre.GetSubagentId() != "child-bad-\uFFFD" {
			t.Fatalf("subagent_id = %q, want trimmed UTF-8 sanitized child id", pre.GetSubagentId())
		}
		if err := deliverPreDecision(forwarder, pre.GetHookCallId(), true); err != nil {
			t.Fatalf("deliverPreDecision: %v", err)
		}
		<-done
	})

	t.Run("flush_fence_precedes_event_drain_and_ack", func(t *testing.T) {
		base := newFakeStream(context.Background())
		sess := newStatelessSession(t, base)
		probe := &flushFenceProbe{entered: make(chan struct{}), release: make(chan struct{})}
		sess.setClient(probe)
		forwarder, _ := startTestTurn(t, sess, base, "turn-flush-order")

		sess.handleItem(true, appserver.ThreadItem{ID: "item-flush", Type: "commandExecution", Status: "inProgress"})
		flushDone := make(chan error, 1)
		go func() {
			flushDone <- forwarder.HandleFlushRequest(context.Background(), &harnessv2.FlushRequest{FlushId: "flush-order-1"})
		}()
		select {
		case <-probe.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("pre-flush hook never called FlushStdoutFence")
		}
		event := base.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool { return f.GetEvent() != nil })
		if event.GetEvent().GetToolCallId() != "item-flush" {
			t.Fatalf("event = %+v", event.GetEvent())
		}
		select {
		case frame := <-base.sent:
			t.Fatalf("frame sent before flush fence completed: %+v", frame)
		default:
		}
		close(probe.release)
		if err := <-flushDone; err != nil {
			t.Fatalf("HandleFlushRequest: %v", err)
		}
		ack := base.waitFrame(t, func(f *harnessv2.PluginTurnFrame) bool { return f.GetFlushAck() != nil })
		if ack.GetFlushAck().GetFlushId() != "flush-order-1" {
			t.Fatalf("FlushAck = %+v", ack.GetFlushAck())
		}
	})
}
