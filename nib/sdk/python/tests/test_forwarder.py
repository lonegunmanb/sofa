from __future__ import annotations

import asyncio
import contextlib
import unittest
from pathlib import Path

try:
    import grpc
    import pytest
except ModuleNotFoundError as exc:
    raise unittest.SkipTest(f"optional test dependencies unavailable: {exc}") from exc

from nib_harness_sdk import (
    BaseHarnessServicer,
    BuiltinTool,
    HostToolNamespace,
    build_capabilities,
    harness_pb2,
    harness_pb2_grpc,
)
from nib_harness_sdk.forwarder import AsyncPipeQueue, AsyncTurnForwarder


class RecordingWriter:
    def __init__(self, delay: float = 0.0) -> None:
        self.frames: list[harness_pb2.PluginTurnFrame] = []
        self.delay = delay
        self.active = 0
        self.max_active = 0

    async def __call__(self, frame: harness_pb2.PluginTurnFrame) -> None:
        self.active += 1
        self.max_active = max(self.max_active, self.active)
        try:
            if self.delay:
                await asyncio.sleep(self.delay)
            copy = harness_pb2.PluginTurnFrame()
            copy.CopyFrom(frame)
            self.frames.append(copy)
        finally:
            self.active -= 1


def test_build_capabilities_validates_builtin_tools():
    tools = [
        BuiltinTool("Read", harness_pb2.TOOL_CATEGORY_READ, path_arg_keys=("path",)),
        BuiltinTool("Write", "TOOL_CATEGORY_WRITE"),
        BuiltinTool("Bash", harness_pb2.TOOL_CATEGORY_EXEC, expects_stream_start=True),
        BuiltinTool("Todo", "META"),
    ]
    capabilities = build_capabilities(
        harness_name="demo",
        harness_version="1.2.3",
        builtin_tools=tools,
        supports_session_fork=True,
        supports_post_tool_context=True,
    )
    assert capabilities.protocol_version == 2
    assert capabilities.harness_name == "demo"
    assert capabilities.harness_version == "1.2.3"
    assert capabilities.supports_session_fork is True
    assert capabilities.supports_post_tool_context is True
    assert [tool.name for tool in capabilities.builtin_tools] == ["Read", "Write", "Bash", "Todo"]
    assert capabilities.builtin_tools[2].expects_stream_start is True
    assert capabilities.builtin_tools[0].category == harness_pb2.TOOL_CATEGORY_READ


def test_build_capabilities_rejects_invalid_manifests():
    with pytest.raises(ValueError):
        build_capabilities(
            harness_name="demo",
            harness_version="1",
            protocol_version=1,
            builtin_tools=[],
        )
    with pytest.raises(ValueError):
        build_capabilities(harness_name="", harness_version="1")
    with pytest.raises(TypeError):
        build_capabilities(
            harness_name="demo",
            harness_version="1",
            supported_provider_types="openai",
        )
    with pytest.raises(ValueError):
        build_capabilities(
            harness_name="demo",
            harness_version="1",
            builtin_tools=[
                BuiltinTool("Read", harness_pb2.TOOL_CATEGORY_READ),
                BuiltinTool("Read", harness_pb2.TOOL_CATEGORY_WRITE),
            ],
        )
    with pytest.raises(ValueError):
        build_capabilities(
            harness_name="demo",
            harness_version="1",
            builtin_tools=[BuiltinTool("Read", harness_pb2.TOOL_CATEGORY_UNSPECIFIED)],
        )
    with pytest.raises(ValueError):
        build_capabilities(
            harness_name="demo",
            harness_version="1",
            builtin_tools=[BuiltinTool("   ", harness_pb2.TOOL_CATEGORY_READ)],
        )
    with pytest.raises(ValueError):
        build_capabilities(
            harness_name="demo",
            harness_version="1",
            builtin_tools=[BuiltinTool("Bad", "NOT_A_CATEGORY")],
        )


def test_build_capabilities_serializes_supported_provider_types():
    capabilities = build_capabilities(
        harness_name="demo",
        harness_version="1.0.0",
        supported_provider_types=["openai", "azure"],
    )
    assert list(capabilities.supported_provider_types) == ["openai", "azure"]
    wire = harness_pb2.GetCapabilitiesResponse()
    wire.ParseFromString(capabilities.SerializeToString())
    assert list(wire.supported_provider_types) == ["openai", "azure"]


