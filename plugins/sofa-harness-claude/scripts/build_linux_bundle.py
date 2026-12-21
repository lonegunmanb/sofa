#!/usr/bin/env python3
"""Build a self-contained sofa-harness-claude bundle.

The bundle contains a relocatable standalone CPython, the vendored
``claude-agent-sdk`` wheel (which itself ships the ``_bundled/claude`` Claude
Code binary) and the plugin package, so both the container and ``-host`` modes
never need a pre-installed ``claude`` CLI or Node.js.

Layout::

    <out>/
    ├── sofa-harness-claude        # 0755 POSIX launcher (or .cmd on Windows)
    ├── run_plugin.py
    ├── python/                    # standalone CPython (glibc >= 2.28 on Linux)
    └── lib/site-packages/         # sofa_harness_claude + claude_agent_sdk
"""

from __future__ import annotations

import argparse
import os
import platform
import shutil
import subprocess
import sys
import tempfile
import zipfile
from pathlib import Path

PLUGIN_ROOT = Path(__file__).resolve().parent.parent
PACKAGE_NAME = "sofa_harness_claude"
NIB_SDK_DISTRIBUTION = "nib-harness-sdk"
NIB_SDK_VERSION = "0.1.0"
LAUNCHER_BASENAME = "sofa-harness-claude"
PYTHON_VERSION = "3.12"
EXECUTABLE_MODE = 0o100755
REGULAR_MODE = 0o100644
BUNDLED_CLAUDE_RELATIVE = Path("claude_agent_sdk") / "_bundled"

# `uv pip install --python-platform` triples: Linux targets the manylinux_2_28
# baseline because the runtime image ships glibc >= 2.28.
PYTHON_PLATFORMS = {
    ("linux", "amd64"): "x86_64-manylinux_2_28",
    ("linux", "arm64"): "aarch64-manylinux_2_28",
    ("darwin", "amd64"): "x86_64-apple-darwin",
    ("darwin", "arm64"): "aarch64-apple-darwin",
    ("windows", "amd64"): "x86_64-pc-windows-msvc",
    # PyPI does not publish win_arm64 wheels for grpcio / claude-agent-sdk;
    # Windows on ARM executes x64 CPython + bundled claude.exe transparently.
    ("windows", "arm64"): "x86_64-pc-windows-msvc",
}

# `uv python install` target requests for cross-platform standalone CPython downloads.
UV_PYTHON_TARGETS = {
    ("linux", "amd64"): f"cpython-{PYTHON_VERSION}-linux-x86_64-gnu",
    ("linux", "arm64"): f"cpython-{PYTHON_VERSION}-linux-aarch64-gnu",
    ("darwin", "amd64"): f"cpython-{PYTHON_VERSION}-macos-x86_64-none",
    ("darwin", "arm64"): f"cpython-{PYTHON_VERSION}-macos-aarch64-none",
    ("windows", "amd64"): f"cpython-{PYTHON_VERSION}-windows-x86_64-none",
    ("windows", "arm64"): f"cpython-{PYTHON_VERSION}-windows-x86_64-none",
}

RUNNER_SOURCE = '''"""Bundle-local entrypoint: vendor site-packages onto sys.path."""

import os
import sys

_HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(_HERE, "lib", "site-packages"))

from sofa_harness_claude.__main__ import main

if __name__ == "__main__":
    main()
'''

LAUNCHER_SOURCE = """#!/bin/sh
set -eu
DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
PY="$DIR/python/bin/python3"
if [ ! -x "$PY" ]; then
  PY="$DIR/python/bin/python3.12"
fi
if [ ! -x "$PY" ]; then
  for candidate in "$DIR"/python/bin/python3.*; do
    if [ -x "$candidate" ]; then
      PY="$candidate"
      break
    fi
  done
fi
if [ ! -x "$PY" ]; then
  echo "sofa-harness-claude: no bundled python3 interpreter under $DIR/python/bin" >&2
  exit 127
fi
exec "$PY" -s -B "$DIR/run_plugin.py" "$@"
"""

LAUNCHER_CMD_SOURCE = """@echo off\r
setlocal\r
set "DIR=%~dp0"\r
"%DIR%python\\python.exe" -s -B "%DIR%run_plugin.py" %*\r
"""


class BundleError(RuntimeError):
    """Raised when a bundle cannot be produced self-contained."""


def launcher_name(target_os: str) -> str:
    return f"{LAUNCHER_BASENAME}.cmd" if target_os == "windows" else LAUNCHER_BASENAME


def bundled_claude_name(target_os: str) -> str:
    return "claude.exe" if target_os == "windows" else "claude"


def python_platform(target_os: str, target_arch: str) -> str:
    try:
        return PYTHON_PLATFORMS[(target_os, target_arch)]
    except KeyError:
        raise BundleError(f"unsupported target {target_os}/{target_arch}") from None


