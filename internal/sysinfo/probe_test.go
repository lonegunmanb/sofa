//go:build linux || darwin || windows

package sysinfo

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/shirou/gopsutil/v4/common"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
)

type fakeReader struct {
	numCPU      int
	hostname    string
	hostnameErr error
	totalMem    uint64
	memErr      error
	cpuModel    string
	cpuErr      error
	lookPath    map[string]bool
}

func (f *fakeReader) NumCPU() int { return f.numCPU }

func (f *fakeReader) Hostname() (string, error) { return f.hostname, f.hostnameErr }

func (f *fakeReader) VirtualMemory(context.Context) (uint64, error) { return f.totalMem, f.memErr }

func (f *fakeReader) CPUModel(context.Context) (string, error) { return f.cpuModel, f.cpuErr }

func (f *fakeReader) LookPath(file string) (string, bool) {
	if f.lookPath[file] {
		return "/usr/bin/" + file, true
	}
	return "", false
}

func TestReserveDefaultFormula(t *testing.T) {
	t.Parallel()

	t.Run("64 GiB reserves 1 GiB", func(t *testing.T) {
		t.Parallel()
		info := HostInfo{TotalMilliCPU: 16000, TotalMemoryBytes: 64 << 30}
		cap, err := ComputeCapacity(info, ReserveOptions{})
		if err != nil {
			t.Fatalf("ComputeCapacity: %v", err)
		}
		if got, want := cap.ReserveMemoryBytes, uint64(1<<30); got != want {
			t.Fatalf("reserve = %d, want %d", got, want)
		}
		if got, want := cap.AllocatableMemoryBytes, uint64(63<<30); got != want {
			t.Fatalf("allocatable = %d, want %d", got, want)
		}
	})

	t.Run("4 GiB reserves total/10", func(t *testing.T) {
		t.Parallel()
		const total = uint64(4294967296)
		info := HostInfo{TotalMilliCPU: 4000, TotalMemoryBytes: total}
		cap, err := ComputeCapacity(info, ReserveOptions{})
		if err != nil {
			t.Fatalf("ComputeCapacity: %v", err)
		}
		if got, want := cap.ReserveMemoryBytes, total/10; got != want {
			t.Fatalf("reserve = %d, want %d", got, want)
		}
		if got, want := cap.AllocatableMemoryBytes, total-total/10; got != want {
			t.Fatalf("allocatable = %d, want %d", got, want)
		}
	})
}

func TestReserveExplicitValues(t *testing.T) {
	t.Parallel()

	const total = uint64(16 << 30)

	t.Run("explicit zero memory", func(t *testing.T) {
		t.Parallel()
		cap, err := ComputeCapacity(HostInfo{TotalMilliCPU: 8000, TotalMemoryBytes: total}, ReserveOptions{MemoryReserve: "0"})
		if err != nil {
			t.Fatalf("ComputeCapacity: %v", err)
		}
		if cap.ReserveMemoryBytes != 0 || cap.AllocatableMemoryBytes != total {
			t.Fatalf("reserve/allocatable = %d/%d, want 0/%d", cap.ReserveMemoryBytes, cap.AllocatableMemoryBytes, total)
		}
	})

	for _, tc := range []struct {
		raw  string
		want uint64
	}{
		{"2g", 2 << 30},
		{"512m", 512 << 20},
	} {
		t.Run("explicit "+tc.raw, func(t *testing.T) {
			t.Parallel()
			cap, err := ComputeCapacity(HostInfo{TotalMilliCPU: 8000, TotalMemoryBytes: total}, ReserveOptions{MemoryReserve: tc.raw})
			if err != nil {
				t.Fatalf("ComputeCapacity: %v", err)
			}
			if cap.ReserveMemoryBytes != tc.want {
				t.Fatalf("reserve = %d, want %d", cap.ReserveMemoryBytes, tc.want)
			}
			if got, want := cap.AllocatableMemoryBytes, total-tc.want; got != want {
				t.Fatalf("allocatable = %d, want %d", got, want)
			}
		})
	}

	t.Run("cpu unset is zero", func(t *testing.T) {
		t.Parallel()
		cap, err := ComputeCapacity(HostInfo{TotalMilliCPU: 8000, TotalMemoryBytes: total}, ReserveOptions{})
		if err != nil {
			t.Fatalf("ComputeCapacity: %v", err)
		}
		if cap.ReserveMilliCPU != 0 || cap.AllocatableMilliCPU != 8000 {
			t.Fatalf("cpu reserve/allocatable = %d/%d, want 0/8000", cap.ReserveMilliCPU, cap.AllocatableMilliCPU)
		}
	})

	t.Run("cpu 0.5 is 500 milli", func(t *testing.T) {
		t.Parallel()
		cap, err := ComputeCapacity(HostInfo{TotalMilliCPU: 8000, TotalMemoryBytes: total}, ReserveOptions{CPUReserve: "0.5"})
		if err != nil {
			t.Fatalf("ComputeCapacity: %v", err)
		}
		if cap.ReserveMilliCPU != 500 || cap.AllocatableMilliCPU != 7500 {
			t.Fatalf("cpu reserve/allocatable = %d/%d, want 500/7500", cap.ReserveMilliCPU, cap.AllocatableMilliCPU)
		}
	})

	t.Run("invalid literal", func(t *testing.T) {
		t.Parallel()
		if _, err := ComputeCapacity(HostInfo{TotalMilliCPU: 8000, TotalMemoryBytes: total}, ReserveOptions{MemoryReserve: "abc"}); err == nil {
			t.Fatal("expected error for invalid memory literal")
		}
	})
}