def test_host_tool_namespace_dual_format_and_default():
    default = HostToolNamespace("")
    assert default.namespace == "nib_host"
    assert default.prefix == "mcp__nib_host__"
    assert default.underscore_prefix == "mcp_nib_host_"
    assert default.qualify("bash") == "mcp__nib_host__bash"
    assert default.host_tool_name("Read") == "mcp__nib_host__Read"
    assert default.is_host_tool("mcp__nib_host__bash") is True
    assert default.is_host_tool("mcp_nib_host_bash") is True
    assert default.strip_prefix("mcp__nib_host__bash") == "bash"
    assert default.strip_prefix("mcp_nib_host_bash") == "bash"
    assert default.strip_prefix("bash") is None
    assert default.strip("bash") == "bash"
    assert default.is_host_tool("mcp__other__bash") is False
    assert default.is_double_wrapped("mcp__nib_host__mcp__nib_host__bash") is True
    assert default.is_double_wrapped("mcp__nib_host__bash") is False

    custom = HostToolNamespace("acme")
    assert custom.namespace == "acme"
    assert custom.qualify("mcp__acme__tool") == "mcp__acme__tool"
    assert custom.qualify("mcp_acme_tool") == "mcp__acme__tool"
    assert custom.strip_prefix("mcp_acme_tool") == "tool"
    assert custom.is_host_tool("mcp__nib_host__tool") is False
    assert custom.is_host_tool("mcp__acme__") is True


def test_base_servicer_resolves_namespace_and_capabilities():
    capabilities = build_capabilities(harness_name="demo", harness_version="1")
    servicer = BaseHarnessServicer(capabilities)
    assert servicer.capabilities.protocol_version == 2
    assert servicer.resolve_host_tool_namespace(harness_pb2.OpenSessionRequest()).namespace == "nib_host"
    request = harness_pb2.OpenSessionRequest(host_tool_namespace="custom_ns")
    assert servicer.resolve_host_tool_namespace(request).namespace == "custom_ns"
    assert servicer.resolve_host_tool_namespace("custom_ns").namespace == "custom_ns"
    assert servicer.resolve_host_tool_namespace(None).namespace == "nib_host"


async def test_hook_and_host_tool_routing_preserves_empty_tool_call_id():
    writer = RecordingWriter()
    forwarder = AsyncTurnForwarder(writer)
    namespace = HostToolNamespace("")

    pre_task = asyncio.create_task(
        forwarder.observe_pre_tool(
            namespace.qualify("bash"),
            tool_call_id="",
            arguments_json=b'{"cmd":"ls"}',
            tool_category=harness_pb2.TOOL_CATEGORY_EXEC,
            channel=harness_pb2.OBSERVATION_CHANNEL_HOOK,
        )
    )
    await asyncio.sleep(0)
    await asyncio.sleep(0)
    assert writer.frames
    pre_frame = writer.frames[-1]
    assert pre_frame.WhichOneof("payload") == "pre_tool_use"
    pre_req = pre_frame.pre_tool_use
    assert pre_req.tool_call_id == ""
    assert pre_req.hook_call_id
    assert pre_req.tool_name == "mcp__nib_host__bash"
    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(
            pre_tool_use_decision=harness_pb2.PreToolUseDecision(
                hook_call_id=pre_req.hook_call_id,
                allow=False,
                deny_reason="blocked",
            )
        )
    )
    decision = await pre_task
    assert decision.allow is False
    assert decision.deny_reason == "blocked"

    post_task = asyncio.create_task(
        forwarder.observe_post_tool(
            "bash",
            tool_call_id="tc-7",
            succeeded=False,
            error_message="boom",
            exit_code=2,
            channel=harness_pb2.OBSERVATION_CHANNEL_STREAM,
        )
    )
    await asyncio.sleep(0)
    await asyncio.sleep(0)
    post_req = writer.frames[-1].post_tool_use
    assert post_req.tool_call_id == "tc-7"
    assert post_req.hook_call_id != pre_req.hook_call_id
    assert post_req.has_exit_code is True
    assert post_req.exit_code == 2
    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(
            post_tool_use_ack=harness_pb2.PostToolUseAck(
                hook_call_id=post_req.hook_call_id,
                additional_context="note",
            )
        )
    )
    ack = await post_task
    assert ack.additional_context == "note"


async def test_empty_tool_call_id_passthrough_and_fifo_fallback():
    writer = RecordingWriter()
    forwarder = AsyncTurnForwarder(writer)
    first = asyncio.create_task(
        forwarder.invoke_host_tool("host_lookup", b'{"q":1}', tool_call_id="")
    )
    second = asyncio.create_task(
        forwarder.invoke_host_tool("host_lookup", b'{"q":2}', tool_call_id="")
    )
    await asyncio.sleep(0)
    await asyncio.sleep(0)
    await asyncio.sleep(0)
    requests = [f.invoke_host_tool for f in writer.frames if f.WhichOneof("payload") == "invoke_host_tool"]
    assert len(requests) == 2
    assert all(req.tool_call_id == "" for req in requests)

    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(
            invoke_host_tool_response=harness_pb2.InvokeHostToolResponse(
                tool_call_id="",
                result_type=harness_pb2.HOST_TOOL_RESULT_TYPE_SUCCESS,
                text_result_for_llm="one",
            )
        )
    )
    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(
            invoke_host_tool_response=harness_pb2.InvokeHostToolResponse(
                tool_call_id="",
                result_type=harness_pb2.HOST_TOOL_RESULT_TYPE_FAILURE,
                text_result_for_llm="two",
            )
        )
    )
    assert (await first).text_result_for_llm == "one"
    assert (await second).text_result_for_llm == "two"


