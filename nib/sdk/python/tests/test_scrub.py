from __future__ import annotations

import json
import unittest
from types import SimpleNamespace

try:
    import pytest
    from google.protobuf import descriptor as _descriptor
except ModuleNotFoundError as exc:
    raise unittest.SkipTest(f"optional test dependencies unavailable: {exc}") from exc

from nib_harness_sdk import (
    JSON_PAYLOAD_FIELDS,
    PLAIN_TEXT_FIELDS,
    SAFE_METADATA_FIELDS,
    AsyncTurnForwarder,
    harness_pb2,
    scrub_json_value_only,
    scrub_session_event,
    truncate_utf8,
    unclassified_session_event_fields,
)

STRING_OR_BYTES = (
    _descriptor.FieldDescriptor.TYPE_STRING,
    _descriptor.FieldDescriptor.TYPE_BYTES,
)


def _scrubber(*secrets: str):
    def scrub(text: str) -> str:
        for secret in secrets:
            text = text.replace(secret, "[redacted]")
        return text

    return scrub


SECRET = "sk-live-secret123"


def test_scrub_session_event_covers_all_fields() -> None:
    desc = harness_pb2.SessionEvent.DESCRIPTOR
    assert unclassified_session_event_fields(desc) == []
    assert PLAIN_TEXT_FIELDS.isdisjoint(JSON_PAYLOAD_FIELDS)
    assert PLAIN_TEXT_FIELDS.isdisjoint(SAFE_METADATA_FIELDS)
    assert JSON_PAYLOAD_FIELDS.isdisjoint(SAFE_METADATA_FIELDS)
    classified = PLAIN_TEXT_FIELDS | JSON_PAYLOAD_FIELDS | SAFE_METADATA_FIELDS
    assert classified <= set(desc.fields_by_name)
    for field in desc.fields:
        if field.type in STRING_OR_BYTES:
            assert field.name in classified, f"unclassified field {field.name}"


def test_unclassified_session_event_field_is_detected() -> None:
    fake = SimpleNamespace(
        fields=[
            SimpleNamespace(
                name="mystery_field", type=_descriptor.FieldDescriptor.TYPE_STRING
            )
        ]
    )
    assert unclassified_session_event_fields(fake) == ["mystery_field"]


def test_truncate_before_scrub_prevents_prefix_leak() -> None:
    start = 1992
    raw = "a" * start + SECRET + "b" * (2500 - start - len(SECRET))
    event = harness_pb2.SessionEvent(
        kind=harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING,
        error_message=raw,
    )
    scrub_session_event(_scrubber(SECRET), event, max_field_bytes=2000)
    assert len(event.error_message.encode("utf-8")) <= 2000
    assert SECRET not in event.error_message
    assert "sk-li" not in event.error_message
    assert "sk-" not in event.error_message


def test_json_aware_value_only_scrubbing() -> None:
    event = harness_pb2.SessionEvent(
        arguments_json=f'{{"token":"{SECRET}"}}'.encode(),
        result_json=f'{{"nested":["{SECRET}",123456789012345678901234567890]}}'.encode(),
        raw_sdk_event_json=f'{{"{SECRET}":"{SECRET}"}}'.encode(),
    )
    scrub_session_event(_scrubber(SECRET), event, max_field_bytes=10)
    for raw in (event.arguments_json, event.result_json, event.raw_sdk_event_json):
        text = raw.decode("utf-8")
        assert SECRET not in text
        assert json.loads(text) is not None
    assert json.loads(event.arguments_json.decode()) == {"token": "[redacted]"}
    assert "123456789012345678901234567890" in event.result_json.decode()


def test_json_fallback_and_empty() -> None:
    scrubber = _scrubber(SECRET)
    assert scrub_json_value_only(scrubber, "") == ""
    assert scrub_json_value_only(scrubber, f"prefix {SECRET}") == "prefix [redacted]"
    assert scrub_json_value_only(scrubber, f'{{"x":"{SECRET}"}}') == '{"x":"[redacted]"}'
    assert scrub_json_value_only(None, f'{{"x":"{SECRET}"}}') == f'{{"x":"{SECRET}"}}'