func TestReserveRejectsNonPositiveAllocatable(t *testing.T) {
	t.Parallel()

	info := HostInfo{TotalMilliCPU: 16000, TotalMemoryBytes: 8 << 30}

	for _, tc := range []struct {
		name string
		opts ReserveOptions
	}{
		{"memory equal", ReserveOptions{MemoryReserve: "8g"}},
		{"memory greater", ReserveOptions{MemoryReserve: "9g"}},
		{"cpu equal", ReserveOptions{CPUReserve: "16"}},
		{"cpu greater", ReserveOptions{CPUReserve: "16.5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ComputeCapacity(info, tc.opts); err == nil {
				t.Fatalf("expected error for %+v", tc.opts)
			}
		})
	}
}

func TestProbeBuiltInAttributes(t *testing.T) {
	t.Parallel()

	reader := &fakeReader{
		numCPU:   16,
		hostname: "node-a",
		totalMem: 68719476736,
		cpuModel: "AMD EPYC 7B12",
		lookPath: map[string]bool{"docker": true, "podman": true},
	}
	info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if info.TotalMilliCPU != 16000 {
		t.Fatalf("TotalMilliCPU = %d, want 16000", info.TotalMilliCPU)
	}
	if info.TotalMemoryBytes != 68719476736 {
		t.Fatalf("TotalMemoryBytes = %d", info.TotalMemoryBytes)
	}

	want := map[string]string{
		"os":           runtime.GOOS,
		"arch":         runtime.GOARCH,
		"hostname":     "node-a",
		"cpu.model":    "AMD EPYC 7B12",
		"cpu.cores":    "16",
		"memory.total": strconv.FormatUint(68719476736, 10),
		"runtime":      "docker,podman",
	}
	for k, v := range want {
		if got := info.Attributes[k]; got != v {
			t.Fatalf("attribute %q = %q, want %q", k, got, v)
		}
	}

	withHost, err := Probe(context.Background(), ProbeOptions{Reader: reader, AllowHostSandbox: true})
	if err != nil {
		t.Fatalf("Probe with host sandbox: %v", err)
	}
	if got, want := withHost.Attributes["runtime"], "docker,host,podman"; got != want {
		t.Fatalf("runtime with host = %q, want %q", got, want)
	}

	emptyModel, err := Probe(context.Background(), ProbeOptions{Reader: &fakeReader{
		numCPU:   4,
		hostname: "node-b",
		totalMem: 1 << 30,
	}})
	if err != nil {
		t.Fatalf("Probe without model: %v", err)
	}
	if _, ok := emptyModel.Attributes["cpu.model"]; ok {
		t.Fatal("cpu.model must be omitted when unavailable")
	}
}

func TestProbeOmitsEmptyHostnameAndDetectsNerdctl(t *testing.T) {
	t.Parallel()

	// An empty successful hostname read must omit the key, not emit hostname="".
	emptyHostname, err := Probe(context.Background(), ProbeOptions{Reader: &fakeReader{
		numCPU:   4,
		hostname: "",
		totalMem: 1 << 30,
		cpuModel: "Fake CPU",
	}})
	if err != nil {
		t.Fatalf("Probe with empty hostname: %v", err)
	}
	if got, ok := emptyHostname.Attributes["hostname"]; ok {
		t.Fatalf("hostname must be omitted for a successful empty read, got %q", got)
	}
	if emptyHostname.Attributes["cpu.model"] != "Fake CPU" {
		t.Fatalf("other attributes must survive: %#v", emptyHostname.Attributes)
	}

	// nerdctl is part of the fixed runtime candidate set and must be recognized.
	reader := &fakeReader{
		numCPU:   4,
		hostname: "node-n",
		totalMem: 1 << 30,
		lookPath: map[string]bool{"docker": true, "nerdctl": true, "podman": true},
	}
	info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if got, want := info.Attributes["runtime"], "docker,nerdctl,podman"; got != want {
		t.Fatalf("runtime = %q, want %q", got, want)
	}

	withHost, err := Probe(context.Background(), ProbeOptions{Reader: reader, AllowHostSandbox: true})
	if err != nil {
		t.Fatalf("Probe with host sandbox: %v", err)
	}
	if got, want := withHost.Attributes["runtime"], "docker,host,nerdctl,podman"; got != want {
		t.Fatalf("runtime with host = %q, want %q", got, want)
	}
}