async def test_host_tool_keyed_routing_and_mismatch_fail_closed():
    writer = RecordingWriter()
    forwarder = AsyncTurnForwarder(writer)
    task_a = asyncio.create_task(
        forwarder.invoke_host_tool("host_a", b"{}", tool_call_id="tc-a")
    )
    task_b = asyncio.create_task(
        forwarder.invoke_host_tool("host_b", b"{}", tool_call_id="tc-b")
    )
    await asyncio.sleep(0)
    await asyncio.sleep(0)
    await asyncio.sleep(0)
    await forwarder.handle_host_frame(
        harness_pb2.InvokeHostToolResponse(
            tool_call_id="unknown",
            result_type=harness_pb2.HOST_TOOL_RESULT_TYPE_SUCCESS,
            text_result_for_llm="wrong",
        )
    )
    assert not task_a.done() and not task_b.done()
    await forwarder.handle_host_frame(
        harness_pb2.InvokeHostToolResponse(
            tool_call_id="tc-b",
            result_type=harness_pb2.HOST_TOOL_RESULT_TYPE_SUCCESS,
            text_result_for_llm="b",
        )
    )
    assert (await task_b).text_result_for_llm == "b"
    await forwarder.handle_host_frame(
        harness_pb2.InvokeHostToolResponse(
            tool_call_id="tc-a",
            result_type=harness_pb2.HOST_TOOL_RESULT_TYPE_SUCCESS,
            text_result_for_llm="a",
        )
    )
    assert (await task_a).text_result_for_llm == "a"


async def test_stale_keyed_hook_decision_does_not_resolve_next_hook():
    writer = RecordingWriter()
    forwarder = AsyncTurnForwarder(writer)
    with pytest.raises(asyncio.TimeoutError):
        await forwarder.observe_pre_tool("bash", tool_call_id="", timeout=0.02)
    stale_request = writer.frames[-1].pre_tool_use

    next_task = asyncio.create_task(
        forwarder.observe_pre_tool("bash", tool_call_id="tc-next")
    )
    await asyncio.sleep(0)
    await asyncio.sleep(0)
    next_request = writer.frames[-1].pre_tool_use
    assert next_request.hook_call_id != stale_request.hook_call_id

    await forwarder.handle_host_frame(
        harness_pb2.PreToolUseDecision(
            hook_call_id=stale_request.hook_call_id,
            allow=True,
        )
    )
    assert not next_task.done()

    await forwarder.handle_host_frame(
        harness_pb2.PreToolUseDecision(
            hook_call_id=next_request.hook_call_id,
            allow=False,
            deny_reason="denied",
        )
    )
    decision = await asyncio.wait_for(next_task, timeout=1)
    assert decision.hook_call_id == next_request.hook_call_id
    assert decision.allow is False
    assert decision.deny_reason == "denied"


async def test_delayed_anonymous_host_tool_reply_keeps_fifo_slot():
    writer = RecordingWriter()
    forwarder = AsyncTurnForwarder(writer)
    with pytest.raises(asyncio.TimeoutError):
        await forwarder.invoke_host_tool("host_lookup", b'{"q":1}', tool_call_id="", timeout=0.02)

    second_task = asyncio.create_task(
        forwarder.invoke_host_tool("host_lookup", b'{"q":2}', tool_call_id="")
    )
    await asyncio.sleep(0)
    await asyncio.sleep(0)
    requests = [
        frame.invoke_host_tool
        for frame in writer.frames
        if frame.WhichOneof("payload") == "invoke_host_tool"
    ]
    assert len(requests) == 2
    assert all(request.tool_call_id == "" for request in requests)

    for text in ("one", "two"):
        await forwarder.handle_host_frame(
            harness_pb2.InvokeHostToolResponse(
                tool_call_id="",
                result_type=harness_pb2.HOST_TOOL_RESULT_TYPE_SUCCESS,
                text_result_for_llm=text,
            )
        )
    assert (await asyncio.wait_for(second_task, timeout=1)).text_result_for_llm == "two"


