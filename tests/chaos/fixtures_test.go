package chaos

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const gpuStubPath = "fixtures/nvidia-smi.sh"

var gpuUUIDPattern = regexp.MustCompile(`^GPU-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func TestNVIDIASMIStubIsEightLinesAndNoBackdoor(t *testing.T) {
	raw, err := os.ReadFile(gpuStubPath)
	if err != nil {
		t.Fatalf("read gpu stub: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != 8 {
		t.Fatalf("gpu stub has %d lines, want exactly 8:\n%s", len(lines), raw)
	}
	if !strings.Contains(string(raw), "/tmp/gpu-fault") {
		t.Error("gpu stub must default its fault trigger to /tmp/gpu-fault")
	}
	if strings.Contains(string(raw), "FAKE_GPU") {
		t.Error("gpu stub must not introduce a FAKE_GPU production backdoor")
	}
	info, err := os.Stat(gpuStubPath)
	if err != nil {
		t.Fatalf("stat gpu stub: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Error("gpu stub must be executable so the container can invoke it as nvidia-smi")
	}
}

func TestNVIDIASMIStubHealthyOutputParses(t *testing.T) {
	lines := runGPUFaultStub(t, filepath.Join(t.TempDir(), "absent"))
	if len(lines) != 2 {
		t.Fatalf("healthy stub emitted %d rows, want 2: %v", len(lines), lines)
	}
	for _, line := range lines {
		fields := strings.Split(line, ",")
		if len(fields) != 5 {
			t.Fatalf("row %q has %d CSV fields, want 5", line, len(fields))
		}
		uuid := strings.TrimSpace(fields[1])
		if !gpuUUIDPattern.MatchString(uuid) {
			t.Errorf("row %q has invalid virtual GPU UUID %q", line, uuid)
		}
		if got := strings.TrimSpace(fields[3]); got != "40960" {
			t.Errorf("row %q memory = %q, want 40960", line, got)
		}
		if got := strings.TrimSpace(fields[4]); got != "Disabled" {
			t.Errorf("row %q MIG mode = %q, want Disabled", line, got)
		}
	}
}

func TestNVIDIASMIStubFaultDegradesCardHealth(t *testing.T) {
	fault := filepath.Join(t.TempDir(), "gpu-fault")
	if err := os.WriteFile(fault, []byte("lost"), 0o600); err != nil {
		t.Fatalf("write fault marker: %v", err)
	}
	lines := runGPUFaultStub(t, fault)
	if len(lines) != 1 {
		t.Fatalf("fault stub emitted %d rows, want 1: %v", len(lines), lines)
	}
	if !strings.Contains(lines[0], "Unknown Error") {
		t.Fatalf("fault row %q must report Unknown Error so devicehealth degrades the card", lines[0])
	}
}

func runGPUFaultStub(t *testing.T, faultFile string) []string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable to execute the nvidia-smi stub")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, gpuStubPath)
	cmd.Env = append(os.Environ(), "SOFA_GPU_FAULT_FILE="+faultFile)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run gpu stub: %v: %s", err, out)
	}
	var rows []string
	for _, line := range strings.Split(string(out), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			rows = append(rows, trimmed)
		}
	}
	return rows
}
