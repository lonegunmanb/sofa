package sysinfo

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"
)

// virtFileInfo is the synthetic fs.FileInfo used by the injectable stat seam.
type virtFileInfo struct {
	name string
	mode fs.FileMode
}

func (f virtFileInfo) Name() string       { return f.name }
func (f virtFileInfo) Size() int64        { return 0 }
func (f virtFileInfo) Mode() fs.FileMode  { return f.mode }
func (f virtFileInfo) ModTime() time.Time { return time.Time{} }
func (f virtFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f virtFileInfo) Sys() any           { return nil }

// virtFS builds the three injectable seams probeLinuxContainerVM needs.
func virtFS(files map[string]fs.FileMode, contents map[string]string, bins map[string]bool) (
	func(string) (fs.FileInfo, error),
	func(string) ([]byte, error),
	func(string) (string, bool),
) {
	statFn := func(path string) (fs.FileInfo, error) {
		mode, ok := files[path]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return virtFileInfo{name: path, mode: mode}, nil
	}
	readFileFn := func(path string) ([]byte, error) {
		content, ok := contents[path]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return []byte(content), nil
	}
	lookPathFn := func(file string) (string, bool) {
		if bins[file] {
			return "/usr/bin/" + file, true
		}
		return "", false
	}
	return statFn, readFileFn, lookPathFn
}