async def test_mixed_keyed_and_anonymous_host_tool_replies_stay_isolated():
    writer = RecordingWriter()
    forwarder = AsyncTurnForwarder(writer)
    keyed_task = asyncio.create_task(
        forwarder.invoke_host_tool("host_keyed", b"{}", tool_call_id="tc-key")
    )
    anonymous_task = asyncio.create_task(
        forwarder.invoke_host_tool("host_anon", b"{}", tool_call_id="")
    )
    await asyncio.sleep(0)
    await asyncio.sleep(0)
    await asyncio.sleep(0)

    await forwarder.handle_host_frame(
        harness_pb2.InvokeHostToolResponse(
            tool_call_id="tc-key",
            result_type=harness_pb2.HOST_TOOL_RESULT_TYPE_SUCCESS,
            text_result_for_llm="keyed-result",
        )
    )
    assert (await asyncio.wait_for(keyed_task, timeout=1)).text_result_for_llm == "keyed-result"
    assert not anonymous_task.done()

    await forwarder.handle_host_frame(
        harness_pb2.InvokeHostToolResponse(
            tool_call_id="",
            result_type=harness_pb2.HOST_TOOL_RESULT_TYPE_SUCCESS,
            text_result_for_llm="anon-result",
        )
    )
    assert (await asyncio.wait_for(anonymous_task, timeout=1)).text_result_for_llm == "anon-result"


async def test_flush_ack_is_last_after_pre_flush_hook_and_queue_drains():
    writer = RecordingWriter(delay=0.01)
    forwarder = AsyncTurnForwarder(writer)
    queue_a = forwarder.create_pipe_queue(name="a")
    queue_b = forwarder.create_pipe_queue(name="b")

    async def pre_flush_hook() -> None:
        await asyncio.sleep(0.02)
        await queue_a.push(
            harness_pb2.PluginTurnFrame(
                event=harness_pb2.SessionEvent(
                    event_id="pre-hook-event",
                    kind=harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING,
                    text="from-hook",
                )
            )
        )

    forwarder.pre_flush_hook = pre_flush_hook
    await queue_a.push(
        harness_pb2.PluginTurnFrame(
            event=harness_pb2.SessionEvent(
                event_id="a-1",
                kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
                text="a1",
            )
        )
    )
    await queue_b.push(
        harness_pb2.PluginTurnFrame(
            event=harness_pb2.SessionEvent(
                event_id="b-1",
                kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
                text="b1",
            )
        )
    )

    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(flush_request=harness_pb2.FlushRequest(flush_id="f-1"))
    )

    assert len(writer.frames) == 4
    assert writer.frames[-1].WhichOneof("payload") == "flush_ack"
    assert writer.frames[-1].flush_ack.flush_id == "f-1"
    event_ids = [
        frame.event.event_id
        for frame in writer.frames[:-1]
        if frame.WhichOneof("payload") == "event"
    ]
    assert set(event_ids) == {"a-1", "b-1", "pre-hook-event"}
    await queue_a.close()
    await queue_b.close()


async def test_flush_without_queues_or_hook_still_acks():
    writer = RecordingWriter()
    forwarder = AsyncTurnForwarder(writer)
    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(flush_request=harness_pb2.FlushRequest(flush_id="f-empty"))
    )
    assert len(writer.frames) == 1
    assert writer.frames[0].flush_ack.flush_id == "f-empty"


async def test_forwarder_serializes_concurrent_sends():
    writer = RecordingWriter(delay=0.005)
    forwarder = AsyncTurnForwarder(writer)
    await asyncio.gather(
        *(
            forwarder.emit_event(
                kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
                text=f"chunk-{index}",
            )
            for index in range(15)
        )
    )
    assert writer.max_active == 1
    assert len(writer.frames) == 15
    assert all(frame.WhichOneof("payload") == "event" for frame in writer.frames)


async def test_model_step_started_and_finish_turn():
    writer = RecordingWriter()
    forwarder = AsyncTurnForwarder(writer)
    event = await forwarder.emit_model_step_started(event_id="step-1")
    assert event.kind == harness_pb2.SESSION_EVENT_KIND_MODEL_STEP_STARTED
    result = await forwarder.finish_turn(turn_id="turn-1", final_content="done")
    assert result.turn_id == "turn-1"
    assert result.final_content == "done"
    assert [frame.WhichOneof("payload") for frame in writer.frames] == ["event", "turn_result"]


async def test_start_turn_callback_and_unsupported_host_payload():
    seen = []

    async def on_start_turn(request):
        seen.append(request.turn_id)

    forwarder = AsyncTurnForwarder(RecordingWriter(), on_start_turn=on_start_turn)
    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(start_turn=harness_pb2.StartTurnRequest(turn_id="t-9"))
    )
    await forwarder.wait_background_tasks()
    assert seen == ["t-9"]
    empty = harness_pb2.HostTurnFrame()
    with pytest.raises(ValueError):
        await forwarder.handle_host_frame(empty)


