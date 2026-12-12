"""CLI entrypoint for the sofa-harness-claude gRPC plugin."""

from __future__ import annotations

import asyncio
import ctypes
import os
import signal
import sys

from sofa_harness_claude.handshake import (
    HandshakeError,
    configure_stderr_logging,
    prepare_handshake,
    start_grpc_server,
)
from sofa_harness_claude.sdk_backend import ClaudeAgentBackend
from sofa_harness_claude.servicer import AgentHarnessServicer

PR_SET_DUMPABLE = 4


def harden_process() -> None:
    """Make the plugin unreadable via ptrace/proc mem from same-UID children.

    Best effort by design: seccomp profiles and non-Linux hosts may reject the
    call and the plugin must still start.
    """
    if not sys.platform.startswith("linux"):
        return
    try:
        ctypes.CDLL(None, use_errno=True).prctl(PR_SET_DUMPABLE, 0, 0, 0, 0)
    except (OSError, AttributeError):
        return


def scrub_ambient_env() -> None:
    """Drop ambient Anthropic/Claude state so the host process cannot leak in."""
    prefixes = ("ANTHROPIC_", "CLAUDE_", "PLUGIN_")
    exact = {"SOFA_HARNESS_PLUGIN"}
    for key in list(os.environ.keys()):
        upper = key.upper()
        if upper in exact or any(upper.startswith(prefix) for prefix in prefixes):
            os.environ.pop(key, None)


async def _serve() -> int:
    configure_stderr_logging()
    try:
        prepared = prepare_handshake()
    except HandshakeError as exc:
        sys.stderr.write(f"{exc}\n")
        sys.stderr.flush()
        return 1
    # Only scrub once the handshake values are captured: the go-plugin cookie and
    # protocol version list arrive in the same environment this drops.
    scrub_ambient_env()

    servicer = AgentHarnessServicer(backend=ClaudeAgentBackend())
    server, _, _ = await start_grpc_server(servicer=servicer, prepared=prepared)

    stop_event = asyncio.Event()
    loop = asyncio.get_running_loop()
    for sig_name in ("SIGINT", "SIGTERM"):
        sig = getattr(signal, sig_name, None)
        if sig is not None:
            try:
                loop.add_signal_handler(sig, stop_event.set)
            except NotImplementedError:
                pass

    wait_task = asyncio.create_task(server.wait_for_termination())
    stop_task = asyncio.create_task(stop_event.wait())
    done, pending = await asyncio.wait(
        {wait_task, stop_task},
        return_when=asyncio.FIRST_COMPLETED,
    )
    if stop_task in done:
        await servicer.close_all()
        await server.stop(grace=2.0)
    for task in pending:
        task.cancel()
        await asyncio.gather(task, return_exceptions=True)
    return 0


def main() -> None:
    harden_process()
    raise SystemExit(asyncio.run(_serve()))


if __name__ == "__main__":
    main()
