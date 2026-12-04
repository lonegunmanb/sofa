package sysinfo

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"unicode"

	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
)

const (
	nvidiaSMI     = "nvidia-smi"
	nvidiaQuery   = "--query-gpu=index,uuid,name,memory.total,mig.mode.current"
	nvidiaCSVArgs = "--format=csv,noheader,nounits"
)

// GPUCommandRunner isolates every external process invocation so unit tests can inject
// canned output and never spawn a real binary.
type GPUCommandRunner interface {
	LookPath(file string) (string, bool)
	CombinedOutput(ctx context.Context, name string, args ...string) ([]byte, error)
}

// execGPUCommandRunner is the production runner backed by os/exec.
type execGPUCommandRunner struct{}

func (execGPUCommandRunner) LookPath(file string) (string, bool) {
	path, err := exec.LookPath(file)
	return path, err == nil
}

func (execGPUCommandRunner) CombinedOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// GPUProbeOptions configures one GPU probe. Empty GOOS/GOARCH select the runtime platform.
type GPUProbeOptions struct {
	Runner           GPUCommandRunner
	GOOS             string
	GOARCH           string
	AllowHostSandbox bool
	IgnoredGPUIDs    []string
}

func (o GPUProbeOptions) goos() string {
	if o.GOOS == "" {
		return runtime.GOOS
	}
	return o.GOOS
}

func (o GPUProbeOptions) goarch() string {
	if o.GOARCH == "" {
		return runtime.GOARCH
	}
	return o.GOARCH
}

func (o GPUProbeOptions) runner() GPUCommandRunner {
	if o.Runner == nil {
		return execGPUCommandRunner{}
	}
	return o.Runner
}

// ProbeGPUs dispatches to the vendor probe for the target platform. A non-GPU platform
// returns nil, nil without touching a runner.
func ProbeGPUs(ctx context.Context, opts GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
	switch opts.goos() {
	case "linux", "windows":
		// Windows is treated as NVIDIA-capable for WSL2; nvidia-smi presence is the gate.
		return ProbeNVIDIADevices(ctx, opts)
	case "darwin":
		return ProbeAppleGPU(ctx, opts)
	default:
		return nil, nil
	}
}

// nvidiaPhysicalCard is one parsed row of the nvidia-smi physical query.
type nvidiaPhysicalCard struct {
	uuid       string
	name       string
	memoryMiB  uint64
	migMode    string
	healthDesc string
}

// unhealthyGPUValue reports whether a raw nvidia-smi value indicates an unhealthy card.
func unhealthyGPUValue(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	switch trimmed {
	case "Unknown Error", "ERR!", "[N/A]", "N/A":
		return trimmed, true
	default:
		return "", false
	}
}

// ProbeNVIDIADevices reports NVIDIA physical cards and, when MIG is enabled, their MIG
// partition instances instead of the parent card. A missing nvidia-smi is silent; any other
// failure is a non-fatal degradation returning the groups parsed so far.
func ProbeNVIDIADevices(ctx context.Context, opts GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runner := opts.runner()
	if _, ok := runner.LookPath(nvidiaSMI); !ok {
		return nil, nil
	}

	out, queryErr := runner.CombinedOutput(ctx, nvidiaSMI, nvidiaQuery, nvidiaCSVArgs)
	// A partially failing query can still emit the rows nvidia-smi managed to read, so parse
	// unconditionally: the failure is reported as a degradation error next to whatever parsed.
	cards, cardsErr := parseNVIDIAPhysicalCards(out)
	degradeErr := errors.Join(wrapGPUProbeError("probe nvidia gpus", queryErr), cardsErr)

	ignored := ignoredGPUSet(opts.IgnoredGPUIDs)
	builder := newDeviceGroupBuilder("nvidia")
	var migParents []nvidiaPhysicalCard
	for _, card := range cards {
		if strings.EqualFold(card.migMode, "Enabled") {
			migParents = append(migParents, card)
			continue
		}
		if isIgnoredGPU(ignored, card.uuid) {
			continue
		}
		builder.add(deviceGroupKey{
			model:       card.name,
			memoryBytes: card.memoryMiB * 1024 * 1024,
			isMIG:       false,
		}, deviceInstance(card.uuid, card.healthDesc))
	}

	if len(migParents) > 0 {
		listOut, listErr := runner.CombinedOutput(ctx, nvidiaSMI, "-L")
		// Same rule as the physical query: a partially failing listing has usually already
		// printed the partitions it could read, so parse before inspecting the error.
		degradeErr = errors.Join(
			degradeErr,
			wrapGPUProbeError("list nvidia mig devices", listErr),
			parseNVIDIAMIG(listOut, migParents, ignored, builder),
		)
	}

	return builder.groups, degradeErr
}

