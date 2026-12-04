package sysinfo

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"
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