async def test_async_start_turn_callback_round_trip_does_not_deadlock():
    writer = RecordingWriter()
    decisions = []
    forwarder = None

    async def on_start_turn(request):
        decision = await forwarder.observe_pre_tool("bash", tool_call_id="tc-async")
        decisions.append(decision)
        await forwarder.finish_turn(turn_id=request.turn_id, final_content="done")

    forwarder = AsyncTurnForwarder(writer, on_start_turn=on_start_turn)
    await asyncio.wait_for(
        forwarder.handle_host_frame(
            harness_pb2.HostTurnFrame(
                start_turn=harness_pb2.StartTurnRequest(turn_id="t-async")
            )
        ),
        timeout=1,
    )
    pre_frames = [
        frame.pre_tool_use
        for frame in writer.frames
        if frame.WhichOneof("payload") == "pre_tool_use"
    ]
    assert len(pre_frames) == 1
    await asyncio.wait_for(
        forwarder.handle_host_frame(
            harness_pb2.HostTurnFrame(
                pre_tool_use_decision=harness_pb2.PreToolUseDecision(
                    hook_call_id=pre_frames[0].hook_call_id,
                    allow=True,
                )
            )
        ),
        timeout=1,
    )
    await asyncio.wait_for(forwarder.wait_background_tasks(), timeout=1)
    assert len(decisions) == 1
    assert decisions[0].allow is True
    assert writer.frames[-1].WhichOneof("payload") == "turn_result"
    assert writer.frames[-1].turn_result.final_content == "done"


async def test_start_turn_callback_errors_and_cancellation_are_managed():
    async def failing_callback(_request):
        await asyncio.sleep(0)
        raise RuntimeError("callback boom")

    forwarder = AsyncTurnForwarder(RecordingWriter(), on_start_turn=failing_callback)
    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(start_turn=harness_pb2.StartTurnRequest(turn_id="t-fail"))
    )
    await asyncio.wait_for(forwarder.wait_background_tasks(), timeout=1)
    assert any(isinstance(err, RuntimeError) for err in forwarder.background_errors)

    blocker = asyncio.Event()

    async def waiting_callback(_request):
        await blocker.wait()

    waiting = AsyncTurnForwarder(RecordingWriter(), on_start_turn=waiting_callback)
    await waiting.handle_host_frame(
        harness_pb2.HostTurnFrame(start_turn=harness_pb2.StartTurnRequest(turn_id="t-wait"))
    )
    await waiting.close()
    await asyncio.wait_for(waiting.wait_background_tasks(), timeout=1)
    assert not waiting._background_tasks


async def test_pipe_queue_error_propagation_and_closed_rejection():
    async def failing_send(_item):
        raise RuntimeError("send failed")

    queue = AsyncPipeQueue(failing_send)
    await queue.push({"x": 1})
    with pytest.raises(RuntimeError, match="send failed"):
        await queue.flush_barrier()
    with pytest.raises(RuntimeError, match="send failed"):
        await queue.push({"x": 2})
    await queue.close()

    sent = []

    async def ok_send(item):
        sent.append(item)

    good = AsyncPipeQueue(ok_send)
    await good.push("a")
    good.push_nowait("b")
    await good.flush_barrier()
    assert sent == ["a", "b"]
    await good.close()
    with pytest.raises(RuntimeError):
        await good.push("c")
    with pytest.raises(RuntimeError):
        good.push_nowait("d")


async def test_fail_pending_unblocks_waiters():
    writer = RecordingWriter()
    forwarder = AsyncTurnForwarder(writer)
    task = asyncio.create_task(forwarder.observe_pre_tool("bash", tool_call_id=""))
    await asyncio.sleep(0)
    await asyncio.sleep(0)
    forwarder.fail_pending(RuntimeError("turn aborted"))
    with pytest.raises(RuntimeError, match="turn aborted"):
        await task
    forwarder.cancel_pending()


async def test_bounded_queue_flush_barrier_observes_writer_failure():
    started = asyncio.Event()
    release = asyncio.Event()

    async def failing_send(_item):
        started.set()
        await release.wait()
        raise ConnectionResetError("transport reset")

    queue = AsyncPipeQueue(failing_send, maxsize=1)
    await queue.push("first")
    await asyncio.wait_for(started.wait(), timeout=1)
    await queue.push("second")
    blocked_producer = asyncio.create_task(queue.push("third"))
    flush_task = asyncio.create_task(queue.flush_barrier())
    await asyncio.sleep(0)
    await asyncio.sleep(0)
    assert not flush_task.done()
    assert not blocked_producer.done()

    release.set()
    with pytest.raises(ConnectionResetError, match="transport reset"):
        await asyncio.wait_for(flush_task, timeout=1)
    with pytest.raises(ConnectionResetError, match="transport reset"):
        await asyncio.wait_for(blocked_producer, timeout=1)
    with pytest.raises(ConnectionResetError, match="transport reset"):
        await queue.flush_barrier()
    await queue.close()