// wrapGPUProbeError names the failing probe step while keeping errors.Is/As working.
func wrapGPUProbeError(step string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("sysinfo: %s: %w", step, err)
}

func deviceInstance(id, healthDesc string) wontonsched.DeviceInstance {
	inst := wontonsched.DeviceInstance{ID: id, Healthy: healthDesc == ""}
	if healthDesc != "" {
		inst.HealthDesc = healthDesc
	}
	return inst
}

// parseNVIDIAPhysicalCards parses the CSV physical query. A malformed row is skipped and
// reported as a degradation error rather than aborting the whole probe.
func parseNVIDIAPhysicalCards(out []byte) ([]nvidiaPhysicalCard, error) {
	var cards []nvidiaPhysicalCard
	var firstErr error
	for _, rawLine := range strings.Split(string(out), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fields := splitCSVLine(line)
		if len(fields) < 5 {
			if firstErr == nil {
				firstErr = fmt.Errorf("sysinfo: malformed nvidia-smi query line %q", line)
			}
			continue
		}
		card := nvidiaPhysicalCard{
			uuid:       strings.TrimSpace(fields[1]),
			name:       strings.TrimSpace(fields[2]),
			migMode:    strings.TrimSpace(fields[4]),
			healthDesc: healthDescForFields(fields[1], fields[2], fields[3], fields[4]),
		}
		if memStr := strings.TrimSpace(fields[3]); card.healthDesc == "" {
			mem, err := strconv.ParseUint(memStr, 10, 64)
			if err != nil {
				card.healthDesc = memStr
			} else {
				card.memoryMiB = mem
			}
		}
		if card.uuid == "" {
			if firstErr == nil {
				firstErr = fmt.Errorf("sysinfo: nvidia-smi query line missing uuid: %q", line)
			}
			continue
		}
		cards = append(cards, card)
	}
	return cards, firstErr
}

func healthDescForFields(fields ...string) string {
	for _, field := range fields {
		if bad, ok := unhealthyGPUValue(field); ok {
			return bad
		}
	}
	return ""
}

// splitCSVLine splits a comma-separated line while honouring double-quoted fields.
func splitCSVLine(line string) []string {
	var fields []string
	var current strings.Builder
	inQuotes := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '"':
			inQuotes = !inQuotes
		case c == ',' && !inQuotes:
			fields = append(fields, current.String())
			current.Reset()
		default:
			current.WriteByte(c)
		}
	}
	fields = append(fields, current.String())
	return fields
}

// parseNVIDIAMIG walks `nvidia-smi -L`, attaching indented MIG lines to their GPU header.
// A MIG-enabled parent is never emitted; if the parent UUID is ignored every child is dropped.
func parseNVIDIAMIG(
	out []byte,
	migParents []nvidiaPhysicalCard,
	ignored map[string]struct{},
	builder *deviceGroupBuilder,
) error {
	parentByUUID := make(map[string]nvidiaPhysicalCard, len(migParents))
	for _, parent := range migParents {
		parentByUUID[strings.ToLower(parent.uuid)] = parent
	}

	var currentUUID string
	var currentName string
	var firstErr error
	for _, rawLine := range strings.Split(string(out), "\n") {
		line := strings.TrimRight(rawLine, " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !startsWithWhitespace(line) && strings.HasPrefix(trimmed, "GPU ") {
			currentUUID = extractUUID(trimmed)
			currentName = parseListParentName(trimmed)
			continue
		}
		if currentUUID == "" || !strings.Contains(trimmed, "MIG ") {
			continue
		}
		parent, ok := parentByUUID[strings.ToLower(currentUUID)]
		if !ok {
			continue
		}
		if isIgnoredGPU(ignored, parent.uuid) {
			continue
		}
		profile, migUUID, ok := parseMIGLine(trimmed)
		if !ok {
			if firstErr == nil {
				firstErr = fmt.Errorf("sysinfo: malformed nvidia-smi MIG line %q", trimmed)
			}
			continue
		}
		if isIgnoredGPU(ignored, migUUID) {
			continue
		}
		memoryBytes, memoryOK := parseMIGProfileMemory(profile)
		model := parent.name
		if model == "" {
			model = currentName
		}
		healthDesc := ""
		if !memoryOK {
			healthDesc = profile
		}
		builder.add(deviceGroupKey{model: model, memoryBytes: memoryBytes, isMIG: true},
			deviceInstance(migUUID, healthDesc))
	}
	return firstErr
}