func TestProbeMetaAttributes(t *testing.T) {
	t.Parallel()

	meta, err := ParseMeta([]string{"pool=gpu-ci", "rack=a1"})
	if err != nil {
		t.Fatalf("ParseMeta: %v", err)
	}
	if meta["pool"] != "gpu-ci" || meta["rack"] != "a1" {
		t.Fatalf("meta = %#v", meta)
	}

	info, err := Probe(context.Background(), ProbeOptions{
		Reader: &fakeReader{numCPU: 2, hostname: "n", totalMem: 1 << 30},
		Meta:   meta,
	})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if info.Attributes["meta.pool"] != "gpu-ci" || info.Attributes["meta.rack"] != "a1" {
		t.Fatalf("attributes = %#v", info.Attributes)
	}

	for _, bad := range []string{"", "bogus", "=v", "bad key=v", "a${b}=v"} {
		if _, err := ParseMeta([]string{bad}); err == nil {
			t.Fatalf("ParseMeta(%q) expected error", bad)
		}
	}

	dup, err := ParseMeta([]string{"pool=a", "pool=b"})
	if err != nil {
		t.Fatalf("ParseMeta duplicate: %v", err)
	}
	if dup["pool"] != "b" {
		t.Fatalf("duplicate key = %q, want last-wins %q", dup["pool"], "b")
	}
}

func TestProbeMetaValueEdgeCases(t *testing.T) {
	t.Parallel()

	meta, err := ParseMeta([]string{"empty=", "expr=a=b"})
	if err != nil {
		t.Fatalf("ParseMeta: %v", err)
	}
	emptyValue, ok := meta["empty"]
	if !ok {
		t.Fatal("empty value key must be present after ParseMeta")
	}
	if emptyValue != "" {
		t.Fatalf("empty value = %q, want %q", emptyValue, "")
	}
	if got := meta["expr"]; got != "a=b" {
		t.Fatalf("expr = %q, want literal %q (split on first '=' only)", got, "a=b")
	}

	info, err := Probe(context.Background(), ProbeOptions{
		Reader: &fakeReader{numCPU: 2, hostname: "n", totalMem: 1 << 30},
		Meta:   meta,
	})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	probedEmpty, present := info.Attributes["meta.empty"]
	if !present {
		t.Fatalf("meta.empty must be emitted as a present key, not omitted: %#v", info.Attributes)
	}
	if probedEmpty != "" {
		t.Fatalf("meta.empty = %q, want empty string", probedEmpty)
	}
	if got := info.Attributes["meta.expr"]; got != "a=b" {
		t.Fatalf("meta.expr = %q, want %q", got, "a=b")
	}
}

func TestProbeSoftFailuresOmitKeysAndWarn(t *testing.T) {
	t.Parallel()

	reader := &fakeReader{
		numCPU:      0,
		hostnameErr: errors.New("hostname unavailable"),
		totalMem:    8 << 30,
		cpuErr:      errors.New("cpuinfo unavailable"),
	}
	info, err := Probe(context.Background(), ProbeOptions{
		Reader: reader,
		Meta:   map[string]string{"pool": "gpu-ci"},
	})
	if err != nil {
		t.Fatalf("soft failures must not fail the probe: %v", err)
	}
	if info.Attributes["os"] != runtime.GOOS || info.Attributes["arch"] != runtime.GOARCH {
		t.Fatalf("os/arch must always be present: %#v", info.Attributes)
	}
	if got := info.Attributes["memory.total"]; got != strconv.FormatUint(8<<30, 10) {
		t.Fatalf("memory.total = %q, want the working reader total", got)
	}
	if got := info.Attributes["meta.pool"]; got != "gpu-ci" {
		t.Fatalf("meta.pool = %q, want %q", got, "gpu-ci")
	}
	for _, omitted := range []string{"hostname", "cpu.model", "cpu.cores", "runtime"} {
		if _, ok := info.Attributes[omitted]; ok {
			t.Fatalf("attribute %q must be omitted when unavailable: %#v", omitted, info.Attributes)
		}
	}
	if info.TotalMilliCPU != 0 {
		t.Fatalf("TotalMilliCPU = %d, want 0 for an unavailable count", info.TotalMilliCPU)
	}
	var sawHostname, sawModel bool
	for _, warning := range info.Warnings {
		if strings.Contains(warning, "hostname") {
			sawHostname = true
		}
		if strings.Contains(warning, "cpu model") {
			sawModel = true
		}
	}
	if !sawHostname || !sawModel {
		t.Fatalf("Warnings must record hostname and cpu model failures, got %#v", info.Warnings)
	}
}

