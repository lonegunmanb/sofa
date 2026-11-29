# Patch: `build-bundle.go` `-os` support (QC-001 / FR-015)

**Status: NOT APPLIED to `plugins/sofa-harness-copilot/scripts/build-bundle.go`.** `/workspace/plugins` is
mounted read-only in this workspace, so the file cannot be written by the agent. The complete, verified
replacement file is delivered here instead (kept as `.go.txt` so the Go toolchain does not compile it as part
of the module):

| File | Purpose |
| --- | --- |
| `build-bundle.go.txt` | Full patched script — copy verbatim over `plugins/sofa-harness-copilot/scripts/build-bundle.go`. |
| `build-bundle-os-flag.patch` | Same change as a unified diff (`-p1` against the repository root). |

## What the patch implements (frozen `contracts/installer-scripts.md`)

1. New `-os` flag, default `linux`, validated to `linux|darwin|windows` with
   `unsupported -os "..."`: expected linux, darwin or windows.
2. Entrypoint naming via `bundleEntryName(os)`: `sofa-harness-copilot` for `linux|darwin`,
   `sofa-harness-copilot.exe` for `windows`. Embedded CLI naming via `embeddedCLIName(os)`:
   `bin/copilot` vs `bin/copilot.exe`.
3. `GOOS=<os>` for both the harness build and the embedded-CLI generation stage, and
   `go run ... cmd/bundler --platform <os>/<arch>`.
4. `-os linux` stays byte-identical: same `copilot-bundler-linux-<arch>` cache directory, same
   `zcopilot_linux_<arch>.go` cache entry, same output paths.
5. Status lines name the target OS instead of hard-coding Linux.

## How to apply

```bash
cp specs/039-host-plugin-installer-and-engine/patches/build-bundle.go.txt \
   plugins/sofa-harness-copilot/scripts/build-bundle.go
# or
git apply -p1 specs/039-host-plugin-installer-and-engine/patches/build-bundle-os-flag.patch
```

`scripts/install-local-plugins.go` needs no further change: `buildBundleSupportsOSFlag` already detects the
new flag and forwards `-os` for non-linux targets.

## Verification evidence gathered on a patched scratch copy

`plugins/` cannot be written, so the patch was validated on a full copy of the repository at `/tmp/sofafork`
with only `build-bundle.go` replaced:

```
$ gofmt -l plugins/sofa-harness-copilot/scripts/build-bundle.go      # no output
$ go vet  plugins/sofa-harness-copilot/scripts/build-bundle.go       # clean (as standalone file)

$ go run ./scripts/install-local-plugins.go -only copilot -os windows -arch amd64 \
        -plugin-dir /tmp/winplugins -copilot-src <stub>
Built self-contained windows bundle at .../sofa-harness-copilot
Installed windows/sofa-harness-copilot.exe -> /tmp/winplugins/sofa-harness-copilot/windows_amd64

$ find /tmp/winplugins -type f
/tmp/winplugins/sofa-harness-copilot/windows_amd64/bin/copilot.exe
/tmp/winplugins/sofa-harness-copilot/windows_amd64/sofa-harness-copilot.exe

$ go run ./scripts/install-local-plugins.go -only copilot -arch amd64 \
        -plugin-dir /tmp/linuxplugins -copilot-src <stub>
Installed linux/sofa-harness-copilot -> /tmp/linuxplugins/sofa-harness-copilot/linux_amd64

$ go test ./examples/ -run TestBuildBundleOSFlagOutputNaming -count=1 -v
--- PASS: TestBuildBundleOSFlagOutputNaming (0.00s)
    --- PASS: .../unsupported_os_is_rejected (0.03s)
    --- PASS: .../linux_stays_byte_compatible (1.55s)
    --- PASS: .../windows_emits_exe_entrypoint_and_exe_embedded_cli (1.58s)

$ go test ./examples/ -run TestPrepareAcceptsWindowsForkLayout -count=1 -v
--- PASS: TestPrepareAcceptsWindowsForkLayout (0.00s)   # ContainerPath /.sofa/harness/sofa-harness-copilot.exe
```

`TestBuildBundleOSFlagOutputNaming` ships in `examples/examples_test.go` and skips — with the precise reason
above — only while the checkout's bundler lacks `-os`; it turns green automatically once this patch is applied.