def test_json_preserves_high_precision_fractional_numbers() -> None:
    raw = (
        '{"rate":0.123456789012345678901,'
        '"token":"' + SECRET + '",'
        '"big":123456789012345678901234567890}'
    )
    out = scrub_json_value_only(_scrubber(SECRET), raw)
    assert "0.123456789012345678901" in out
    assert "123456789012345678901234567890" in out
    assert SECRET not in out
    parsed = json.loads(out, parse_float=str, parse_int=str)
    assert parsed == {
        "rate": "0.123456789012345678901",
        "token": "[redacted]",
        "big": "123456789012345678901234567890",
    }


def test_json_keeps_lone_surrogates_escaped_and_valid_utf8() -> None:
    raw = json.dumps(
        {
            "note": f"token {SECRET}",
            "clipped": "\ud800",
            "emoji": "🙂",
        }
    )
    out = scrub_json_value_only(_scrubber(SECRET), raw)
    encoded = out.encode("utf-8")
    assert b"\\ud800" in encoded
    parsed = json.loads(out)
    assert parsed == {
        "note": "token [redacted]",
        "clipped": "\ud800",
        "emoji": "🙂",
    }


@pytest.mark.asyncio
async def test_async_forwarder_scrubs_json_with_lone_surrogate() -> None:
    frames: list[harness_pb2.PluginTurnFrame] = []

    async def write_frame(frame: harness_pb2.PluginTurnFrame) -> None:
        copy = harness_pb2.PluginTurnFrame()
        copy.CopyFrom(frame)
        frames.append(copy)

    forwarder = AsyncTurnForwarder(
        write_frame,
        scrubber=_scrubber(SECRET),
        max_field_bytes=2000,
    )
    payload = json.dumps(
        {
            "note": f"neighbor text {SECRET}",
            "clipped": "\ud800",
        }
    ).encode("ascii")
    event = await forwarder.emit_event(
        kind=harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START,
        result_json=payload,
    )
    assert len(frames) == 1
    sent_raw = frames[0].event.result_json
    assert SECRET not in sent_raw.decode("utf-8")
    assert bytes(event.result_json) == bytes(sent_raw)
    parsed = json.loads(sent_raw.decode("utf-8"))
    assert parsed == {
        "note": "neighbor text [redacted]",
        "clipped": "\ud800",
    }
    await forwarder.close()


def _nested_object_json(depth: int, leaf: str) -> str:
    return '{"child":' * depth + leaf + "}" * depth


def _leaf_after_child_depth(parsed: object, depth: int) -> object:
    current = parsed
    for _ in range(depth):
        assert isinstance(current, dict)
        current = current["child"]
    return current


def test_json_scrubs_deeply_nested_valid_snapshot() -> None:
    depth = 500
    raw = _nested_object_json(depth, f'{{"token":"{SECRET}","keep":"🙂"}}')
    out = scrub_json_value_only(_scrubber(SECRET), raw)
    assert SECRET not in out
    parsed = json.loads(out)
    assert _leaf_after_child_depth(parsed, depth) == {
        "token": "[redacted]",
        "keep": "🙂",
    }


@pytest.mark.asyncio
async def test_async_forwarder_scrubs_deeply_nested_json_event() -> None:
    frames: list[harness_pb2.PluginTurnFrame] = []

    async def write_frame(frame: harness_pb2.PluginTurnFrame) -> None:
        copy = harness_pb2.PluginTurnFrame()
        copy.CopyFrom(frame)
        frames.append(copy)

    forwarder = AsyncTurnForwarder(
        write_frame,
        scrubber=_scrubber(SECRET),
        max_field_bytes=2000,
    )
    depth = 500
    payload = _nested_object_json(
        depth, f'{{"token":"{SECRET}","note":"neighbor"}}'
    ).encode("ascii")
    event = await forwarder.emit_event(
        kind=harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START,
        result_json=payload,
    )
    assert len(frames) == 1
    sent_raw = frames[0].event.result_json
    assert bytes(event.result_json) == bytes(sent_raw)
    assert SECRET not in sent_raw.decode("utf-8")
    parsed = json.loads(sent_raw.decode("utf-8"))
    assert _leaf_after_child_depth(parsed, depth) == {
        "token": "[redacted]",
        "note": "neighbor",
    }
    await forwarder.close()