func TestProbeDegradesWhenReaderFails(t *testing.T) {
	t.Parallel()

	reader := &fakeReader{
		numCPU:   8,
		hostname: "degraded",
		memErr:   errors.New("meminfo unavailable"),
		cpuModel: "Generic CPU",
	}
	info, err := Probe(context.Background(), ProbeOptions{Reader: reader, Meta: map[string]string{"pool": "gpu-ci"}})
	if err == nil {
		t.Fatal("expected a warning error from the failing memory reader")
	}
	if info.Attributes["os"] == "" || info.Attributes["arch"] == "" {
		t.Fatalf("os/arch must survive: %#v", info.Attributes)
	}
	if info.Attributes["hostname"] != "degraded" {
		t.Fatalf("hostname = %q", info.Attributes["hostname"])
	}
	if info.Attributes["meta.pool"] != "gpu-ci" {
		t.Fatalf("meta.pool = %q", info.Attributes["meta.pool"])
	}
	if _, ok := info.Attributes["memory.total"]; ok {
		t.Fatal("memory.total must be omitted when the reader fails")
	}
	if info.TotalMemoryBytes != 0 {
		t.Fatalf("TotalMemoryBytes = %d, want 0", info.TotalMemoryBytes)
	}
}

func TestProbeOmitsZeroMemoryTotal(t *testing.T) {
	t.Parallel()

	info, err := Probe(context.Background(), ProbeOptions{Reader: &fakeReader{
		numCPU:   4,
		hostname: "zero-mem",
		totalMem: 0,
		cpuModel: "Fake CPU",
	}})
	if err == nil {
		t.Fatal("expected a warning error for a zero memory total")
	}
	if _, ok := info.Attributes["memory.total"]; ok {
		t.Fatalf("memory.total must be omitted for a zero total: %#v", info.Attributes)
	}
	if info.TotalMemoryBytes != 0 {
		t.Fatalf("TotalMemoryBytes = %d, want 0", info.TotalMemoryBytes)
	}
	if info.Attributes["hostname"] != "zero-mem" || info.Attributes["cpu.cores"] != "4" {
		t.Fatalf("readable attributes must survive: %#v", info.Attributes)
	}
}

func TestNormalizeCPUModel(t *testing.T) {
	t.Parallel()

	if got, want := normalizeCPUModel("  AMD EPYC 7B12  \x00"), "AMD EPYC 7B12"; got != want {
		t.Fatalf("normalizeCPUModel = %q, want %q", got, want)
	}
	if got := normalizeCPUModel("   "); got != "" {
		t.Fatalf("blank model = %q, want empty", got)
	}
}

func TestValidateReserveLiterals(t *testing.T) {
	t.Parallel()

	if err := ValidateReserveLiterals(ReserveOptions{MemoryReserve: "2g", CPUReserve: "0.5"}); err != nil {
		t.Fatalf("valid literals rejected: %v", err)
	}
	if err := ValidateReserveLiterals(ReserveOptions{MemoryReserve: "abc"}); err == nil {
		t.Fatal("expected invalid memory literal error")
	}
	if err := ValidateReserveLiterals(ReserveOptions{CPUReserve: "-1"}); err == nil {
		t.Fatal("expected invalid cpu literal error")
	}

	if err := ValidateCPUReserve(16000, "16"); err == nil {
		t.Fatal("cpu reserve equal to total must be rejected")
	}
	if err := ValidateCPUReserve(16000, "0.5"); err != nil {
		t.Fatalf("valid cpu reserve rejected: %v", err)
	}
}

type ctxProbeKey struct{}

func TestDefaultHostReaderUsesGopsutilVirtualMemory(t *testing.T) {
	t.Parallel()

	reader := defaultHostReader{virtualMemory: func(context.Context) (*mem.VirtualMemoryStat, error) {
		return &mem.VirtualMemoryStat{Total: 68719476736}, nil
	}}

	total, err := reader.VirtualMemory(context.Background())
	if err != nil {
		t.Fatalf("VirtualMemory: %v", err)
	}
	if total != 68719476736 {
		t.Fatalf("VirtualMemory = %d, want 68719476736", total)
	}
}

func TestDefaultHostReaderUsesGopsutilCPUModel(t *testing.T) {
	t.Parallel()

	t.Run("first non-empty trimmed model wins", func(t *testing.T) {
		t.Parallel()
		reader := defaultHostReader{cpuInfo: func(context.Context) ([]cpu.InfoStat, error) {
			return []cpu.InfoStat{{ModelName: "AMD EPYC 7B12  "}, {ModelName: "ignored"}}, nil
		}}

		model, err := reader.CPUModel(context.Background())
		if err != nil {
			t.Fatalf("CPUModel: %v", err)
		}
		if want := "AMD EPYC 7B12"; model != want {
			t.Fatalf("CPUModel = %q, want %q", model, want)
		}
	})

	t.Run("empty slice yields empty model and nil error", func(t *testing.T) {
		t.Parallel()
		reader := defaultHostReader{cpuInfo: func(context.Context) ([]cpu.InfoStat, error) {
			return nil, nil
		}}

		model, err := reader.CPUModel(context.Background())
		if err != nil {
			t.Fatalf("CPUModel on empty infos: %v", err)
		}
		if model != "" {
			t.Fatalf("CPUModel = %q, want empty", model)
		}
	})

	t.Run("seam error is surfaced", func(t *testing.T) {
		t.Parallel()
		cause := errors.New("cpuinfo unavailable")
		reader := defaultHostReader{cpuInfo: func(context.Context) ([]cpu.InfoStat, error) {
			return nil, cause
		}}

		model, err := reader.CPUModel(context.Background())
		if model != "" {
			t.Fatalf("CPUModel on error = %q, want empty", model)
		}
		if err == nil {
			t.Fatal("expected an error from a failing cpu info seam")
		}
		if !errors.Is(err, cause) {
			t.Fatalf("error %v does not wrap the upstream failure %v", err, cause)
		}
	})
}

