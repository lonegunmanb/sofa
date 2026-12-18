"""QC round 1 regression matrix for Issue #100/#101 classification."""

from __future__ import annotations

import pytest
from sofa.harness.v1 import harness_pb2

from sofa_harness_claude.backend import classify_exception


class _QCStatusError(RuntimeError):
    def __init__(self, status_code: int, message: str) -> None:
        super().__init__(message)
        self.status_code = status_code


DISCONNECT = "stream disconnected before completion: Upstream request failed"


@pytest.mark.parametrize("status", [400, 422])
def test_qc_permanent_typed_disconnect(status: int) -> None:
    detail = classify_exception(_QCStatusError(status, DISCONNECT))
    assert detail.category != harness_pb2.ERROR_CATEGORY_TRANSIENT
    assert detail.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert detail.http_status_code == status
    assert detail.message == DISCONNECT


def test_qc_permanent_labeled_disconnect_is_not_transient() -> None:
    message = "stream disconnected: HTTP 409"
    detail = classify_exception(RuntimeError(message))
    assert detail.category == harness_pb2.ERROR_CATEGORY_INTERNAL
    assert detail.http_status_code == 0
    assert detail.message == message


def test_qc_labeled_403_is_authorization() -> None:
    message = "stream disconnected: HTTP 403"
    detail = classify_exception(RuntimeError(message))
    assert detail.category == harness_pb2.ERROR_CATEGORY_AUTHORIZATION
    assert detail.http_status_code == 403
    assert detail.message == message


def test_qc_unrecognized_chunk_diagnostic_stays_transient() -> None:
    message = DISCONNECT + ": unrecognized chunk type"
    detail = classify_exception(RuntimeError(message))
    assert detail.category == harness_pb2.ERROR_CATEGORY_TRANSIENT
    assert detail.http_status_code == 503
    assert detail.message == message


def test_qc_unrecognized_parameter_stays_permanent() -> None:
    message = "stream disconnected: unrecognized parameter max_output_tokens"
    detail = classify_exception(RuntimeError(message))
    assert detail.category != harness_pb2.ERROR_CATEGORY_TRANSIENT
    assert detail.message == message


def test_qc_reason_value_is_not_matched_by_prefix() -> None:
    message = 'context length exceeded: {"finish_reason":"length_limit"}'
    detail = classify_exception(RuntimeError(message))
    assert detail.category == harness_pb2.ERROR_CATEGORY_CONTEXT_LIMIT
    assert detail.http_status_code == 400
    assert detail.message == message


def test_qc_config_under_typed_503_is_not_transient() -> None:
    message = DISCONNECT + ": invalid value for max_output_tokens"
    detail = classify_exception(_QCStatusError(503, message))
    assert detail.category != harness_pb2.ERROR_CATEGORY_TRANSIENT
    assert detail.message == message