func TestParseNestedVirtMode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		raw     string
		want    NestedVirtMode
		wantErr bool
	}{
		{name: "empty is auto", raw: "", want: NestedVirtAuto},
		{name: "lowercase auto", raw: "auto", want: NestedVirtAuto},
		{name: "uppercase auto", raw: "AUTO", want: NestedVirtAuto},
		{name: "padded auto", raw: "  Auto  ", want: NestedVirtAuto},
		{name: "true", raw: "true", want: NestedVirtTrue},
		{name: "uppercase true", raw: "TRUE", want: NestedVirtTrue},
		{name: "false", raw: "false", want: NestedVirtFalse},
		{name: "rejects 1", raw: "1", wantErr: true},
		{name: "rejects yes", raw: "yes", wantErr: true},
		{name: "rejects bogus", raw: "bogus", wantErr: true},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseNestedVirtMode(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseNestedVirtMode(%q) = %q, want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseNestedVirtMode(%q): %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("ParseNestedVirtMode(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestProbeLinuxVirtMatrix(t *testing.T) {
	t.Parallel()

	const kvmDevice = os.ModeDevice | os.ModeCharDevice | 0o660
	const kvmRegular = fs.FileMode(0o666)

	cases := []struct {
		name       string
		arch       string
		files      map[string]fs.FileMode
		contents   map[string]string
		bins       map[string]bool
		wantHasKVM bool
		wantNested bool
		wantKata   bool
	}{
		{
			name:       "intel nested enabled",
			arch:       "amd64",
			files:      map[string]fs.FileMode{"/dev/kvm": kvmDevice},
			contents:   map[string]string{"/sys/module/kvm_intel/parameters/nested": "Y\n"},
			wantHasKVM: true,
			wantNested: true,
		},
		{
			name:       "intel nested disabled",
			arch:       "amd64",
			files:      map[string]fs.FileMode{"/dev/kvm": kvmDevice},
			contents:   map[string]string{"/sys/module/kvm_intel/parameters/nested": "N\n"},
			wantHasKVM: true,
			wantNested: false,
		},
		{
			name:       "amd nested enabled",
			arch:       "amd64",
			files:      map[string]fs.FileMode{"/dev/kvm": kvmDevice},
			contents:   map[string]string{"/sys/module/kvm_amd/parameters/nested": "1\n"},
			wantHasKVM: true,
			wantNested: true,
		},
		{
			name:       "amd nested disabled",
			arch:       "amd64",
			files:      map[string]fs.FileMode{"/dev/kvm": kvmDevice},
			contents:   map[string]string{"/sys/module/kvm_amd/parameters/nested": "0\n"},
			wantHasKVM: true,
			wantNested: false,
		},
		{
			name:  "arm64 cpuinfo nv2 fallback",
			arch:  "arm64",
			files: map[string]fs.FileMode{"/dev/kvm": kvmDevice},
			contents: map[string]string{
				"/proc/cpuinfo": "processor\t: 0\nFeatures\t: fp asimd evtstrm nv2\n",
			},
			wantHasKVM: true,
			wantNested: true,
		},
		{
			name:  "arm64 cpuinfo without nv tokens",
			arch:  "arm64",
			files: map[string]fs.FileMode{"/dev/kvm": kvmDevice},
			contents: map[string]string{
				"/proc/cpuinfo": "processor\t: 0\nFeatures\t: fp asimd evtstrm nvproxy\n",
			},
			wantHasKVM: true,
			wantNested: false,
		},
		{
			name: "kata shim found under opt kata bin",
			arch: "amd64",
			files: map[string]fs.FileMode{
				"/dev/kvm":                              kvmDevice,
				"/opt/kata/bin/containerd-shim-kata-v2": 0o755,
			},
			wantHasKVM: true,
			wantKata:   true,
		},
		{
			name: "kata path fallback rejects directory",
			arch: "amd64",
			files: map[string]fs.FileMode{
				"/dev/kvm":                              kvmDevice,
				"/opt/kata/bin/containerd-shim-kata-v2": os.ModeDir | 0o755,
			},
			wantHasKVM: true,
			wantKata:   false,
		},
		{
			name: "kata path fallback rejects non executable",
			arch: "amd64",
			files: map[string]fs.FileMode{
				"/dev/kvm":                               kvmDevice,
				"/usr/local/bin/containerd-shim-kata-v2": 0o644,
			},
			wantHasKVM: true,
			wantKata:   false,
		},
		{
			name:       "missing dev kvm fails closed",
			arch:       "amd64",
			files:      map[string]fs.FileMode{},
			contents:   map[string]string{"/sys/module/kvm_intel/parameters/nested": "Y\n"},
			wantHasKVM: false,
			wantNested: false,
		},
		{
			name:       "regular dev kvm fails closed",
			arch:       "amd64",
			files:      map[string]fs.FileMode{"/dev/kvm": kvmRegular},
			contents:   map[string]string{"/sys/module/kvm_intel/parameters/nested": "Y\n"},
			wantHasKVM: false,
			wantNested: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			statFn, readFileFn, lookPathFn := virtFS(tc.files, tc.contents, tc.bins)
			got := probeLinuxContainerVM(tc.arch, statFn, readFileFn, lookPathFn)
			if !got.Available {
				t.Fatal("linux probe must always report Available")
			}
			if got.HasKVM != tc.wantHasKVM {
				t.Fatalf("HasKVM = %v, want %v", got.HasKVM, tc.wantHasKVM)
			}
			if got.NestedVirt != tc.wantNested {
				t.Fatalf("NestedVirt = %v, want %v", got.NestedVirt, tc.wantNested)
			}
			if got.HasKataShim != tc.wantKata {
				t.Fatalf("HasKataShim = %v, want %v", got.HasKataShim, tc.wantKata)
			}
		})
	}
}

func TestParseRdctlVMProbeOutput(t *testing.T) {
	t.Parallel()

	got := parseRdctlVMProbeOutput("kvm=1\nnested=1\nkata=1\n")
	if !got.Available || !got.HasKVM || !got.NestedVirt || !got.HasKataShim {
		t.Fatalf("full rdctl output = %+v, want every capability true", got)
	}

	for _, raw := range []string{"", "\n\n", "garbage", "kvm=maybe\nnested=\n"} {
		if degraded := parseRdctlVMProbeOutput(raw); degraded.HasKVM || degraded.NestedVirt ||
			degraded.HasKataShim {
			t.Fatalf("parseRdctlVMProbeOutput(%q) = %+v, want all false", raw, degraded)
		}
	}

	// The VM-side script must keep the Apple Silicon fallback and the kata-static path probe.
	for _, want := range []string{"aarch64|arm64", "nv|nv2", "/opt/kata/bin/containerd-shim-kata-v2"} {
		if !strings.Contains(rdctlProbeScript, want) {
			t.Fatalf("rdctlProbeScript must contain %q:\n%s", want, rdctlProbeScript)
		}
	}
}

// virtReaderFake upgrades fakeReader with the optional VirtReader companion interface.
type virtReaderFake struct {
	fakeReader
	probe ContainerVMProbe
	err   error
}

func (f *virtReaderFake) ProbeContainerVM(context.Context) (ContainerVMProbe, error) {
	return f.probe, f.err
}

func TestProbeEmitsNestedVirtAndDiscoversKata(t *testing.T) {
	t.Parallel()

	full := ContainerVMProbe{
		Available:   true,
		HasKVM:      true,
		NestedVirt:  true,
		HasKataShim: true,
	}
	base := fakeReader{numCPU: 4, hostname: "virt-node", totalMem: 1 << 30, cpuModel: "Fake CPU"}

	t.Run("nerdctl plus shims advertises isolated kernels", func(t *testing.T) {
		t.Parallel()
		reader := &virtReaderFake{fakeReader: base, probe: full}
		reader.lookPath = map[string]bool{"nerdctl": true}
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if got, want := info.Attributes["runtime"], "katacontainer,nerdctl"; got != want {
			t.Fatalf("runtime = %q, want %q", got, want)
		}
		if got, want := info.Attributes["kata.driver"], "nerdctl"; got != want {
			t.Fatalf("kata.driver = %q, want %q", got, want)
		}
		if got := info.Attributes["cpu.nested_virt"]; got != "true" {
			t.Fatalf("cpu.nested_virt = %q, want true", got)
		}
	})

	t.Run("docker plus shims advertises docker-driven isolated kernels", func(t *testing.T) {
		t.Parallel()
		reader := &virtReaderFake{fakeReader: base, probe: full}
		reader.lookPath = map[string]bool{"docker": true}
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if got, want := info.Attributes["runtime"], "docker,katacontainer"; got != want {
			t.Fatalf("runtime = %q, want %q", got, want)
		}
		if got, want := info.Attributes["kata.driver"], "docker"; got != want {
			t.Fatalf("kata.driver = %q, want %q", got, want)
		}
	})

	t.Run("both CLIs advertise both kata drivers", func(t *testing.T) {
		t.Parallel()
		reader := &virtReaderFake{fakeReader: base, probe: full}
		reader.lookPath = map[string]bool{"docker": true, "nerdctl": true}
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if got, want := info.Attributes["runtime"], "docker,katacontainer,nerdctl"; got != want {
			t.Fatalf("runtime = %q, want %q", got, want)
		}
		if got, want := info.Attributes["kata.driver"], "docker,nerdctl"; got != want {
			t.Fatalf("kata.driver = %q, want %q", got, want)
		}
	})

	t.Run("a daemon.json kata registration is enough without the shim probe", func(t *testing.T) {
		t.Parallel()
		reader := &virtReaderFake{
			fakeReader: fakeReader{
				numCPU: 4, hostname: "virt-node", totalMem: 1 << 30, cpuModel: "Fake CPU",
				lookPath: map[string]bool{"docker": true},
			},
			probe: ContainerVMProbe{
				Available:   true,
				HasKVM:      true,
				NestedVirt:  true,
				HasKataShim: false,

				DockerKataRegistered: true,
			},
		}
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if got, want := info.Attributes["runtime"], "docker,katacontainer"; got != want {
			t.Fatalf("runtime = %q, want %q", got, want)
		}
		if got, want := info.Attributes["kata.driver"], "docker"; got != want {
			t.Fatalf("kata.driver = %q, want %q", got, want)
		}
	})

	t.Run("no kata capability omits the driver attribute", func(t *testing.T) {
		t.Parallel()
		reader := &virtReaderFake{
			fakeReader: fakeReader{
				numCPU: 4, hostname: "virt-node", totalMem: 1 << 30, cpuModel: "Fake CPU",
				lookPath: map[string]bool{"docker": true, "nerdctl": true},
			},
			probe: ContainerVMProbe{Available: true, HasKVM: true, NestedVirt: true},
		}
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if got, want := info.Attributes["runtime"], "docker,nerdctl"; got != want {
			t.Fatalf("runtime = %q, want %q", got, want)
		}
		if got, ok := info.Attributes["kata.driver"]; ok {
			t.Fatalf("kata.driver = %q, want the attribute to be omitted", got)
		}
	})

	for _, tc := range []struct {
		name string
		mode NestedVirtMode
		want string
	}{
		{name: "true overrides probe", mode: NestedVirtTrue, want: "true"},
		{name: "false overrides probe", mode: NestedVirtFalse, want: "false"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reader := &virtReaderFake{fakeReader: base, probe: full}
			info, err := Probe(context.Background(), ProbeOptions{Reader: reader, NestedVirtMode: tc.mode})
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			if got := info.Attributes["cpu.nested_virt"]; got != tc.want {
				t.Fatalf("cpu.nested_virt = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProbeNestedVirtWarningAndOverride(t *testing.T) {
	t.Parallel()

	base := fakeReader{numCPU: 4, hostname: "virt-node", totalMem: 1 << 30, cpuModel: "Fake CPU"}

	t.Run("probe failure degrades to false with warning", func(t *testing.T) {
		t.Parallel()
		reader := &virtReaderFake{fakeReader: base, err: errors.New("rdctl unavailable")}
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader})
		if err != nil {
			t.Fatalf("Probe must not fail on a soft virt probe error: %v", err)
		}
		if got := info.Attributes["cpu.nested_virt"]; got != "false" {
			t.Fatalf("cpu.nested_virt = %q, want false", got)
		}
		var sawWarning bool
		for _, warning := range info.Warnings {
			if strings.Contains(warning, "container vm") {
				sawWarning = true
			}
		}
		if !sawWarning {
			t.Fatalf("Warnings = %#v, want a container vm warning", info.Warnings)
		}
	})

	t.Run("true override survives a failed probe", func(t *testing.T) {
		t.Parallel()
		reader := &virtReaderFake{fakeReader: base, err: errors.New("rdctl unavailable")}
		info, err := Probe(context.Background(), ProbeOptions{Reader: reader, NestedVirtMode: NestedVirtTrue})
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if got := info.Attributes["cpu.nested_virt"]; got != "true" {
			t.Fatalf("cpu.nested_virt = %q, want true", got)
		}
	})
}

// TestParseDockerRuntimesKataRuntime pins Issue #48's Docker Engine 23+ detection: Docker invokes
// io.containerd.kata.v2 straight from PATH without a daemon.json entry, so an explicit registration
// is only one of two independent signals.
func TestParseDockerRuntimesKataRuntime(t *testing.T) {
	t.Parallel()

	cases := []struct {
		raw  string
		want bool
	}{
		{`{"runc":{},"io.containerd.kata.v2":{}}`, true},
		{`{"io.containerd.kata-v2":{}}`, true},
		{`{"runc":{},"io.containerd.runsc.v1":{}}`, false},
		{`{"runc":{}}`, false},
		{``, false},
		{`garbage`, false},
		{`null`, false},
	}
	for _, tc := range cases {
		if got := parseDockerRuntimesKataRuntime(tc.raw); got != tc.want {
			t.Fatalf("parseDockerRuntimesKataRuntime(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}
