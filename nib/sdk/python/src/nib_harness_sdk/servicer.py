"""Base servicer for nib.harness.v2 AgentHarness implementations."""

from __future__ import annotations

from typing import Any

import grpc

from nib.harness.v2 import harness_pb2, harness_pb2_grpc
from nib_harness_sdk.manifest import HostToolNamespace


class BaseHarnessServicer(harness_pb2_grpc.AgentHarnessServicer):
    """Default v2 servicer with dynamic host-tool namespace resolution."""

    def __init__(
        self,
        capabilities: harness_pb2.GetCapabilitiesResponse | None = None,
    ) -> None:
        super().__init__()
        self.capabilities = capabilities

    @staticmethod
    def resolve_host_tool_namespace(
        request_or_namespace: Any = "",
    ) -> HostToolNamespace:
        if hasattr(request_or_namespace, "host_tool_namespace"):
            raw = request_or_namespace.host_tool_namespace
        else:
            raw = request_or_namespace
        return HostToolNamespace(raw)

    async def GetCapabilities(
        self,
        request: harness_pb2.GetCapabilitiesRequest,
        context: grpc.aio.ServicerContext,
    ) -> harness_pb2.GetCapabilitiesResponse:
        if self.capabilities is None:
            await context.abort(
                grpc.StatusCode.UNIMPLEMENTED,
                "GetCapabilities is not implemented",
            )
        return self.capabilities

    async def OpenSession(self, request: Any, context: grpc.aio.ServicerContext) -> Any:
        await context.abort(grpc.StatusCode.UNIMPLEMENTED, "OpenSession is not implemented")

    async def RunTurn(self, request_iterator: Any, context: grpc.aio.ServicerContext) -> Any:
        await context.abort(grpc.StatusCode.UNIMPLEMENTED, "RunTurn is not implemented")
        if False:  # pragma: no cover - keeps async generator shape for overrides
            yield None

    async def AbortTurn(self, request: Any, context: grpc.aio.ServicerContext) -> Any:
        await context.abort(grpc.StatusCode.UNIMPLEMENTED, "AbortTurn is not implemented")

    async def ResumeSession(self, request: Any, context: grpc.aio.ServicerContext) -> Any:
        await context.abort(grpc.StatusCode.UNIMPLEMENTED, "ResumeSession is not implemented")

    async def ReadMCPResource(self, request: Any, context: grpc.aio.ServicerContext) -> Any:
        await context.abort(
            grpc.StatusCode.UNIMPLEMENTED,
            "ReadMCPResource is not implemented",
        )

    async def CloseSession(self, request: Any, context: grpc.aio.ServicerContext) -> Any:
        await context.abort(grpc.StatusCode.UNIMPLEMENTED, "CloseSession is not implemented")

    async def close_all(self) -> None:
        """Hook invoked before graceful Shutdown; subclasses may clean up sessions."""
        return None
