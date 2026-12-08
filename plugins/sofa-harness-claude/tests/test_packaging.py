"""Packaging tests for the self-contained bundle layout.

The installed bundle only puts a single directory on ``sys.path``
(``lib/site-packages``); it never injects ``src/sofa_harness_claude/proto`` the
way pytest's ``pythonpath`` does. Importing the package must therefore make
``sofa.harness.v1`` importable on its own.
"""

from __future__ import annotations

import subprocess
import sys
from pathlib import Path

SRC = Path(__file__).resolve().parents[1] / "src"

from sofa_harness_claude.handshake import _generate_rsa4096_cert_pair  # noqa: E402


def test_importing_the_package_exposes_the_generated_proto_modules() -> None:
    # Only the source root is on the path: exactly what a bundle without the
    # proto bootstrap looks like, because the proto tree lives under the
    # package directory rather than at the top of site-packages.
    proc = subprocess.run(
        [
            sys.executable,
            "-c",
            "import sofa_harness_claude; "
            "from sofa.harness.v1 import harness_pb2, harness_pb2_grpc; "
            "print(harness_pb2.DESCRIPTOR.package, harness_pb2_grpc.AgentHarnessStub.__name__)",
        ],
        cwd=str(SRC),
        env={"PYTHONPATH": str(SRC), "PATH": "/usr/bin:/bin"},
        capture_output=True,
        text=True,
    )
    assert proc.returncode == 0, proc.stderr
    assert proc.stdout.strip() == "sofa.harness.v1 AgentHarnessStub"


def test_handshake_survives_the_ambient_env_scrub() -> None:
    # The plugin launches itself with the go-plugin magic cookie and protocol
    # version list in the environment, then scrubs every ANTHROPIC_/CLAUDE_/
    # PLUGIN_ variable so the SDK child cannot inherit host state. The scrub must
    # happen after the handshake values are read, never before.
    import threading

    import socket

    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        free_port = probe.getsockname()[1]

    client_cert_pem = _generate_rsa4096_cert_pair("client")[0].decode("utf-8")
    proc = subprocess.Popen(
        [sys.executable, "-m", "sofa_harness_claude"],
        cwd=str(SRC),
        env={
            "PYTHONPATH": str(SRC),
            "PATH": "/usr/bin:/bin",
            "SOFA_HARNESS_PLUGIN": "sofa-harness-v1",
            "PLUGIN_PROTOCOL_VERSIONS": "1",
            "PLUGIN_CLIENT_CERT": client_cert_pem,
            "PLUGIN_MIN_PORT": str(free_port),
            "PLUGIN_MAX_PORT": str(free_port),
            "ANTHROPIC_API_KEY": "sk-must-not-survive-the-scrub",
        },
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    try:
        line: list[str] = []
        reader = threading.Thread(target=lambda: line.append(proc.stdout.readline()), daemon=True)
        reader.start()
        reader.join(60)
        stderr = ""
        if not line:
            stderr = proc.stderr.read() if proc.poll() is not None else ""
        assert line, f"plugin never emitted a handshake line: {stderr.strip()}"
        protocol, app_protocol, net_type = line[0].split("|")[:3]
        assert (protocol, app_protocol, net_type) == ("1", "1", "tcp"), line[0]
        assert "|grpc|" in line[0], line[0]
    finally:
        proc.kill()
        proc.wait(timeout=30)