func TestDefaultHostReaderPropagatesReaderErrors(t *testing.T) {
	t.Parallel()

	t.Run("error is wrapped and total is zero", func(t *testing.T) {
		t.Parallel()
		cause := errors.New("boom")
		reader := defaultHostReader{virtualMemory: func(context.Context) (*mem.VirtualMemoryStat, error) {
			return nil, cause
		}}

		total, err := reader.VirtualMemory(context.Background())
		if total != 0 {
			t.Fatalf("VirtualMemory total = %d, want 0 on error", total)
		}
		if err == nil {
			t.Fatal("expected an error from a failing memory seam")
		}
		if !errors.Is(err, cause) {
			t.Fatalf("error %v does not wrap the upstream failure %v", err, cause)
		}
	})

	t.Run("nil stat without error is an error, not a panic", func(t *testing.T) {
		t.Parallel()
		reader := defaultHostReader{virtualMemory: func(context.Context) (*mem.VirtualMemoryStat, error) {
			return nil, nil
		}}

		total, err := reader.VirtualMemory(context.Background())
		if total != 0 {
			t.Fatalf("VirtualMemory total = %d, want 0", total)
		}
		if err == nil {
			t.Fatal("expected an error for a nil memory stat")
		}
	})
}

func TestDefaultHostReaderContextForwarded(t *testing.T) {
	t.Parallel()

	wantCtx := context.WithValue(context.Background(), ctxProbeKey{}, "forwarded")

	var seenMem, seenCPU context.Context
	reader := defaultHostReader{
		virtualMemory: func(ctx context.Context) (*mem.VirtualMemoryStat, error) {
			seenMem = ctx
			return &mem.VirtualMemoryStat{Total: 1 << 30}, nil
		},
		cpuInfo: func(ctx context.Context) ([]cpu.InfoStat, error) {
			seenCPU = ctx
			return []cpu.InfoStat{{ModelName: "CPU"}}, nil
		},
	}

	if _, err := reader.VirtualMemory(wantCtx); err != nil {
		t.Fatalf("VirtualMemory: %v", err)
	}
	if _, err := reader.CPUModel(wantCtx); err != nil {
		t.Fatalf("CPUModel: %v", err)
	}

	if seenMem != wantCtx {
		t.Fatal("VirtualMemory did not forward the caller context")
	}
	if seenCPU != wantCtx {
		t.Fatal("CPUModel did not forward the caller context")
	}
	if got, ok := seenMem.Value(ctxProbeKey{}).(string); !ok || got != "forwarded" {
		t.Fatalf("context value lost: %#v", seenMem.Value(ctxProbeKey{}))
	}
}

func TestProbeWithDefaultReaderOnRealHost(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skipf("host probing is only implemented on linux/darwin/windows, running %s", runtime.GOOS)
	}

	info, err := Probe(context.Background(), ProbeOptions{})
	if err != nil {
		t.Fatalf("Probe with the default gopsutil reader: %v", err)
	}
	if info.TotalMemoryBytes == 0 {
		t.Fatal("TotalMemoryBytes must be positive on a supported host")
	}
	if info.Attributes["cpu.cores"] == "" {
		t.Fatalf("cpu.cores must be present: %#v", info.Attributes)
	}
	parsed, err := strconv.ParseUint(info.Attributes["memory.total"], 10, 64)
	if err != nil {
		t.Fatalf("memory.total %q is not a byte count: %v", info.Attributes["memory.total"], err)
	}
	if parsed != info.TotalMemoryBytes {
		t.Fatalf("memory.total = %d, TotalMemoryBytes = %d", parsed, info.TotalMemoryBytes)
	}
}

func TestDefaultHostReaderRejectsCanceledContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	reader := defaultHostReader{
		virtualMemory: func(context.Context) (*mem.VirtualMemoryStat, error) {
			t.Fatal("the memory seam must not run for a canceled context")
			return nil, nil
		},
		cpuInfo: func(context.Context) ([]cpu.InfoStat, error) {
			t.Fatal("the cpu seam must not run for a canceled context")
			return nil, nil
		},
	}

	total, err := reader.VirtualMemory(ctx)
	if total != 0 {
		t.Fatalf("VirtualMemory = %d, want 0 for a canceled context", total)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("VirtualMemory error = %v, want context.Canceled", err)
	}

	model, err := reader.CPUModel(ctx)
	if model != "" {
		t.Fatalf("CPUModel = %q, want empty for a canceled context", model)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CPUModel error = %v, want context.Canceled", err)
	}
}

func TestProbeWithDefaultReaderCanceledContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	info, err := Probe(ctx, ProbeOptions{})
	if err == nil {
		t.Fatal("expected a memory warning error for a canceled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Probe error = %v, want context.Canceled", err)
	}
	if _, ok := info.Attributes["memory.total"]; ok {
		t.Fatalf("memory.total must be omitted for a canceled context: %#v", info.Attributes)
	}
	if _, ok := info.Attributes["cpu.model"]; ok {
		t.Fatalf("cpu.model must be omitted for a canceled context: %#v", info.Attributes)
	}
	var sawModelWarning bool
	for _, warning := range info.Warnings {
		if strings.Contains(warning, "cpu model") {
			sawModelWarning = true
		}
	}
	if !sawModelWarning {
		t.Fatalf("Warnings must record the canceled cpu model read, got %#v", info.Warnings)
	}
}

func TestDefaultHostReaderUnsupportedGOOS(t *testing.T) {
	t.Parallel()

	for _, goos := range []string{"freebsd", "plan9", "netbsd", "openbsd", "solaris", "aix"} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			reader := defaultHostReader{hostGOOS: func() string { return goos }}

			total, err := reader.VirtualMemory(context.Background())
			if total != 0 {
				t.Fatalf("VirtualMemory = %d, want 0 on %s", total, goos)
			}
			if err == nil || !strings.Contains(err.Error(), "memory probing unsupported on "+goos) {
				t.Fatalf("VirtualMemory error = %v, want the unsupported-platform degradation", err)
			}

			model, err := reader.CPUModel(context.Background())
			if err != nil {
				t.Fatalf("CPUModel on %s must not warn, got %v", goos, err)
			}
			if model != "" {
				t.Fatalf("CPUModel = %q, want empty on %s", model, goos)
			}
		})
	}
}

func TestDefaultHostReaderIgnoresInheritedHostProc(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("HOST_PROC only redirects the Linux procfs backend, running %s", runtime.GOOS)
	}
	t.Setenv("HOST_PROC", "/proc/self")

	reader := defaultHostReader{}
	total, err := reader.VirtualMemory(context.Background())
	if err != nil {
		t.Fatalf("VirtualMemory must pin /proc and ignore HOST_PROC: %v", err)
	}
	if total == 0 {
		t.Fatal("VirtualMemory must report the host total despite HOST_PROC=/proc/self")
	}

	info, err := Probe(context.Background(), ProbeOptions{})
	if err != nil {
		t.Fatalf("Probe must survive an inherited HOST_PROC override: %v", err)
	}
	if info.Attributes["memory.total"] == "" {
		t.Fatalf("memory.total must be present despite HOST_PROC: %#v", info.Attributes)
	}
	if info.Attributes["cpu.cores"] == "" {
		t.Fatalf("cpu.cores must be present despite HOST_PROC: %#v", info.Attributes)
	}
}

func TestDefaultHostReaderCPUModeSelectionSkipsBlanks(t *testing.T) {
	t.Parallel()

	t.Run("whitespace and NUL leading models are skipped", func(t *testing.T) {
		t.Parallel()
		reader := defaultHostReader{cpuInfo: func(context.Context) ([]cpu.InfoStat, error) {
			return []cpu.InfoStat{
				{ModelName: "   "},
				{ModelName: "\x00"},
				{ModelName: "  \x00\x00  "},
				{ModelName: "AMD EPYC 7B12  \x00"},
				{ModelName: "ignored"},
			}, nil
		}}

		model, err := reader.CPUModel(context.Background())
		if err != nil {
			t.Fatalf("CPUModel: %v", err)
		}
		if want := "AMD EPYC 7B12"; model != want {
			t.Fatalf("CPUModel = %q, want %q", model, want)
		}
	})

	t.Run("all-blank non-empty slice yields empty model and nil error", func(t *testing.T) {
		t.Parallel()
		reader := defaultHostReader{cpuInfo: func(context.Context) ([]cpu.InfoStat, error) {
			return []cpu.InfoStat{{ModelName: "  "}, {ModelName: ""}, {ModelName: "\x00\x00"}}, nil
		}}

		model, err := reader.CPUModel(context.Background())
		if err != nil {
			t.Fatalf("CPUModel on all-blank infos: %v", err)
		}
		if model != "" {
			t.Fatalf("CPUModel = %q, want empty", model)
		}
	})
}

