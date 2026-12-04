# CDI Validation Contract

## API

```go
// internal/sysinfo
var DefaultCDISearchDirs = []string{"/etc/cdi", "/var/run/cdi"}

const NVIDIACDIKind = "nvidia.com/gpu"

type CDIOptions struct {
    SearchDirs []string
    Devices    []wontonsched.NodeDeviceGroup
    DisableGPU bool
}

func (o CDIOptions) ReportDevices() []wontonsched.NodeDeviceGroup

// EnsureNVIDIACDI returns nil when no NVIDIA GPU is present, when DisableGPU is set,
// or when a usable nvidia.com/gpu CDI spec exists in SearchDirs.
func EnsureNVIDIACDI(opts CDIOptions) error

// HasContainerRuntime reports whether attrs["runtime"] names docker, nerdctl or podman.
func HasContainerRuntime(attributes map[string]string) bool
```

## Error text (exact, byte-for-byte)

```
NVIDIA GPU detected on host, but container CDI specification for "nvidia.com/gpu" was not found in /etc/cdi or /var/run/cdi; generate it with "sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml" or pass --disable-gpu to start as a CPU-only worker
```

The message is a fixed constant: it always names `/etc/cdi` and `/var/run/cdi` even when a test
overrides `SearchDirs`, because it is operator remediation text, not a diagnostic dump.

## Acceptance table

| Host state | `Devices` | Result |
|------------|-----------|--------|
| `--disable-gpu` | any | `nil` error, `ReportDevices() == nil` |
| no NVIDIA device (CPU-only, Apple-only) | `nil` / `apple/gpu` | `nil` error |
| NVIDIA group with zero instances | any | `nil` error (nothing allocatable) |
| NVIDIA device, `nvidia.yaml` with `kind: nvidia.com/gpu` + ≥1 device | nvidia | `nil` error |
| NVIDIA device, JSON spec with `kind: nvidia.com/gpu` + `devices`/`Devices` | nvidia | `nil` error |
| NVIDIA device, spec without a top-level `kind` | nvidia | CDI error |
| NVIDIA device, `kind: NVIDIA.COM/GPU` (differently cased) | nvidia | CDI error |
| NVIDIA device, `kind: "  nvidia.com/gpu  "` (whitespace-padded) | nvidia | CDI error |
| NVIDIA device, only `kind: amd.com/gpu` specs | nvidia | CDI error |
| NVIDIA device, only `devices: []` specs | nvidia | CDI error |
| NVIDIA device, `devices` is a mapping (`devices: {foo: bar}`) | nvidia | CDI error |
| NVIDIA device, `devices` is a scalar | nvidia | CDI error |
| NVIDIA device, no search dir exists | nvidia | CDI error |
| NVIDIA device, search dir exists but empty | nvidia | CDI error |
| NVIDIA device, spec file undecodable | nvidia | CDI error |

## Document acceptance

A spec counts as found only when **both** hold:

1. the top-level `kind` value equals `nvidia.com/gpu` **exactly** — byte-for-byte, with no case
   folding and no whitespace trimming, because a runtime resolves CDI kind names literally (a
   document whose kind is `NVIDIA.COM/GPU` or `"  nvidia.com/gpu  "` registers no
   `nvidia.com/gpu` namespace and every GPU container would fail at create time). The CDI
   specification also mandates a top-level `kind`, and a kind-less document cannot be addressed
   by `--device nvidia.com/gpu=...`, so it is not a usable NVIDIA spec even when it lists
   devices;
2. `devices` resolves to an actual, non-empty **sequence** — a mapping or scalar is not a device
   list and is rejected (`devices: {foo: bar}` must not pass as "one device").

Only the length of the list is interpreted; entries are never inspected.

## Invariants

1. Pure file I/O — no `os/exec`, no CGo, no network.
2. Never mutates `opts.Devices`; never rewrites IDs/attributes.
3. `.yml` and `.yaml` and `.json` are treated identically; other extensions are ignored.
4. Candidates are classified by their **resolved mode** (`os.Stat`, so symlink targets are
   followed): anything that is not a regular file is skipped. Directories, sockets and FIFOs
   named `*.yaml|*.yml|*.json` must never be opened, because opening a FIFO read-only blocks
   until a writer appears and worker startup must never hang on CDI discovery.
5. Unreadable or undecodable files are skipped; the scan continues.