def is_executable_entry(arcname: str, target_os: str = "linux") -> bool:
    """True for the launcher, the vendored interpreter and the Claude Code binary."""
    parts = Path(arcname).parts
    if not parts:
        return False
    if len(parts) == 1 and parts[0] == launcher_name(target_os):
        return True
    if len(parts) >= 3 and parts[0] == "python" and parts[1] == "bin":
        return True
    claude_parts = BUNDLED_CLAUDE_RELATIVE.parts
    if len(parts) >= len(claude_parts) + 1:
        tail = parts[-len(claude_parts) - 1 :]
        if tail[:-1] == claude_parts and tail[-1] == bundled_claude_name(target_os):
            return True
    return False


def write_executable_zip(root: Path, zip_path: Path, target_os: str = "linux") -> Path:
    """Zip ``root`` preserving 0755 for executable entries.

    ``ZipInfo.create_system`` must be 3 (Unix) so the host installer's unzip
    honours ``external_attr``; otherwise a Release produced on Windows NTFS
    extracts the launcher and ``_bundled/claude`` as non-executable files.
    """
    root = Path(root)
    zip_path = Path(zip_path)
    zip_path.parent.mkdir(parents=True, exist_ok=True)
    with zipfile.ZipFile(zip_path, "w", zipfile.ZIP_DEFLATED) as archive:
        for path in sorted(root.rglob("*")):
            if path.is_dir():
                continue
            if path.is_symlink():
                raise BundleError(f"bundle must not contain symlinks: {path}")
            arcname = path.relative_to(root).as_posix()
            mode = EXECUTABLE_MODE if is_executable_entry(arcname, target_os) else REGULAR_MODE
            info = zipfile.ZipInfo(arcname, date_time=(1980, 1, 1, 0, 0, 0))
            info.create_system = 3
            info.external_attr = mode << 16
            info.compress_type = zipfile.ZIP_DEFLATED
            archive.writestr(info, path.read_bytes())
    return zip_path


def _uv() -> str:
    uv = os.environ.get("SOFA_UV") or shutil.which("uv")
    if not uv:
        raise BundleError("uv is required to build the bundle (install uv or set SOFA_UV)")
    return uv


def _run(cmd: list[str]) -> None:
    print("+ " + " ".join(cmd), file=sys.stderr)
    subprocess.run(cmd, check=True, env=_uv_env())


def _uv_env() -> dict[str, str]:
    """uv's 30s default HTTP timeout aborts the 178MB claude-agent-sdk wheel.

    The budget stays inside a default `go test` 10m timeout so a throttled index
    fails with a readable error instead of hanging the caller.
    """
    env = dict(os.environ)
    env.setdefault("UV_HTTP_TIMEOUT", "120")
    env.setdefault("UV_HTTP_RETRIES", "2")
    return env


def uv_python_request(target_os: str, target_arch: str) -> str:
    try:
        return UV_PYTHON_TARGETS[(target_os, target_arch)]
    except KeyError:
        raise BundleError(f"unsupported target {target_os}/{target_arch}") from None


def _is_standalone_python_dir(path: Path) -> bool:
    return (path / "bin").is_dir() or (path / "python.exe").exists()


def provision_interpreter(target_os: str, target_arch: str, python_root: Path | None) -> Path:
    """Return a standalone CPython tree for the target platform."""
    if python_root is not None:
        python_root = Path(python_root)
        if not _is_standalone_python_dir(python_root):
            raise BundleError(f"--python-root {python_root} is not a standalone CPython tree")
        return python_root

    uv = _uv()
    host_os = {"linux": "linux", "darwin": "darwin", "win32": "windows"}.get(sys.platform, sys.platform)
    host_arch = "arm64" if platform.machine().lower() in {"arm64", "aarch64"} else "amd64"
    if (target_os, target_arch) != (host_os, host_arch):
        request = uv_python_request(target_os, target_arch)
        install_dir = Path(tempfile.gettempdir()) / "sofa-claude-python" / f"{target_os}_{target_arch}"
        install_dir.mkdir(parents=True, exist_ok=True)
        _run([uv, "python", "install", "--no-bin", "--install-dir", str(install_dir), request])
        candidates = sorted(
            (
                entry
                for entry in install_dir.iterdir()
                if entry.is_dir()
                and not entry.is_symlink()
                and entry.name.startswith(f"cpython-{PYTHON_VERSION}.")
                and _is_standalone_python_dir(entry)
            ),
            reverse=True,
        )
        if not candidates:
            raise BundleError(
                f"uv python install succeeded for {request} in {install_dir}, "
                "but no standalone CPython directory was found"
            )
        return candidates[0]

    _run([uv, "python", "install", "--no-bin", PYTHON_VERSION])
    probe = subprocess.run(
        [uv, "python", "find", PYTHON_VERSION],
        check=True,
        capture_output=True,
        text=True,
    )
    interpreter = Path(probe.stdout.strip())
    base_prefix = subprocess.run(
        [str(interpreter), "-c", "import sys; print(sys.base_prefix)"],
        check=True,
        capture_output=True,
        text=True,
    ).stdout.strip()
    return Path(base_prefix)