def test_short_secrets_and_none_safe() -> None:
    event = harness_pb2.SessionEvent(text="value ab here")
    scrub_session_event(_scrubber("ab"), event)
    assert event.text == "value [redacted] here"

    plain = harness_pb2.SessionEvent(text="value ab here")
    assert scrub_session_event(None, plain) is plain
    assert plain.text == "value ab here"


def test_utf8_truncation_boundaries() -> None:
    for text in ("汉" * 20, "🙂" * 20, "prefix" + "é" * 10):
        for max_bytes in range(len(text.encode("utf-8")) + 3):
            got = truncate_utf8(text, max_bytes)
            assert len(got.encode("utf-8")) <= max_bytes
            got.encode("utf-8")
            assert "\ufffd" not in got
            event = harness_pb2.SessionEvent(error_message=text)
            scrub_session_event(_scrubber(SECRET), event, max_field_bytes=max_bytes)
            if max_bytes > 0:
                assert len(event.error_message.encode("utf-8")) <= max_bytes
            event.error_message.encode("utf-8")


def test_streaming_delta_text_not_truncated() -> None:
    long_text = "x" * 300
    event = harness_pb2.SessionEvent(
        kind=harness_pb2.SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA,
        text=long_text,
    )
    scrub_session_event(_scrubber("needle"), event, max_field_bytes=50)
    assert event.text == long_text


@pytest.mark.asyncio
async def test_async_forwarder_scrubs_emitted_events() -> None:
    frames: list[harness_pb2.PluginTurnFrame] = []

    async def write_frame(frame: harness_pb2.PluginTurnFrame) -> None:
        copy = harness_pb2.PluginTurnFrame()
        copy.CopyFrom(frame)
        frames.append(copy)

    forwarder = AsyncTurnForwarder(
        write_frame,
        scrubber=_scrubber(SECRET),
        max_field_bytes=2000,
    )
    event = await forwarder.emit_event(
        kind=harness_pb2.SESSION_EVENT_KIND_TOOL_EXECUTION_START,
        text=f"token {SECRET}",
        arguments_json=f'{{"token":"{SECRET}"}}'.encode(),
    )
    assert SECRET not in event.text
    assert len(frames) == 1
    sent = frames[0].event
    assert SECRET not in sent.text
    assert json.loads(sent.arguments_json.decode()) == {"token": "[redacted]"}
    await forwarder.close()


@pytest.mark.asyncio
async def test_async_forwarder_without_scrubber_unchanged() -> None:
    frames: list[harness_pb2.PluginTurnFrame] = []

    async def write_frame(frame: harness_pb2.PluginTurnFrame) -> None:
        copy = harness_pb2.PluginTurnFrame()
        copy.CopyFrom(frame)
        frames.append(copy)

    forwarder = AsyncTurnForwarder(write_frame)
    event = await forwarder.emit_event(
        kind=harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING,
        text=f"token {SECRET}",
    )
    assert event.text == f"token {SECRET}"
    assert frames[0].event.text == f"token {SECRET}"
    await forwarder.close()


@pytest.mark.asyncio
async def test_async_forwarder_registered_pipe_scrubs_session_events() -> None:
    frames: list[harness_pb2.PluginTurnFrame] = []

    async def write_frame(frame: harness_pb2.PluginTurnFrame) -> None:
        copy = harness_pb2.PluginTurnFrame()
        copy.CopyFrom(frame)
        frames.append(copy)

    forwarder = AsyncTurnForwarder(
        write_frame,
        scrubber=_scrubber(SECRET),
        max_field_bytes=2000,
    )
    queue = forwarder.create_pipe_queue(name="scrub-pipe")
    await queue.push(
        harness_pb2.PluginTurnFrame(
            event=harness_pb2.SessionEvent(
                event_id="pipe-event",
                kind=harness_pb2.SESSION_EVENT_KIND_SESSION_WARNING,
                text=f"token {SECRET}",
                arguments_json=f'{{"token":"{SECRET}"}}'.encode(),
            )
        )
    )
    await queue.flush_barrier()
    assert len(frames) == 1
    sent = frames[0].event
    assert SECRET not in sent.text
    assert "sk-" not in sent.text
    assert json.loads(sent.arguments_json.decode()) == {"token": "[redacted]"}
    await queue.close()
    await forwarder.close()
