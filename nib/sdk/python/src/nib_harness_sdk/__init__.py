"""nib-harness-sdk: self-contained thin-forwarder SDK for nib harness plugins."""

from __future__ import annotations

import sys
from pathlib import Path

_PROTO_ROOT = str(Path(__file__).resolve().parent / "proto")
if _PROTO_ROOT not in sys.path:
    sys.path.insert(0, _PROTO_ROOT)

PROTOCOL_VERSION = 2

from nib.harness.v2 import harness_pb2, harness_pb2_grpc  # noqa: E402
from nib_harness_sdk.forwarder import (  # noqa: E402
    AsyncPipeQueue,
    AsyncTurnForwarder,
    make_session_event,
)
from nib_harness_sdk.handshake import (  # noqa: E402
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
from nib_harness_sdk.manifest import (  # noqa: E402
    DEFAULT_HOST_TOOL_NAMESPACE,
    BuiltinTool,
    HostToolNamespace,
    build_capabilities,
)
from nib_harness_sdk.servicer import BaseHarnessServicer  # noqa: E402

__all__ = [
    "APP_PROTOCOL_VERSION",
    "AsyncPipeQueue",
    "AsyncTurnForwarder",
    "BaseHarnessServicer",
    "BuiltinTool",
    "CORE_PROTOCOL_VERSION",
    "DEFAULT_HOST_TOOL_NAMESPACE",
    "HandshakeError",
    "HostToolNamespace",
    "MAGIC_COOKIE_KEY",
    "MAGIC_COOKIE_VALUE",
    "ManagedGRPCServer",
    "PROTOCOL_VERSION",
    "PreparedHandshake",
    "build_capabilities",
    "configure_stderr_logging",
    "harness_pb2",
    "harness_pb2_grpc",
    "make_session_event",
    "prepare_handshake",
    "scrub_plugin_env",
    "start_grpc_server",
    "write_handshake_line",
]