func startsWithWhitespace(line string) bool {
	if line == "" {
		return false
	}
	return line[0] == ' ' || line[0] == '\t'
}

func extractUUID(line string) string {
	const marker = "(UUID:"
	idx := strings.Index(line, marker)
	if idx < 0 {
		return ""
	}
	rest := line[idx+len(marker):]
	end := strings.Index(rest, ")")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}

func parseListParentName(line string) string {
	parts := strings.SplitN(line, ": ", 2)
	if len(parts) != 2 {
		return ""
	}
	name := parts[1]
	if idx := strings.Index(name, " (UUID:"); idx >= 0 {
		name = name[:idx]
	}
	return strings.TrimSpace(name)
}

func parseMIGLine(line string) (profile, uuid string, ok bool) {
	idx := strings.Index(line, "MIG ")
	if idx < 0 {
		return "", "", false
	}
	rest := strings.TrimSpace(line[idx+len("MIG "):])
	token := rest
	if sp := strings.IndexFunc(rest, unicode.IsSpace); sp >= 0 {
		token = rest[:sp]
	}
	uuid = extractUUID(line)
	if token == "" || uuid == "" {
		return "", "", false
	}
	return token, uuid, true
}

// parseMIGProfileMemory converts a MIG profile such as "1g.10gb", "3g.40gb" or "1c.3g.20gb"
// to its memory-slice bytes. The last dot segment is the memory slice; GiB uses 1024^3 and
// MiB uses 1024^2.
func parseMIGProfileMemory(profile string) (uint64, bool) {
	parts := strings.Split(profile, ".")
	last := strings.ToLower(strings.TrimSpace(parts[len(parts)-1]))
	var unit uint64
	var number string
	switch {
	case strings.HasSuffix(last, "gb"):
		unit = 1024 * 1024 * 1024
		number = strings.TrimSuffix(last, "gb")
	case strings.HasSuffix(last, "mb"):
		unit = 1024 * 1024
		number = strings.TrimSuffix(last, "mb")
	default:
		return 0, false
	}
	n, err := strconv.ParseUint(number, 10, 64)
	if err != nil {
		return 0, false
	}
	return n * unit, true
}

func ignoredGPUSet(ids []string) map[string]struct{} {
	if len(ids) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			continue
		}
		set[strings.ToLower(trimmed)] = struct{}{}
	}
	return set
}

func isIgnoredGPU(set map[string]struct{}, id string) bool {
	if len(set) == 0 {
		return false
	}
	_, ok := set[strings.ToLower(strings.TrimSpace(id))]
	return ok
}

// deviceGroupKey aggregates identical cards: same model, memory and MIG flag.
type deviceGroupKey struct {
	model       string
	memoryBytes uint64
	isMIG       bool
}

// deviceGroupBuilder keeps groups in first-seen order, so output is deterministic.
type deviceGroupBuilder struct {
	vendor string
	index  map[deviceGroupKey]int
	groups []wontonsched.NodeDeviceGroup
}

func newDeviceGroupBuilder(vendor string) *deviceGroupBuilder {
	return &deviceGroupBuilder{vendor: vendor, index: make(map[deviceGroupKey]int)}
}

func (b *deviceGroupBuilder) add(key deviceGroupKey, inst wontonsched.DeviceInstance) {
	if idx, ok := b.index[key]; ok {
		b.groups[idx].Instances = append(b.groups[idx].Instances, inst)
		return
	}
	isMig := "false"
	if key.isMIG {
		isMig = "true"
	}
	b.index[key] = len(b.groups)
	b.groups = append(b.groups, wontonsched.NodeDeviceGroup{
		Vendor: b.vendor,
		Type:   "gpu",
		Model:  key.model,
		Attributes: map[string]string{
			"memory": strconv.FormatUint(key.memoryBytes, 10),
			"is_mig": isMig,
		},
		Instances: []wontonsched.DeviceInstance{inst},
	})
}