async def test_start_turn_callback_self_close_drains_queue():
    writer = RecordingWriter()
    errors: list[BaseException] = []
    forwarder = None

    async def on_start_turn(_request):
        queue = forwarder.create_pipe_queue(name="callback-close")
        queue.push_nowait(
            harness_pb2.PluginTurnFrame(
                event=harness_pb2.SessionEvent(
                    event_id="callback-queued-event",
                    kind=harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING,
                    text="queued-before-close",
                )
            )
        )
        try:
            await forwarder.close()
        except BaseException as exc:
            errors.append(exc)
            raise

    forwarder = AsyncTurnForwarder(writer, on_start_turn=on_start_turn)
    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(
            start_turn=harness_pb2.StartTurnRequest(turn_id="t-callback-close")
        )
    )
    await asyncio.wait_for(forwarder.wait_background_tasks(), timeout=1)
    assert errors == []
    assert forwarder.background_errors == ()
    event_ids = [
        frame.event.event_id
        for frame in writer.frames
        if frame.WhichOneof("payload") == "event"
    ]
    assert event_ids == ["callback-queued-event"]


async def test_start_turn_callback_self_close_is_idempotent_with_external_close():
    writer = RecordingWriter(delay=0.02)
    callback_closed = asyncio.Event()
    forwarder = None

    async def on_start_turn(_request):
        queue = forwarder.create_pipe_queue(name="overlap-close")
        queue.push_nowait(
            harness_pb2.PluginTurnFrame(
                event=harness_pb2.SessionEvent(
                    event_id="overlap-queued-event",
                    kind=harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING,
                    text="overlap",
                )
            )
        )
        await forwarder.close()
        callback_closed.set()

    forwarder = AsyncTurnForwarder(writer, on_start_turn=on_start_turn)
    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(
            start_turn=harness_pb2.StartTurnRequest(turn_id="t-overlap-close")
        )
    )
    await asyncio.sleep(0.005)
    external_close = asyncio.create_task(forwarder.close())
    await asyncio.wait_for(
        asyncio.gather(forwarder.wait_background_tasks(), external_close),
        timeout=2,
    )
    assert callback_closed.is_set()
    assert forwarder.background_errors == ()
    assert any(
        frame.WhichOneof("payload") == "event"
        and frame.event.event_id == "overlap-queued-event"
        for frame in writer.frames
    )


async def test_external_close_canceling_callback_in_finally_close_does_not_deadlock():
    writer = RecordingWriter()
    blocker = asyncio.Event()
    forwarder = None

    async def on_start_turn(_request):
        queue = forwarder.create_pipe_queue(name="external-overlap")
        queue.push_nowait(
            harness_pb2.PluginTurnFrame(
                event=harness_pb2.SessionEvent(
                    event_id="external-overlap-event",
                    kind=harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING,
                    text="drained-by-external-close",
                )
            )
        )
        try:
            await blocker.wait()
        finally:
            await forwarder.close()

    forwarder = AsyncTurnForwarder(writer, on_start_turn=on_start_turn)
    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(
            start_turn=harness_pb2.StartTurnRequest(turn_id="t-external-overlap")
        )
    )
    await asyncio.wait_for(forwarder.close(), timeout=1)
    await asyncio.wait_for(forwarder.wait_background_tasks(), timeout=1)
    assert any(
        frame.WhichOneof("payload") == "event"
        and frame.event.event_id == "external-overlap-event"
        for frame in writer.frames
    )


async def test_async_start_turn_failure_emits_failed_turn_result():
    async def failing_callback(_request):
        await asyncio.sleep(0)
        raise RuntimeError("callback exploded")

    writer = RecordingWriter()
    forwarder = AsyncTurnForwarder(writer, on_start_turn=failing_callback)
    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(
            start_turn=harness_pb2.StartTurnRequest(turn_id="t-failed-result")
        )
    )
    await asyncio.wait_for(forwarder.wait_background_tasks(), timeout=1)
    results = [
        frame.turn_result
        for frame in writer.frames
        if frame.WhichOneof("payload") == "turn_result"
    ]
    assert len(results) == 1
    assert results[0].turn_id == "t-failed-result"
    assert results[0].error.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert "callback exploded" in results[0].error.message


async def test_async_start_turn_failure_does_not_duplicate_terminal_result():
    async def finish_then_fail(request):
        await forwarder.finish_turn(turn_id=request.turn_id, final_content="already-final")
        raise RuntimeError("late cleanup failure")

    writer = RecordingWriter()
    forwarder = AsyncTurnForwarder(writer, on_start_turn=finish_then_fail)
    await forwarder.handle_host_frame(
        harness_pb2.HostTurnFrame(
            start_turn=harness_pb2.StartTurnRequest(turn_id="t-single-terminal")
        )
    )
    await asyncio.wait_for(forwarder.wait_background_tasks(), timeout=1)
    results = [
        frame.turn_result
        for frame in writer.frames
        if frame.WhichOneof("payload") == "turn_result"
    ]
    assert len(results) == 1
    assert results[0].final_content == "already-final"
    assert any(isinstance(err, RuntimeError) for err in forwarder.background_errors)


