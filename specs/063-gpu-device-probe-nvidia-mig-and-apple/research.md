# Research: Slice 063

## Zero-CGo process isolation

**Decision**: all external probing goes through an injected `GPUCommandRunner`
(`LookPath` + `CombinedOutput`). The production default is a thin `os/exec` adapter; unit
tests inject a fake returning canned output, so no test ever spawns a real binary and the
package keeps `CGO_ENABLED=0` with no `go-nvml`/`gopsutil` import.

This mirrors slice `062`'s `HostReader` injection: the boundary that touches the OS sits
behind an interface defined at the consumer (this package), and behaviour is verified with
deterministic fixtures.

## `nvidia-smi` sample fixtures used

Physical query:

```
nvidia-smi --query-gpu=index,uuid,name,memory.total,mig.mode.current --format=csv,noheader,nounits
```

Homogeneous (2× RTX 4090):

```
0, GPU-11111111-1111-1111-1111-111111111111, NVIDIA GeForce RTX 4090, 24564, Disabled
1, GPU-22222222-2222-2222-2222-222222222222, NVIDIA GeForce RTX 4090, 24564, Disabled
```

Heterogeneous (A100 + L4):

```
0, GPU-aaaaaaaa-..., NVIDIA A100-SXM4-80GB, 81920, Disabled
1, GPU-bbbbbbbb-..., NVIDIA L4, 23034, Disabled
```

MIG-enabled A100 (`nvidia-smi -L`):

```
GPU 0: NVIDIA A100-SXM4-80GB (UUID: GPU-aaaaaaaa-...)
  MIG 1g.10gb     Device  0: (UUID: MIG-11111111-...)
  MIG 1g.10gb     Device  1: (UUID: MIG-22222222-...)
  MIG 1g.10gb     Device  2: (UUID: MIG-33333333-...)
  MIG 3g.40gb     Device  3: (UUID: MIG-44444444-...)
```

Unhealthy card: the `name`/`memory.total` field carries `Unknown Error` or `ERR!` (some
drivers return `[N/A]`/`N/A`).

## MIG memory conversion decision

A MIG profile token is `<compute>g.<memory><unit>` (optionally with a `1c.` compute prefix,
e.g. `1c.3g.20gb`). The **last** dot-separated segment is the memory slice, parsed as
`<n>gb` (GiB, `1024^3`) or `<n>mb` (MiB, `1024^2`); everything before it is the compute
slice and is ignored for the `memory` attribute. So `1g.10gb` ⇒ `10 * 1024^3 =
10737418240`, `3g.40gb` ⇒ `40 * 1024^3 = 42949672960`, `7g.80gb` ⇒ `80 GiB`. This avoids
guessing the compute dimension while matching `nvidia-smi`'s own profile naming.

Physical `memory.total` comes from `--query-gpu` in **MiB** (because of `nounits`); it is
converted to bytes as `n * 1024 * 1024`, so 24564 MiB ⇒ `25757220864`.

## Aggregation & ordering

Groups are keyed by `(Model, MemoryBytes, IsMIG)` and appended in first-seen order using an
ordered key slice + index map, so map iteration can never reorder output. Instances within a
group preserve probe order. MIG children are grouped by the parent model + profile bytes.

## Ignored IDs

`IgnoredGPUIDs` entries are trimmed and lower-cased once into a set. Matching is
case-insensitive against the raw UUID. A MIG-enabled parent UUID in the set causes every child
under that parent header to be skipped. The parent card is never emitted regardless.

## macOS

`system_profiler SPDisplaysDataType -json` yields
`{"SPDisplaysDataType":[{"sppci_model":"Apple M4 Max", ...}]}`; memory comes from
`sysctl -n hw.memsize`. The gate (`darwin/arm64` + `AllowHostSandbox`) is evaluated before
any `LookPath`, so a non-qualifying host performs zero probes. Missing/failing tools or an
unparsable model degrade to `nil, nil` — never a fabricated device.

## Partial command output (QC-001 repair)

`CombinedOutput` returns `(stdout+stderr, err)`; when `nvidia-smi` fails partway it has
usually already printed the rows it could read. The first implementation returned
`nil, err` from the `--query-gpu` branch before parsing, discarding those rows — a real
violation of the degradation contract. The probe now parses unconditionally and folds the
command error in with `errors.Join`:

- `--query-gpu` fails after rows were printed ⇒ groups kept, `err != nil`.
- `--query-gpu` fails with no usable row ⇒ `nil` groups, `err != nil`.
- `-L` fails ⇒ non-MIG groups kept, MIG-enabled parents still never emitted, `err != nil`.
- `-L` fails *after* printing a valid MIG child ⇒ that child is kept, the parent stays
  excluded, and the listing error is joined with any earlier `--query-gpu` error.
- A later step joins the earlier error instead of replacing it, so no degradation signal is
  lost.

