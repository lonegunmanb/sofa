"""nib-harness-sdk: self-contained thin-forwarder SDK for nib harness plugins."""

from __future__ import annotations

import sys
from pathlib import Path

_PROTO_ROOT = str(Path(__file__).resolve().parent / "proto")
if _PROTO_ROOT not in sys.path:
    sys.path.insert(0, _PROTO_ROOT)

PROTOCOL_VERSION = 2

from nib.harness.v2 import harness_pb2, harness_pb2_grpc

from nib_harness_sdk.forwarder import (
    AsyncPipeQueue,
    AsyncTurnForwarder,
    make_session_event,
)
from nib_harness_sdk.handshake import (
    APP_PROTOCOL_VERSION,
    CORE_PROTOCOL_VERSION,
    MAGIC_COOKIE_KEY,
    MAGIC_COOKIE_VALUE,
    HandshakeError,
    ManagedGRPCServer,
    PreparedHandshake,
    configure_stderr_logging,
    prepare_handshake,
    scrub_plugin_env,
    start_grpc_server,
    write_handshake_line,
)
from nib_harness_sdk.manifest import (
    DEFAULT_HOST_TOOL_NAMESPACE,
    BuiltinTool,
    HostToolNamespace,
    build_capabilities,
)
from nib_harness_sdk.scrub import (
    JSON_PAYLOAD_FIELDS,
    PLAIN_TEXT_FIELDS,
    SAFE_METADATA_FIELDS,
    scrub_json_value_only,
    scrub_session_event,
    truncate_utf8,
    unclassified_session_event_fields,
)
from nib_harness_sdk.servicer import BaseHarnessServicer

__all__ = [
    "APP_PROTOCOL_VERSION",
    "CORE_PROTOCOL_VERSION",
    "DEFAULT_HOST_TOOL_NAMESPACE",
    "JSON_PAYLOAD_FIELDS",
    "MAGIC_COOKIE_KEY",
    "MAGIC_COOKIE_VALUE",
    "PLAIN_TEXT_FIELDS",
    "PROTOCOL_VERSION",
    "SAFE_METADATA_FIELDS",
    "AsyncPipeQueue",
    "AsyncTurnForwarder",
    "BaseHarnessServicer",
    "BuiltinTool",
    "HandshakeError",
    "HostToolNamespace",
    "ManagedGRPCServer",
    "PreparedHandshake",
    "build_capabilities",
    "configure_stderr_logging",
    "harness_pb2",
    "harness_pb2_grpc",
    "make_session_event",
    "prepare_handshake",
    "scrub_json_value_only",
    "scrub_plugin_env",
    "scrub_session_event",
    "start_grpc_server",
    "truncate_utf8",
    "unclassified_session_event_fields",
    "write_handshake_line",
]