class _ManagedRunTurnServicer(BaseHarnessServicer):
    def __init__(self, on_start_turn):
        super().__init__()
        self._on_start_turn = on_start_turn
        self.forwarder = None
        self.request_ended = asyncio.Event()

    async def RunTurn(self, request_iterator, context):
        forwarder = AsyncTurnForwarder(on_start_turn=self._on_start_turn)
        self.forwarder = forwarder

        async def tracked_requests():
            async for frame in request_iterator:
                yield frame
            self.request_ended.set()

        try:
            async for frame in forwarder.run_turn_stream(tracked_requests()):
                yield frame
        finally:
            await forwarder.close()


async def _start_managed_server(on_start_turn):
    servicer = _ManagedRunTurnServicer(on_start_turn)
    server = grpc.aio.server()
    harness_pb2_grpc.add_AgentHarnessServicer_to_server(servicer, server)
    port = server.add_insecure_port("127.0.0.1:0")
    await server.start()
    return servicer, server, port


async def test_async_start_turn_failure_reaches_live_grpc_host():
    async def failing_callback(_request):
        await asyncio.sleep(0)
        raise RuntimeError("provider startup failed")

    _servicer, server, port = await _start_managed_server(failing_callback)
    channel = grpc.aio.insecure_channel(f"127.0.0.1:{port}")
    hold_open = asyncio.Event()

    async def request_stream():
        yield harness_pb2.HostTurnFrame(
            start_turn=harness_pb2.StartTurnRequest(turn_id="t-live-failure")
        )
        await hold_open.wait()

    call = harness_pb2_grpc.AgentHarnessStub(channel).RunTurn(request_stream())
    try:
        response = await asyncio.wait_for(call.read(), timeout=2)
        assert response.WhichOneof("payload") == "turn_result"
        assert response.turn_result.turn_id == "t-live-failure"
        assert response.turn_result.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL
        assert "provider startup failed" in response.turn_result.error.message
    finally:
        hold_open.set()
        with contextlib.suppress(Exception):
            await call.cancel()
        await channel.close()
        await server.stop(0)


async def test_managed_turn_stream_waits_for_late_callback_after_host_half_close():
    callback_started = asyncio.Event()
    release_callback = asyncio.Event()

    async def delayed_callback(request):
        callback_started.set()
        await release_callback.wait()
        await servicer.forwarder.emit_event(
            kind=harness_pb2.SESSION_EVENT_KIND_MODEL_STEP_STARTED,
            text="after-half-close-event",
        )
        await servicer.forwarder.finish_turn(
            turn_id=request.turn_id, final_content="after-half-close"
        )

    servicer, server, port = await _start_managed_server(delayed_callback)
    channel = grpc.aio.insecure_channel(f"127.0.0.1:{port}")

    async def half_closed_requests():
        yield harness_pb2.HostTurnFrame(
            start_turn=harness_pb2.StartTurnRequest(turn_id="t-half-close")
        )

    call = harness_pb2_grpc.AgentHarnessStub(channel).RunTurn(half_closed_requests())
    try:
        await asyncio.wait_for(callback_started.wait(), timeout=2)
        await asyncio.wait_for(servicer.request_ended.wait(), timeout=2)
        for _ in range(5):
            await asyncio.sleep(0)
        release_callback.set()

        async def collect_frames():
            return [frame async for frame in call]

        frames = await asyncio.wait_for(collect_frames(), timeout=2)
        assert len(frames) == 2
        assert frames[0].WhichOneof("payload") == "event"
        assert frames[0].event.text == "after-half-close-event"
        assert frames[1].WhichOneof("payload") == "turn_result"
        assert frames[1].turn_result.turn_id == "t-half-close"
        assert frames[1].turn_result.final_content == "after-half-close"
    finally:
        release_callback.set()
        with contextlib.suppress(Exception):
            await call.cancel()
        await channel.close()
        await server.stop(0)


async def test_managed_turn_stream_fails_pending_host_round_trip_on_half_close():
    callback_started = asyncio.Event()

    async def hook_callback(request):
        callback_started.set()
        await servicer.forwarder.observe_pre_tool("Bash", arguments_json=b"{}")
        await servicer.forwarder.finish_turn(
            turn_id=request.turn_id, final_content="unexpected"
        )

    servicer, server, port = await _start_managed_server(hook_callback)
    channel = grpc.aio.insecure_channel(f"127.0.0.1:{port}")

    async def half_closed_requests():
        yield harness_pb2.HostTurnFrame(
            start_turn=harness_pb2.StartTurnRequest(turn_id="t-half-close-hook")
        )

    call = harness_pb2_grpc.AgentHarnessStub(channel).RunTurn(half_closed_requests())
    try:
        await asyncio.wait_for(callback_started.wait(), timeout=2)
        first = await asyncio.wait_for(call.read(), timeout=2)
        assert first.WhichOneof("payload") == "pre_tool_use"
        second = await asyncio.wait_for(call.read(), timeout=2)
        assert second.WhichOneof("payload") == "turn_result"
        assert second.turn_result.turn_id == "t-half-close-hook"
        assert second.turn_result.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL
        assert "host turn stream ended" in second.turn_result.error.message
    finally:
        with contextlib.suppress(Exception):
            await call.cancel()
        await channel.close()
        await server.stop(0)


