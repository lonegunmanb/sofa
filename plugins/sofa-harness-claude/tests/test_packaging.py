"""Packaging tests for the self-contained bundle layout.

The installed bundle only puts a single directory on ``sys.path``
(``lib/site-packages``); the v2 protocol bindings now come from the standalone
``nib-harness-sdk`` wheel rather than a plugin-local proto tree.
"""

from __future__ import annotations

import os
import site
import subprocess
import sys
from pathlib import Path

import pytest

SRC = Path(__file__).resolve().parents[1] / "src"



def _build_bundle_module():
    import importlib.util

    script_path = Path(__file__).resolve().parents[1] / "scripts" / "build_linux_bundle.py"
    spec = importlib.util.spec_from_file_location("build_linux_bundle", script_path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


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
    # Gatekeepers and source checkouts may provide editable dependencies (such as
    # nib-harness-sdk) through PYTHONPATH instead of site-packages. Preserve those
    # roots as absolute paths, but never let an alternate path to this plugin's
    # own src tree mask a broken package bootstrap.
    for entry in env.get("PYTHONPATH", "").split(os.pathsep):
        if not entry:
            continue
        resolved = Path(entry).resolve()
        if resolved != SRC.resolve():
            dependency_roots.append(str(resolved))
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
                "from nib_harness_sdk import harness_pb2, harness_pb2_grpc; "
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
    assert proc.stdout.strip() == "nib.harness.v2 AgentHarnessStub"


def test_handshake_survives_the_ambient_env_scrub() -> None:
    # The plugin launches itself with the nib magic cookie and v2 protocol list in
    # the environment, then scrubs every ANTHROPIC_/CLAUDE_/PLUGIN_ variable so
    # the SDK child cannot inherit host state. The scrub must happen after the
    # handshake values are read, never before.
    import socket
    import threading

    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        free_port = probe.getsockname()[1]

    from nib_harness_sdk.handshake import _generate_rsa4096_cert_pair

    client_cert_pem = _generate_rsa4096_cert_pair("client")[0].decode("utf-8")
    proc = subprocess.Popen(
        [sys.executable, "-m", "sofa_harness_claude"],
        cwd=str(SRC),
        env=_bundle_subprocess_env(
            NIB_HARNESS_PLUGIN="nib-harness-v2",
            PLUGIN_PROTOCOL_VERSIONS="2",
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
        assert (protocol, app_protocol, net_type) == ("1", "2", "tcp"), line[0]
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


def test_linux_entrypoints_stay_lf_only_under_windows_newline_translation(
    tmp_path: Path, monkeypatch
) -> None:
    # Path.write_text defaults to universal-newline translation. A Windows host
    # would therefore emit "#!/bin/sh\r\n" and Linux rejects the launcher's
    # shebang. Emulate that translation and require the bundler to opt out.
    bundler = _build_bundle_module()
    real_write_text = Path.write_text

    def windows_write_text(self, data, encoding=None, errors=None, newline=None):
        if newline is None:
            data = data.replace("\n", "\r\n")
            newline = ""
        return real_write_text(self, data, encoding=encoding, errors=errors, newline=newline)

    monkeypatch.setattr(Path, "write_text", windows_write_text)
    bundler.write_entrypoints(tmp_path, "linux")

    launcher = (tmp_path / "sofa-harness-claude").read_bytes()
    runner = (tmp_path / "run_plugin.py").read_bytes()
    assert launcher.startswith(b"#!/bin/sh\n")
    assert b"\r" not in launcher
    assert b"\r" not in runner


@pytest.mark.skipif(os.name == "nt", reason="POSIX launcher cannot execute on a Windows host")
def test_linux_launcher_falls_back_to_versioned_python_without_python3_symlink(tmp_path: Path) -> None:
    bundler = _build_bundle_module()
    bundler.write_entrypoints(tmp_path, "linux")

    interpreter = tmp_path / "python" / "bin" / "python3.12"
    interpreter.parent.mkdir(parents=True)
    interpreter.write_text(
        '#!/bin/sh\nprintf "interpreter=%s\\n" "$0"\nprintf "arg=%s\\n" "$@"\n',
        encoding="utf-8",
        newline="\n",
    )
    interpreter.chmod(0o755)
    assert not (interpreter.parent / "python3").exists()

    proc = subprocess.run(
        [str(tmp_path / "sofa-harness-claude"), "alpha", "beta"],
        capture_output=True,
        text=True,
        check=False,
    )

    assert proc.returncode == 0, proc.stderr
    lines = proc.stdout.splitlines()
    assert lines[0].startswith("interpreter=")
    assert lines[0].endswith("python3.12")
    assert "arg=-s" in lines
    assert any(line.endswith("run_plugin.py") for line in lines)
    assert "arg=alpha" in lines
    assert "arg=beta" in lines


def test_ensure_python3_entry_materialises_the_versioned_binary(tmp_path: Path) -> None:
    bundler = _build_bundle_module()
    source = tmp_path / "source"
    (source / "bin").mkdir(parents=True)
    (source / "bin" / "python3.12").write_bytes(b"standalone-python")

    destination = tmp_path / "python"
    bundler.copy_interpreter(source, destination)
    assert not (destination / "bin" / "python3").exists()

    entry = bundler.ensure_python3_entry(destination, "linux")
    assert entry == destination / "bin" / "python3"
    assert entry.read_bytes() == b"standalone-python"