func TestProbeOmitsBlankCPUModelWithoutWarning(t *testing.T) {
	t.Parallel()

	reader := defaultHostReader{
		virtualMemory: func(context.Context) (*mem.VirtualMemoryStat, error) {
			return &mem.VirtualMemoryStat{Total: 1 << 30}, nil
		},
		cpuInfo: func(context.Context) ([]cpu.InfoStat, error) {
			return []cpu.InfoStat{{ModelName: " "}, {ModelName: "\x00"}, {ModelName: ""}}, nil
		},
	}

	info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if _, ok := info.Attributes["cpu.model"]; ok {
		t.Fatalf("cpu.model must be omitted for all-blank infos: %#v", info.Attributes)
	}
	for _, warning := range info.Warnings {
		if strings.Contains(warning, "cpu model") {
			t.Fatalf("a successfully returned blank model must not warn, got %#v", info.Warnings)
		}
	}
}

func TestProbeWarnsAndOmitsModelOnCPUInfoError(t *testing.T) {
	t.Parallel()

	reader := defaultHostReader{
		virtualMemory: func(context.Context) (*mem.VirtualMemoryStat, error) {
			return &mem.VirtualMemoryStat{Total: 1 << 30}, nil
		},
		cpuInfo: func(context.Context) ([]cpu.InfoStat, error) {
			return nil, errors.New("registry value read failed")
		},
	}

	info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
	if err != nil {
		t.Fatalf("a cpu-model failure must stay a warning: %v", err)
	}
	if _, ok := info.Attributes["cpu.model"]; ok {
		t.Fatalf("cpu.model must be omitted when the backend errors: %#v", info.Attributes)
	}
	var sawModelWarning bool
	for _, warning := range info.Warnings {
		if strings.Contains(warning, "cpu model") && strings.Contains(warning, "registry value read failed") {
			sawModelWarning = true
		}
	}
	if !sawModelWarning {
		t.Fatalf("Warnings must surface the upstream cpu info error, got %#v", info.Warnings)
	}
}

// TestPinnedHostRootsPreservesCallerContext documents how the fixed procfs pin and caller
// context forwarding coexist: the pin is a derived child context, so caller values,
// deadlines and cancellation all keep propagating to the gopsutil backend.
func TestPinnedHostRootsPreservesCallerContext(t *testing.T) {
	// No HOST_PROC override here: t.Setenv is incompatible with t.Parallel, and the
	// override-proof behavior is covered by TestDefaultHostReaderIgnoresInheritedHostProc.
	parent := context.WithValue(context.Background(), ctxProbeKey{}, "forwarded")
	pinned := pinnedHostRoots(parent)

	if got, ok := pinned.Value(ctxProbeKey{}).(string); !ok || got != "forwarded" {
		t.Fatalf("pinning dropped the caller context value: %#v", pinned.Value(ctxProbeKey{}))
	}
	env, ok := pinned.Value(common.EnvKey).(common.EnvMap)
	if !ok {
		t.Fatalf("pinned context must carry a common.EnvMap, got %#v", pinned.Value(common.EnvKey))
	}
	if got := env[common.HostProcEnvKey]; got != "/proc" {
		t.Fatalf("pinned HostProc = %q, want /proc", got)
	}
	if got := env[common.HostSysEnvKey]; got != "/sys" {
		t.Fatalf("pinned HostSys = %q, want /sys", got)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := pinnedHostRoots(canceled).Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("pinning dropped parent cancellation: %v", err)
	}
}

// ipReaderFake is a HostReader that also implements the optional IPReader, recording how often
// the probe consulted it.
type ipReaderFake struct {
	fakeReader
	ip    string
	ipErr error
	calls int
}

func (f *ipReaderFake) IPAddress() (string, error) {
	f.calls++
	return f.ip, f.ipErr
}

func newIPReaderFake(ip string) *ipReaderFake {
	return &ipReaderFake{
		fakeReader: fakeReader{numCPU: 4, hostname: "node-ip", totalMem: 1 << 30, cpuModel: "Fake CPU"},
		ip:         ip,
	}
}

func TestProbe_AdvertiseIPOverridesAutoDetection(t *testing.T) {
	t.Parallel()

	for _, advertise := range []string{"10.20.30.40", "fd00::1"} {
		reader := newIPReaderFake("192.0.2.7")
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader, AdvertiseIP: advertise})
		if err != nil {
			t.Fatalf("Probe(%q): %v", advertise, err)
		}
		if got := info.Attributes["ip"]; got != advertise {
			t.Fatalf("ip = %q, want the advertised %q", got, advertise)
		}
		if reader.calls != 0 {
			t.Fatalf("IPAddress() called %d times, want 0 when an explicit IP is configured", reader.calls)
		}
		for _, warning := range info.Warnings {
			if strings.HasPrefix(warning, "ip:") {
				t.Fatalf("unexpected ip warning with a valid advertised IP: %q", warning)
			}
		}
	}
}