async def test_managed_turn_stream_rejects_late_host_round_trip_after_half_close():
    callback_started = asyncio.Event()
    release_callback = asyncio.Event()

    async def late_callback(request):
        callback_started.set()
        await release_callback.wait()
        await servicer.forwarder.observe_pre_tool("Bash", arguments_json=b"{}")
        await servicer.forwarder.finish_turn(
            turn_id=request.turn_id, final_content="unexpected"
        )

    servicer, server, port = await _start_managed_server(late_callback)
    channel = grpc.aio.insecure_channel(f"127.0.0.1:{port}")

    async def half_closed_requests():
        yield harness_pb2.HostTurnFrame(
            start_turn=harness_pb2.StartTurnRequest(turn_id="t-late-host-op")
        )

    call = harness_pb2_grpc.AgentHarnessStub(channel).RunTurn(half_closed_requests())
    try:
        await asyncio.wait_for(callback_started.wait(), timeout=2)
        await asyncio.wait_for(servicer.request_ended.wait(), timeout=2)
        for _ in range(5):
            await asyncio.sleep(0)
        release_callback.set()

        async def collect_frames():
            return [frame async for frame in call]

        frames = await asyncio.wait_for(collect_frames(), timeout=2)
        assert len(frames) == 1
        assert frames[0].WhichOneof("payload") == "turn_result"
        assert frames[0].turn_result.turn_id == "t-late-host-op"
        assert (
            frames[0].turn_result.error.category == harness_pb2.ERROR_CATEGORY_INTERNAL
        )
        assert "host turn stream ended" in frames[0].turn_result.error.message
    finally:
        release_callback.set()
        with contextlib.suppress(Exception):
            await call.cancel()
        await channel.close()
        await server.stop(0)


async def test_managed_turn_stream_round_trips_hook_while_callback_runs():
    async def on_start_turn(request):
        decision = await servicer.forwarder.observe_pre_tool(
            "Bash", arguments_json=b"{}"
        )
        assert decision.allow is True
        await servicer.forwarder.finish_turn(
            turn_id=request.turn_id, final_content="hook-ok"
        )

    servicer = _ManagedRunTurnServicer(on_start_turn)
    server = grpc.aio.server()
    harness_pb2_grpc.add_AgentHarnessServicer_to_server(servicer, server)
    port = server.add_insecure_port("127.0.0.1:0")
    await server.start()
    channel = grpc.aio.insecure_channel(f"127.0.0.1:{port}")
    inbound: asyncio.Queue = asyncio.Queue()

    async def request_stream():
        while True:
            frame = await inbound.get()
            if frame is None:
                return
            yield frame

    call = harness_pb2_grpc.AgentHarnessStub(channel).RunTurn(request_stream())
    try:
        await inbound.put(
            harness_pb2.HostTurnFrame(
                start_turn=harness_pb2.StartTurnRequest(turn_id="t-live-hook")
            )
        )
        first = await asyncio.wait_for(call.read(), timeout=2)
        assert first.WhichOneof("payload") == "pre_tool_use"
        await inbound.put(
            harness_pb2.HostTurnFrame(
                pre_tool_use_decision=harness_pb2.PreToolUseDecision(
                    hook_call_id=first.pre_tool_use.hook_call_id,
                    allow=True,
                )
            )
        )
        second = await asyncio.wait_for(call.read(), timeout=2)
        assert second.WhichOneof("payload") == "turn_result"
        assert second.turn_result.final_content == "hook-ok"
        await inbound.put(None)
    finally:
        with contextlib.suppress(Exception):
            await call.cancel()
        await channel.close()
        await server.stop(0)


def test_source_has_no_legacy_branding_or_relative_sys_path():
    src_root = Path(__file__).resolve().parents[1] / "src" / "nib_harness_sdk"
    for path in src_root.rglob("*.py"):
        text = path.read_text(encoding="utf-8").lower()
        assert "sofa" not in text, f"legacy branding found in {path}"
        assert "../.." not in text, f"relative sys.path magic found in {path}"
    pyproject = Path(__file__).resolve().parents[1] / "pyproject.toml"
    assert "sofa" not in pyproject.read_text(encoding="utf-8").lower()
