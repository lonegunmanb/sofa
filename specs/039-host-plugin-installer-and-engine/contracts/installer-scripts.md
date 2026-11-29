# Contract: Installer scripts (`scripts/`, `plugins/sofa-harness-copilot/scripts/`)

## `plugins/sofa-harness-copilot/scripts/build-bundle.go`

- New flag `-os` (default `linux`), validated to `linux|darwin|windows`.
- Output entrypoint name `sofa-harness-copilot` for `linux|darwin`, `sofa-harness-copilot.exe` for `windows`.
- `GOOS` passed to `go build` equals `-os` for both the harness binary and the embedded-CLI source generation
  stage (`go run ... cmd/bundler --platform <os>/<arch>`).
- `-arch` continues to accept `amd64|arm64`.
- Linux behavior at `-os linux` is byte-identical to the pre-slice implementation (same cache file names
  `zcopilot_linux_<arch>.go`, same output path).
- The override mode (`-copilotbin`) places `<bundle>/bin/copilot[.exe]` and the OS-correct entrypoint.

## `scripts/install-local-plugins.go`

- New flags:
  - `-os` (default: platform detection as today, i.e. Linux for the container path).
  - `-host` (bool): equivalent to `-os runtime.GOOS -arch runtime.GOARCH`; explicit `-os`/`-arch` still win when
    both are supplied.
- Copilot installs to `<plugin-dir>/sofa-harness-copilot/<os>_<arch>/` with entrypoint
  `sofa-harness-copilot[.exe]`.
- `-os` is forwarded to `build-bundle.go`.
- Antigravity:
  - Linux: unchanged (Python bundler).
  - Non-Linux or `-host` on a non-Linux host: installs a symlink-free entrypoint
    `sofa-harness-antigravity.cmd` (Windows) or mode-`0755` shell script (macOS) that forwards to the plugin
    `.venv`/`uv run`; no symlinks anywhere in the installed tree.
- `installer.Prepare` MUST accept the produced layout for `Platform{OS: <os>, Arch: <arch>}`.
- Existing container (`linux_<arch>`) layout stays byte-compatible when neither `-host` nor `-os` is passed.

## Cross-script invariant

`-os windows` produces exactly one of `sofa-harness-copilot.exe`, `.cmd`, or bare name per installer candidate
order, and the installer resolves the produced file (`PreparedPlugin.HostPath` ends with `.exe`).