def copy_interpreter(source: Path, destination: Path) -> None:
    """Copy a standalone CPython, materialising symlinks for archive safety."""
    for path in sorted(source.rglob("*")):
        relative = path.relative_to(source)
        target = destination / relative
        if path.is_symlink():
            if relative.parts[:2] == ("lib", "pkgconfig"):
                continue
            resolved = path.resolve()
            if not resolved.exists() or resolved.is_dir():
                continue
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(resolved, target)
        elif path.is_dir():
            target.mkdir(parents=True, exist_ok=True)
        else:
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(path, target)


def _versioned_python3_candidates(bin_dir: Path) -> list[Path]:
    candidates = []
    for path in bin_dir.glob("python3.*"):
        version = path.name.removeprefix("python3.")
        if (
            path.is_file()
            and not path.is_symlink()
            and version
            and all(part.isdigit() for part in version.split("."))
        ):
            candidates.append(path)
    return sorted(candidates, reverse=True)


def ensure_python3_entry(python_dir: Path, target_os: str = "linux") -> Path | None:
    """Materialise ``bin/python3`` when a Windows host dropped the symlink.

    Standalone Linux CPython ships ``bin/python3 -> bin/python3.12``. Windows
    archive extraction (or a symlink-privilege failure) can silently skip that
    link, leaving only the concrete ``python3.12`` binary. The POSIX launcher
    then execs a missing path, so copy the concrete binary into place.
    """
    if target_os == "windows":
        return None
    bin_dir = python_dir / "bin"
    python3 = bin_dir / "python3"
    if python3.exists():
        return python3
    candidates = _versioned_python3_candidates(bin_dir)
    if not candidates:
        raise BundleError(f"standalone CPython under {python_dir} has no python3 interpreter")
    shutil.copy2(candidates[0], python3)
    python3.chmod(EXECUTABLE_MODE)
    return python3


def nib_sdk_requirement(nib_sdk_wheel: Path | None) -> str:
    """Resolve the nib-harness-sdk install target: local wheel or versioned index package."""
    if nib_sdk_wheel is None:
        return f"{NIB_SDK_DISTRIBUTION}=={NIB_SDK_VERSION}"
    wheel = Path(nib_sdk_wheel)
    if wheel.is_symlink():
        raise BundleError(f"--nib-sdk-wheel {wheel} must be a real wheel file, not a symlink")
    if not wheel.is_file() or wheel.stat().st_size == 0:
        raise BundleError(f"--nib-sdk-wheel {wheel} must be a non-empty regular file")
    if wheel.suffix != ".whl":
        raise BundleError(f"--nib-sdk-wheel {wheel} must be a .whl file")
    return str(wheel.resolve())


def copy_package_tree(source: Path, destination: Path) -> None:
    """Copy a pure-Python package into site-packages without symlinks or bytecode."""
    if destination.exists():
        shutil.rmtree(destination)
    for path in sorted(source.rglob("*")):
        relative = path.relative_to(source)
        if "__pycache__" in relative.parts or path.suffix in {".pyc", ".pyo"}:
            continue
        if path.is_symlink():
            raise BundleError(f"bundle source must not contain symlinks: {path}")
        target = destination / relative
        if path.is_dir():
            target.mkdir(parents=True, exist_ok=True)
        else:
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(path, target)


def install_site_packages(
    out: Path,
    target_os: str,
    target_arch: str,
    include_sdk: bool,
    nib_sdk_wheel: Path | None = None,
) -> Path:
    site_packages = out / "lib" / "site-packages"
    if site_packages.exists():
        shutil.rmtree(site_packages)
    site_packages.mkdir(parents=True)
    requirement = nib_sdk_requirement(nib_sdk_wheel)
    if not include_sdk:
        # --skip-sdk keeps claude-agent-sdk out of the bundle (the host provides it),
        # but nib-harness-sdk is always vendored so the bundle imports offline.
        copy_package_tree(PLUGIN_ROOT / "src" / PACKAGE_NAME, site_packages / PACKAGE_NAME)
        _run(
            [
                _uv(),
                "pip",
                "install",
                "--target",
                str(site_packages),
                "--python-version",
                PYTHON_VERSION,
                "--python-platform",
                python_platform(target_os, target_arch),
                requirement,
            ]
        )
        return site_packages
    _run(
        [
            _uv(),
            "pip",
            "install",
            "--target",
            str(site_packages),
            "--python-version",
            PYTHON_VERSION,
            "--python-platform",
            python_platform(target_os, target_arch),
            "--only-binary",
            ":all:",
            "--no-binary",
            PACKAGE_NAME,
            "--no-sources",
            str(PLUGIN_ROOT),
            requirement,
        ]
    )
    return site_packages


