"""Regression tests for Issues #100 and #101 error classification."""

from __future__ import annotations

import pytest
from sofa.harness.v1 import harness_pb2

from sofa_harness_claude.backend import (
    AuthenticationError,
    SessionNotFoundError,
    UnsupportedCapabilityError,
    classify_exception,
    is_output_truncated_message,
)


class _StatusError(RuntimeError):
    def __init__(self, status_code: int, message: str) -> None:
        super().__init__(message)
        self.status_code = status_code


@pytest.mark.parametrize(
    "message",
    [
        "max_output_tokens limit reached",
        "response truncated: max_output_tokens exceeded",
        "output token limit reached",
        "output tokens limit exceeded",
        "stop_reason: max_tokens",
        "finish_reason: length",
        "reason: max_tokens",
        '{"finish_reason":"length"}',
        '{"stop_reason": "max_tokens"}',
        "finish_reason_max_tokens",
        "stop_reason_max_tokens",
        "MAX_OUTPUT_TOKENS TRUNCATED",
    ],
)
def test_issue100_output_truncation_is_internal_zero(message: str) -> None:
    detail = classify_exception(RuntimeError(message))
    assert detail.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert detail.http_status_code == 0
    assert message in detail.message


@pytest.mark.parametrize(
    "message",
    [
        "unsupported parameter max_output_tokens",
        "invalid value for max_output_tokens",
        "max_output_tokens must be between 1 and 4096",
        "unknown parameter max_output_tokens",
        "unrecognized field max_output_tokens",
    ],
)
def test_issue100_parameter_validation_is_not_truncation(message: str) -> None:
    assert not is_output_truncated_message(message.lower())
    detail = classify_exception(_StatusError(400, message))
    assert detail.category != harness_pb2.ERROR_CATEGORY_CONTEXT_LIMIT
    assert not (
        detail.category == harness_pb2.ERROR_CATEGORY_INTERNAL
        and detail.http_status_code == 0
    )
    assert detail.http_status_code == 400
    assert detail.message == message


def test_issue100_config_validation_without_status_is_not_truncation() -> None:
    for message in (
        "unsupported parameter max_output_tokens",
        "invalid value for max_output_tokens",
        "max_output_tokens must be between 1 and 4096",
        "unknown parameter max_output_tokens",
        "unrecognized field max_output_tokens",
    ):
        assert not is_output_truncated_message(message.lower())
        detail = classify_exception(RuntimeError(message))
        assert not (
            detail.category == harness_pb2.ERROR_CATEGORY_INTERNAL
            and detail.http_status_code == 0
        ), message
        assert detail.http_status_code == 400, message


@pytest.mark.parametrize(
    "message",
    [
        "context length exceeded",
        "context window exceeded",
        "maximum context window exceeded",
    ],
)
def test_issue100_context_limit_uses_context_limit_category(message: str) -> None:
    detail = classify_exception(RuntimeError(message))
    assert detail.category == harness_pb2.ERROR_CATEGORY_CONTEXT_LIMIT
    assert detail.http_status_code == 400


@pytest.mark.parametrize(
    "message",
    [
        "stream disconnected before completion: Upstream request failed",
        "Upstream request failed",
        "connection closed",
        "broken pipe",
        "bad gateway",
        "service unavailable",
    ],
)
def test_issue101_mid_stream_disconnect_is_transient_503(message: str) -> None:
    detail = classify_exception(RuntimeError(message))
    assert detail.category == harness_pb2.ERROR_CATEGORY_TRANSIENT
    assert detail.http_status_code == 503


def test_issue101_permanent_4xx_is_not_transient() -> None:
    detail = classify_exception(
        _StatusError(
            400,
            "invalid value: stream disconnected before completion: Upstream request failed",
        )
    )
    assert detail.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert detail.http_status_code == 400


@pytest.mark.parametrize(
    "message",
    [
        "provider ended early finish_reason: length",
        "model stopped stop_reason = 'max_tokens'",
    ],
)
def test_issue100_prose_reason_boundaries_are_truncation(message: str) -> None:
    assert is_output_truncated_message(message.lower())
    detail = classify_exception(_StatusError(503, message))
    assert detail.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert detail.http_status_code == 0
    assert detail.message == message