Pinned by `TestProbeNVIDIAPartialQueryFailurePreservesGroups`,
`TestProbeNVIDIAPartialQueryFailureMIGParentStaysNonAllocatable`,
`TestProbeNVIDIATotalQueryFailureReturnsError`,
`TestProbeNVIDIAMIGListFailureKeepsParsedGroups` (parent/child `-L` bytes **plus** a list
error), and `TestProbeNVIDIABothQueryAndListFailureJoinErrors`. Fixture for the partial query
case is a single RTX 4090 row (`24564 MiB ⇒ 25757220864`) returned together with a non-nil
`err`; the partial listing case returns a `MIG 1g.10gb … (UUID: MIG-…)` child line with a
non-nil `err`.

> Correction (QC-002): an earlier draft of this note claimed a failing NVIDIA command "never
> short-circuits before parsing". That was over-broad — only the `--query-gpu` branch had been
> repaired at that point, while `-L` still returned before `parseNVIDIAMIG`. Both branches now
> parse first and join errors afterwards.

## Bounded startup probe (QC-003 repair)

`probeHostDevices` derives `context.WithTimeout(ctx, gpuProbeTimeout)` (package-level
`gpuProbeTimeout = 10 * time.Second`) instead of handing the raw command context to the probe.
Deriving from the caller context keeps interrupt cancellation immediate, and the production
`exec.CommandContext` runner kills a wedged `nvidia-smi` at the deadline. Because the probe
already returns parsed groups alongside its error, partial devices survive the deadline. Pinned
by `TestWorkerDegradesWhenGPUProbeHangs` and `TestDevServerDegradesWhenGPUProbeHangs`, whose fake
probe blocks on `<-ctx.Done()`, then returns one parsed group plus `ctx.Err()`; both commands
still reach `errDaemonCaptureStop` with a warning on stderr.

## Failure and format coverage (QC-004)

Fixture-only additions, no production change:

- `TestProbeAppleGPUDegradesSilently` — missing `system_profiler`, missing `sysctl`,
  failing `system_profiler`, failing `sysctl`, empty `SPDisplaysDataType`, whitespace-only
  `sppci_model`, unparsable profiler JSON, unparsable `hw.memsize`, zero `hw.memsize`. Every
  case asserts `nil, nil`: platform degradation never fabricates a device.
- `TestProbeNVIDIAUnhealthyValueTable` — all four sentinels (`Unknown Error`, `ERR!`, `[N/A]`,
  `N/A`) retained with `Healthy=false` and `HealthDesc` equal to the raw value.
- `TestProbeNVIDIAPhysicalQuotedModelName` — `"NVIDIA A100-SXM4, 80GB"` is unquoted to
  `NVIDIA A100-SXM4, 80GB` and the trailing fields stay aligned (`81920 MiB ⇒ 85899345920`).
- `TestProbeNVIDIAMIGProfileMemory` — `1g.10gb`, `3g.40gb`, `7g.80gb`, `1g.5gb`, `1g.512mb`,
  `4g.2048mb` map to exact bytes; malformed profiles (`1g`, `unknown`) report `ok=false`.
  GiB = 1024³, MiB = 1024², so `1g.512mb ⇒ 536870912`.
- `TestProbeNVIDIAMIGInstancesReplaceParent` now asserts the exact blueprint layout instead of
  counts and a memory set: two groups in first-seen order, three `10737418240` instances with
  the ordered `MIG-1111…/MIG-2222…/MIG-3333…` UUIDs, then one `42949672960` instance
  (`MIG-4444…`), with the parent `GPU-…` UUID absent everywhere.

## Combined CLI degradation and server forwarding (QC-005)

`TestWorkerDegradesWhenGPUAndMemoryProbesBothFail` pairs a failing `cliFakeReader`
(`memErr`) with a GPU probe returning one parsed group plus an error. It asserts both messages
appear on stderr — pinning `joinCapacityWarnings` so neither warning overwrites the other —
that capacity stays zero/unknown while `cpu.cores`, `cpu.model` and `meta.*` survive, and that
the partially parsed device group still reaches `daemon.Options.Devices`.
`TestServerDevRegistrationCarriesDeviceGroups` now passes a mixed
`--ignored-gpu-ids GPU-GPU-1,GPU-GPU-2` plus a repeated `--ignored-gpu-ids GPU-GPU-3` and
asserts the flattened list reaches `GPUProbeOptions.IgnoredGPUIDs` with
`AllowHostSandbox == false`, while devices still land in the dev worker options.
`TestServerWithoutDevNeverProbesGPUs` drives a control-plane-only `server` (unparsable sidecar
address fails fast after the `--dev` branch) and asserts the GPU probe is never invoked.

## Registration seam

`RegisterProcessReq.Devices` / `ProcessRecord.Devices` are additive (`omitempty`). The clone
helper copies the outer slice, every `Attributes` map, and every `Instances` slice so a caller
mutating its request after `RegisterProcess` cannot alias persisted state. The daemon forwards
`opts.Devices` in both register literals; the CLI owns probing and the warning-vs-fatal policy.

## Deferred to slice 064

CDI startup validation, `--disable-gpu`, and the 30 s heartbeat GPU health refresh are
explicitly out of scope here; this slice only registers a static device snapshot.