func TestProbe_InvalidAdvertiseIPWarnsAndOmitsIP(t *testing.T) {
	t.Parallel()

	reader := newIPReaderFake("192.0.2.7")
	info, err := Probe(context.Background(), ProbeOptions{Reader: reader, AdvertiseIP: "not-an-ip"})
	if err != nil {
		t.Fatalf("Probe must tolerate an invalid advertised IP, got %v", err)
	}
	if got, ok := info.Attributes["ip"]; ok {
		t.Fatalf("ip must be omitted for an invalid advertised IP, got %q", got)
	}
	if reader.calls != 0 {
		t.Fatalf("IPAddress() called %d times, want 0 for an explicit (even invalid) IP", reader.calls)
	}
	found := false
	for _, warning := range info.Warnings {
		if strings.HasPrefix(warning, "ip:") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings %#v must contain an ip: entry", info.Warnings)
	}
}

func TestProbe_UsesIPReaderWhenAdvertiseIPUnset(t *testing.T) {
	t.Parallel()

	t.Run("detected", func(t *testing.T) {
		t.Parallel()
		reader := newIPReaderFake("192.0.2.7")
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if got := info.Attributes["ip"]; got != "192.0.2.7" {
			t.Fatalf("ip = %q, want %q", got, "192.0.2.7")
		}
		if reader.calls != 1 {
			t.Fatalf("IPAddress() called %d times, want 1", reader.calls)
		}
	})

	t.Run("reader error warns", func(t *testing.T) {
		t.Parallel()
		reader := newIPReaderFake("")
		reader.ipErr = errors.New("no non-loopback host IP found")
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
		if err != nil {
			t.Fatalf("Probe must tolerate a detection failure, got %v", err)
		}
		if _, ok := info.Attributes["ip"]; ok {
			t.Fatal("ip must be omitted when detection fails")
		}
		var match string
		for _, warning := range info.Warnings {
			if strings.HasPrefix(warning, "ip:") {
				match = warning
			}
		}
		if match == "" {
			t.Fatalf("warnings %#v must contain an ip: entry", info.Warnings)
		}
		if !strings.Contains(match, "no non-loopback host IP found") {
			t.Fatalf("warning %q must carry the reader failure", match)
		}
	})

	t.Run("blank result omits key", func(t *testing.T) {
		t.Parallel()
		reader := newIPReaderFake("   ")
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if _, ok := info.Attributes["ip"]; ok {
			t.Fatal("a blank detected IP must omit the key")
		}
		for _, warning := range info.Warnings {
			if strings.HasPrefix(warning, "ip:") {
				t.Fatalf("a blank detection is not an error, got warning %q", warning)
			}
		}
	})

	t.Run("mapped ipv4 is canonicalized", func(t *testing.T) {
		t.Parallel()
		reader := newIPReaderFake("::ffff:10.0.0.7")
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if got := info.Attributes["ip"]; got != "10.0.0.7" {
			t.Fatalf("ip = %q, want the unmapped %q", got, "10.0.0.7")
		}
		for _, warning := range info.Warnings {
			if strings.HasPrefix(warning, "ip:") {
				t.Fatalf("a mapped IPv4 is valid, got warning %q", warning)
			}
		}
	})

	t.Run("invalid reader output warns and omits key", func(t *testing.T) {
		t.Parallel()
		reader := newIPReaderFake("not-an-ip")
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
		if err != nil {
			t.Fatalf("Probe must tolerate an invalid detected IP, got %v", err)
		}
		if got, ok := info.Attributes["ip"]; ok {
			t.Fatalf("ip must be omitted for invalid reader output, got %q", got)
		}
		found := false
		for _, warning := range info.Warnings {
			if strings.HasPrefix(warning, "ip:") {
				found = true
			}
		}
		if !found {
			t.Fatalf("warnings %#v must contain an ip: entry for invalid reader output", info.Warnings)
		}
	})
}

func TestProbe_NoIPAttributeWithoutIPReader(t *testing.T) {
	t.Parallel()

	// Injected fakes must never trigger real host detection.
	info, err := Probe(context.Background(), ProbeOptions{Reader: &fakeReader{
		numCPU:   4,
		hostname: "node-plain",
		totalMem: 1 << 30,
		cpuModel: "Fake CPU",
	}})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if got, ok := info.Attributes["ip"]; ok {
		t.Fatalf("ip must be omitted for a plain HostReader, got %q", got)
	}
	for _, warning := range info.Warnings {
		if strings.HasPrefix(warning, "ip:") {
			t.Fatalf("a plain HostReader must not produce an ip warning, got %q", warning)
		}
	}
}

func TestProbe_BlankAdvertiseIPFallsBackToReader(t *testing.T) {
	t.Parallel()

	reader := newIPReaderFake("192.0.2.9")
	info, err := Probe(context.Background(), ProbeOptions{Reader: reader, AdvertiseIP: "   "})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if got := info.Attributes["ip"]; got != "192.0.2.9" {
		t.Fatalf("ip = %q, want the detected %q", got, "192.0.2.9")
	}
	if reader.calls != 1 {
		t.Fatalf("IPAddress() called %d times, want 1", reader.calls)
	}
}