@pytest.mark.parametrize(
    ("message", "category", "status"),
    [
        (
            "finish_reason: lengthened; broken pipe",
            harness_pb2.ERROR_CATEGORY_TRANSIENT,
            503,
        ),
        (
            "stop_reason: max_tokens_per_minute; broken pipe",
            harness_pb2.ERROR_CATEGORY_TRANSIENT,
            503,
        ),
        (
            "rate limit exceeded; request max_output_tokens=1024",
            harness_pb2.ERROR_CATEGORY_RATE_LIMIT,
            429,
        ),
    ],
)
def test_issue100_truncation_negative_boundaries(message: str, category: int, status: int) -> None:
    assert not is_output_truncated_message(message.lower())
    detail = classify_exception(RuntimeError(message))
    assert detail.category == category
    assert detail.http_status_code == status
    assert detail.message == message


@pytest.mark.parametrize(
    ("message", "category", "status"),
    [
        (
            "HTTP 422 Unprocessable Entity: upstream request failed",
            harness_pb2.ERROR_CATEGORY_INTERNAL,
            422,
        ),
        (
            "HTTP 400: bad gateway",
            harness_pb2.ERROR_CATEGORY_INTERNAL,
            400,
        ),
    ],
)
def test_issue101_permanent_text_status_guards_disconnect(
    message: str, category: int, status: int
) -> None:
    detail = classify_exception(RuntimeError(message))
    assert detail.category == category
    assert detail.http_status_code == status
    assert detail.message == message


def test_issue100_structured_auth_beats_config_heuristic() -> None:
    message = "invalid value for max_output_tokens; upstream request failed"
    detail = classify_exception(_StatusError(401, message))
    assert detail.category == harness_pb2.ERROR_CATEGORY_AUTHENTICATION
    assert detail.http_status_code == 401
    assert detail.message == message


@pytest.mark.parametrize(
    ("exc", "category", "status"),
    [
        (
            UnsupportedCapabilityError("provider option must be disabled"),
            harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
            400,
        ),
        (
            AuthenticationError("invalid value for the provider credential"),
            harness_pb2.ERROR_CATEGORY_AUTHENTICATION,
            401,
        ),
        (
            SessionNotFoundError("unrecognized session ID"),
            harness_pb2.ERROR_CATEGORY_SESSION_NOT_FOUND,
            404,
        ),
    ],
)
def test_issue100_typed_exceptions_keep_category_priority(
    exc: BaseException, category: int, status: int
) -> None:
    detail = classify_exception(exc)
    assert detail.category == category
    assert detail.http_status_code == status


@pytest.mark.parametrize(
    ("message", "truncated", "category", "status"),
    [
        (
            '{"stop_reason":"max_tokens-per-minute"}; broken pipe',
            False,
            harness_pb2.ERROR_CATEGORY_TRANSIENT,
            503,
        ),
        (
            "rate limit exceeded for request with max_output_tokens",
            False,
            harness_pb2.ERROR_CATEGORY_RATE_LIMIT,
            429,
        ),
        (
            "rate_limit exceeded for request with max_output_tokens",
            False,
            harness_pb2.ERROR_CATEGORY_RATE_LIMIT,
            429,
        ),
        (
            "rate limit reached for request with max_output_tokens",
            False,
            harness_pb2.ERROR_CATEGORY_RATE_LIMIT,
            429,
        ),
        (
            "max_output_tokens lengthened; broken pipe",
            False,
            harness_pb2.ERROR_CATEGORY_TRANSIENT,
            503,
        ),
        (
            "429 tokens generated; max_output_tokens limit reached",
            True,
            harness_pb2.ERROR_CATEGORY_INTERNAL,
            0,
        ),
    ],
)
def test_issue100_round2_truncation_boundaries_and_numeric_precedence(
    message: str, truncated: bool, category: int, status: int
) -> None:
    assert is_output_truncated_message(message.lower()) is truncated
    detail = classify_exception(RuntimeError(message))
    assert detail.category == category
    assert detail.http_status_code == status
    assert detail.message == message


def test_issue101_text422_overrides_wrapper_503() -> None:
    message = "HTTP 422 Unprocessable Entity: upstream request failed"
    for exc in (RuntimeError(message), _StatusError(503, message)):
        detail = classify_exception(exc)
        assert detail.category == harness_pb2.ERROR_CATEGORY_INTERNAL
        assert detail.http_status_code == 422
        assert detail.message == message


def test_issue100_structured_429_beats_auth_wording() -> None:
    message = "authentication service response: too many requests"
    detail = classify_exception(_StatusError(429, message))
    assert detail.category == harness_pb2.ERROR_CATEGORY_RATE_LIMIT
    assert detail.http_status_code == 429
    assert detail.message == message

    auth_detail = classify_exception(_StatusError(401, "rate limit exceeded"))
    assert auth_detail.category == harness_pb2.ERROR_CATEGORY_AUTHENTICATION
    assert auth_detail.http_status_code == 401
    assert auth_detail.message == "rate limit exceeded"