def enforce_bundled_claude(site_packages: Path, target_os: str, *, require: bool = True) -> Path | None:
    """Fail closed when the vendored Claude Code binary is missing or a symlink."""
    bundled = site_packages / BUNDLED_CLAUDE_RELATIVE / bundled_claude_name(target_os)
    if not bundled.exists():
        if require:
            raise BundleError(
                f"claude-agent-sdk did not vendor {bundled.relative_to(site_packages)}; "
                "the bundle would need a host-installed Claude Code CLI"
            )
        return None
    if bundled.is_symlink():
        raise BundleError(f"{bundled} must be a real binary, not a symlink")
    if target_os != "windows":
        bundled.chmod(EXECUTABLE_MODE)
    return bundled


def mark_executables(out: Path, target_os: str) -> None:
    if target_os == "windows":
        return
    for path in out.rglob("*"):
        if path.is_file() and is_executable_entry(path.relative_to(out).as_posix(), target_os):
            path.chmod(EXECUTABLE_MODE)


def write_entrypoints(out: Path, target_os: str) -> Path:
    """Write the bundle entrypoints with LF line endings on every host OS.

    ``Path.write_text`` defaults to universal-newline translation, so a Windows
    build would turn the POSIX shebang into ``#!/bin/sh\\r`` and break exec in
    Linux containers. Pass ``newline="\\n"`` explicitly for every generated file
    (the Windows ``.cmd`` body already carries its own CRLF).
    """
    (out / "run_plugin.py").write_text(RUNNER_SOURCE, encoding="utf-8", newline="\n")
    launcher = out / launcher_name(target_os)
    if target_os == "windows":
        launcher.write_text(LAUNCHER_CMD_SOURCE, encoding="utf-8", newline="\n")
    else:
        launcher.write_text(LAUNCHER_SOURCE, encoding="utf-8", newline="\n")
        launcher.chmod(EXECUTABLE_MODE)
    return launcher


def build_bundle(
    out_parent: Path,
    *,
    target_os: str = "linux",
    target_arch: str = "amd64",
    python_root: Path | None = None,
    include_sdk: bool = True,
    nib_sdk_wheel: Path | None = None,
    zip_path: Path | None = None,
) -> Path:
    out_parent = Path(out_parent)
    out = out_parent / LAUNCHER_BASENAME
    if out.exists():
        shutil.rmtree(out)
    out.mkdir(parents=True)

    interpreter = provision_interpreter(target_os, target_arch, python_root)
    copy_interpreter(interpreter, out / "python")
    ensure_python3_entry(out / "python", target_os)

    site_packages = install_site_packages(out, target_os, target_arch, include_sdk, nib_sdk_wheel)
    if include_sdk:
        enforce_bundled_claude(site_packages, target_os, require=True)
    else:
        enforce_bundled_claude(site_packages, target_os, require=False)

    write_entrypoints(out, target_os)

    mark_executables(out, target_os)
    if zip_path is not None:
        write_executable_zip(out, zip_path, target_os)
    return out


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--os", dest="target_os", default="linux", choices=["linux", "darwin", "windows"])
    parser.add_argument("--arch", dest="target_arch", default="amd64", choices=["amd64", "arm64"])
    parser.add_argument("--out", default=str(PLUGIN_ROOT / "dist"), help="output parent directory")
    parser.add_argument("--zip", dest="zip_path", default=None)
    parser.add_argument(
        "--python-root",
        default=None,
        help="standalone CPython tree for the target platform (required when cross-building)",
    )
    parser.add_argument(
        "--skip-sdk",
        action="store_true",
        help="do not vendor claude-agent-sdk (used when the host provides the SDK)",
    )
    parser.add_argument(
        "--nib-sdk-wheel",
        dest="nib_sdk_wheel",
        default=None,
        help="path to a prebuilt nib-harness-sdk .whl (defaults to installing the versioned index package)",
    )
    return parser


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        out = build_bundle(
            Path(args.out),
            target_os=args.target_os,
            target_arch=args.target_arch,
            python_root=Path(args.python_root) if args.python_root else None,
            include_sdk=not args.skip_sdk,
            nib_sdk_wheel=Path(args.nib_sdk_wheel) if args.nib_sdk_wheel else None,
            zip_path=Path(args.zip_path) if args.zip_path else None,
        )
    except (BundleError, subprocess.CalledProcessError) as exc:
        print(f"build_linux_bundle: {exc}", file=sys.stderr)
        return 1
    print(out)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
