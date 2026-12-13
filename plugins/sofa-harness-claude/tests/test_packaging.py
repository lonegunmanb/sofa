"""Packaging tests for the self-contained bundle layout.

The installed bundle only puts a single directory on ``sys.path``
(``lib/site-packages``); it never injects ``src/sofa_harness_claude/proto`` the
way pytest's ``pythonpath`` does. Importing the package must therefore make
``sofa.harness.v1`` importable on its own.
"""

from __future__ import annotations

import os
import site
import subprocess
import sys
from pathlib import Path

SRC = Path(__file__).resolve().parents[1] / "src"

from sofa_harness_claude.handshake import _generate_rsa4096_cert_pair


def _bundle_subprocess_env(**overrides: str) -> dict[str, str]:
    """Mirror the bundle's import roots without leaking pytest's injected paths.

    An installed bundle keeps third-party wheels in the interpreter's
    site-packages, while the generated protos live under
    ``src/sofa_harness_claude/proto``. Carry the interpreter's real dependency
    roots forward but replace ``PYTHONPATH`` with just ``SRC`` so pytest's
    ``pythonpath`` injection cannot mask a broken package bootstrap. Dropping
    ``HOME``/``VIRTUAL_ENV`` instead would hide user-site or venv wheels such as
    protobuf and turn this check into a test of the ambient environment.
    """
    env = os.environ.copy()
    dependency_roots = [*site.getsitepackages(), site.getusersitepackages()]
    python_path = [str(SRC), *(root for root in dependency_roots if root and Path(root).is_dir())]
    env["PYTHONPATH"] = os.pathsep.join(dict.fromkeys(python_path))
    env.setdefault("PATH", "/usr/bin:/bin")
    env.update(overrides)
    return env


def test_importing_the_package_exposes_the_generated_proto_modules() -> None:
    # Only the source root is on the path: exactly what a bundle without the
    # proto bootstrap looks like, because the proto tree lives under the
    # package directory rather than at the top of site-packages.
    proc = subprocess.run(
        [
            sys.executable,
            "-c",
            (
                "import sofa_harness_claude; "
                "from sofa.harness.v1 import harness_pb2, harness_pb2_grpc; "
                "print(harness_pb2.DESCRIPTOR.package, harness_pb2_grpc.AgentHarnessStub.__name__)"
            ),
        ],
        cwd=str(SRC),
        env=_bundle_subprocess_env(),
        capture_output=True,
        text=True,
        check=False,
    )
    assert proc.returncode == 0, proc.stderr
    assert proc.stdout.strip() == "sofa.harness.v1 AgentHarnessStub"


def test_handshake_survives_the_ambient_env_scrub() -> None:
    # The plugin launches itself with the go-plugin magic cookie and protocol
    # version list in the environment, then scrubs every ANTHROPIC_/CLAUDE_/
    # PLUGIN_ variable so the SDK child cannot inherit host state. The scrub must
    # happen after the handshake values are read, never before.
    import socket
    import threading

    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        free_port = probe.getsockname()[1]

    client_cert_pem = _generate_rsa4096_cert_pair("client")[0].decode("utf-8")
    proc = subprocess.Popen(
        [sys.executable, "-m", "sofa_harness_claude"],
        cwd=str(SRC),
        env=_bundle_subprocess_env(
            SOFA_HARNESS_PLUGIN="sofa-harness-v1",
            PLUGIN_PROTOCOL_VERSIONS="1",
            PLUGIN_CLIENT_CERT=client_cert_pem,
            PLUGIN_MIN_PORT=str(free_port),
            PLUGIN_MAX_PORT=str(free_port),
            ANTHROPIC_API_KEY="sk-must-not-survive-the-scrub",
        ),
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    try:
        line: list[str] = []
        reader = threading.Thread(target=lambda: line.append(proc.stdout.readline()), daemon=True)
        reader.start()
        reader.join(60)
        if not line or not line[0].strip():
            if proc.poll() is None:
                proc.kill()
            stdout_tail, stderr = proc.communicate(timeout=30)
            diagnostics = stderr.strip() or stdout_tail.strip()
            raise AssertionError(f"plugin never emitted a handshake line: {diagnostics}")
        fields = [field.strip() for field in line[0].strip().split("|")]
        assert len(fields) >= 6, line[0]
        protocol, app_protocol, net_type, bound_addr, transport = fields[:5]
        assert (protocol, app_protocol, net_type) == ("1", "1", "tcp"), line[0]
        assert transport == "grpc", line[0]
        assert bound_addr, line[0]
        assert fields[5], f"handshake line is missing the server certificate: {line[0]}"
    finally:
        if proc.poll() is None:
            proc.kill()
        proc.wait(timeout=30)


def test_install_site_packages_pins_bundled_python_version(tmp_path: Path, monkeypatch) -> None:
    # The bundled standalone CPython is pinned to PYTHON_VERSION (3.12). If uv
    # runs on a host with Python 3.13+, omitting --python-version resolves
    # cpython-313 wheels (e.g. cygrpc.cpython-313-*.so) that fail to import at
    # runtime under the bundled 3.12 interpreter.
    import importlib.util

    script_path = Path(__file__).resolve().parents[1] / "scripts" / "build_linux_bundle.py"
    spec = importlib.util.spec_from_file_location("build_linux_bundle", script_path)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)

    recorded: list[list[str]] = []
    monkeypatch.setattr(mod, "_uv", lambda: "uv")
    monkeypatch.setattr(mod, "_run", lambda cmd, cwd=None: recorded.append(list(cmd)))

    mod.install_site_packages(tmp_path / "full", "linux", "amd64", include_sdk=True)
    mod.install_site_packages(tmp_path / "nosdk", "linux", "amd64", include_sdk=False)

    assert len(recorded) == 2
    for cmd in recorded:
        assert "--python-version" in cmd, f"missing --python-version in {cmd}"
        idx = cmd.index("--python-version")
        assert cmd[idx + 1] == mod.PYTHON_VERSION, f"expected {mod.PYTHON_VERSION}, got {cmd}"


def test_provision_interpreter_cross_builds_via_uv_install_dir(tmp_path: Path, monkeypatch) -> None:
    import importlib.util

    script_path = Path(__file__).resolve().parents[1] / "scripts" / "build_linux_bundle.py"
    spec = importlib.util.spec_from_file_location("build_linux_bundle", script_path)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)

    recorded: list[list[str]] = []
    monkeypatch.setattr(mod, "_uv", lambda: "uv")
    monkeypatch.setattr(mod.tempfile, "gettempdir", lambda: str(tmp_path))

    def fake_run(cmd: list[str]) -> None:
        recorded.append(list(cmd))
        install_dir = Path(cmd[cmd.index("--install-dir") + 1])
        py_tree = install_dir / f"cpython-{mod.PYTHON_VERSION}.16-macos-aarch64-none"
        (py_tree / "bin").mkdir(parents=True, exist_ok=True)
        (py_tree / "bin" / "python3").write_text("", encoding="utf-8")

    monkeypatch.setattr(mod, "_run", fake_run)

    # Pick a target guaranteed to differ from the current host OS.
    target_os = "darwin" if sys.platform != "darwin" else "linux"
    result = mod.provision_interpreter(target_os, "arm64", None)
    assert result.is_dir()
    assert (result / "bin").is_dir()
    assert len(recorded) == 1
    cmd = recorded[0]
    assert cmd[:4] == ["uv", "python", "install", "--no-bin"]
    assert mod.uv_python_request(target_os, "arm64") in cmd
