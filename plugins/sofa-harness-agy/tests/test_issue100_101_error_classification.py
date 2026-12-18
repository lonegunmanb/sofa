"""Issue #100 output-truncation and Issue #101 mid-stream disconnect classification."""

from __future__ import annotations

import pytest
from sofa.harness.v1 import harness_pb2

from sofa_harness_agy.backend import classify_exception


class _StatusError(RuntimeError):
    def __init__(self, status_code: int, message: str) -> None:
        super().__init__(message)
        self.status_code = status_code


@pytest.mark.parametrize(
    "message",
    [
        "max_output_tokens exceeded",
        "max_output_tokens limit reached",
        "response truncated due to max_output_tokens",
        "max output tokens limit reached",
        "Output token limit reached",
        "output tokens limit exceeded",
        "reason: max_tokens",
        "stop_reason: max_tokens",
        "finish_reason: length",
        '{"finish_reason": "max_tokens"}',
        '{"stop_reason":"length"}',
        "finish_reason_max_tokens",
        "stop_reason_max_tokens",
        "context limit: max_output_tokens exceeded",
        "timeout: max_output_tokens exceeded",
    ],
)
def test_issue100_output_truncation_classifies_as_internal_zero(message: str) -> None:
    detail = classify_exception(RuntimeError(message))
    assert detail.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert detail.http_status_code == 0
    assert message in detail.message


def test_issue100_output_truncation_overrides_upstream_500() -> None:
    detail = classify_exception(_StatusError(500, "output token limit reached"))
    assert detail.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert detail.http_status_code == 0
    assert "output token limit reached" in detail.message


@pytest.mark.parametrize(
    ("message", "expected_category", "expected_status"),
    [
        ("unsupported parameter: max_output_tokens", harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, 400),
        ("invalid value for max_output_tokens: must be <= 4096", harness_pb2.ERROR_CATEGORY_INTERNAL, 400),
        ("max_output_tokens must be a positive integer", harness_pb2.ERROR_CATEGORY_INTERNAL, 400),
        ("unknown parameter: max_output_tokens", harness_pb2.ERROR_CATEGORY_INTERNAL, 400),
        ("unrecognized field: max_output_tokens", harness_pb2.ERROR_CATEGORY_INTERNAL, 400),
    ],
)
def test_issue100_config_validation_is_not_output_truncation(
    message: str, expected_category: int, expected_status: int
) -> None:
    detail = classify_exception(_StatusError(400, message))
    assert detail.category == expected_category
    assert detail.http_status_code == expected_status
    assert not (
        detail.category == harness_pb2.ERROR_CATEGORY_INTERNAL and detail.http_status_code == 0
    )


@pytest.mark.parametrize(
    "message",
    [
        "stream disconnected before completion: Upstream request failed",
        "stream disconnected",
        "upstream request failed",
        "connection closed",
        "broken pipe",
        "bad gateway",
        "service unavailable",
    ],
)
def test_issue101_midstream_disconnect_is_transient_503(message: str) -> None:
    detail = classify_exception(RuntimeError(message))
    assert detail.category == harness_pb2.ERROR_CATEGORY_TRANSIENT
    assert detail.http_status_code == 503
    assert message in detail.message


@pytest.mark.parametrize(
    ("exc", "expected_category", "expected_status"),
    [
        (
            _StatusError(401, "stream disconnected before completion: 401 Unauthorized"),
            harness_pb2.ERROR_CATEGORY_AUTHENTICATION,
            401,
        ),
        (
            _StatusError(403, "stream disconnected before completion: 403 Forbidden"),
            harness_pb2.ERROR_CATEGORY_AUTHORIZATION,
            403,
        ),
        (
            _StatusError(400, "stream disconnected before completion: 400 Bad Request"),
            harness_pb2.ERROR_CATEGORY_INTERNAL,
            400,
        ),
        (
            RuntimeError("stream disconnected: invalid value for max_output_tokens"),
            harness_pb2.ERROR_CATEGORY_INTERNAL,
            0,
        ),
        (
            RuntimeError("stream disconnected: unsupported parameter max_output_tokens"),
            harness_pb2.ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
            400,
        ),
        (
            RuntimeError("stream disconnected: max_output_tokens limit reached"),
            harness_pb2.ERROR_CATEGORY_INTERNAL,
            0,
        ),
        (
            RuntimeError("stream disconnected: context window exceeded"),
            harness_pb2.ERROR_CATEGORY_CONTEXT_LIMIT,
            0,
        ),
    ],
)
def test_issue101_permanent_or_truncation_errors_are_not_transient(
    exc: BaseException, expected_category: int, expected_status: int
) -> None:
    detail = classify_exception(exc)
    assert detail.category != harness_pb2.ERROR_CATEGORY_TRANSIENT
    assert detail.category == expected_category
    assert detail.http_status_code == expected_status


def test_issue100_agy_context_window_token_limit_still_maps_to_context_limit() -> None:
    detail = classify_exception(RuntimeError("context window token limit exceeded"))
    assert detail.category == harness_pb2.ERROR_CATEGORY_CONTEXT_LIMIT
    assert detail.http_status_code == 0
