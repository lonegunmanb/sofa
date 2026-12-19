// Package chaos pins the Stage 13 multi-subnet Dapr/Toxiproxy/VersityGW
// topology as executable facts that need no container daemon.
package chaos

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type textValue string

func (t *textValue) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		*t = textValue(node.Value)
	case yaml.SequenceNode:
		parts := make([]string, 0, len(node.Content))
		for _, item := range node.Content {
			if item.Kind == yaml.ScalarNode {
				parts = append(parts, item.Value)
			}
		}
		*t = textValue(strings.Join(parts, "\n"))
	default:
		return fmt.Errorf("unsupported command node kind %d", node.Kind)
	}
	return nil
}

type stringSet map[string]bool

func (s *stringSet) UnmarshalYAML(node *yaml.Node) error {
	out := stringSet{}
	switch node.Kind {
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if item.Kind == yaml.ScalarNode {
				out[item.Value] = true
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			out[node.Content[i].Value] = true
		}
	case yaml.ScalarNode:
		out[node.Value] = true
	default:
		return fmt.Errorf("unsupported set node kind %d", node.Kind)
	}
	*s = out
	return nil
}

type envMap map[string]string

func (e *envMap) UnmarshalYAML(node *yaml.Node) error {
	out := envMap{}
	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			value := ""
			if node.Content[i+1].Kind == yaml.ScalarNode {
				value = node.Content[i+1].Value
			}
			out[node.Content[i].Value] = value
		}
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if item.Kind != yaml.ScalarNode {
				continue
			}
			key, value, ok := strings.Cut(item.Value, "=")
			if ok {
				out[key] = value
			} else {
				out[item.Value] = ""
			}
		}
	default:
		return fmt.Errorf("unsupported env node kind %d", node.Kind)
	}
	*e = out
	return nil
}

type composeService struct {
	Image       string    `yaml:"image"`
	Command     textValue `yaml:"command"`
	Environment envMap    `yaml:"environment"`
	Networks    stringSet `yaml:"networks"`
	Volumes     []string  `yaml:"volumes"`
	Ports       []string  `yaml:"ports"`
	NetworkMode *string   `yaml:"network_mode"`
}

type composeDoc struct {
	Services map[string]composeService `yaml:"services"`
	Networks map[string]any            `yaml:"networks"`
	Volumes  map[string]any            `yaml:"volumes"`
}

func loadCompose(t *testing.T) (composeDoc, string) {
	t.Helper()
	raw, err := os.ReadFile("compose.yaml")
	if err != nil {
		t.Fatalf("read compose.yaml: %v", err)
	}
	var doc composeDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse compose.yaml: %v", err)
	}
	return doc, string(raw)
}

func mustContain(t *testing.T, haystack, needle, context string) {
	t.Helper()
	if !strings.Contains(haystack, needle) {
		t.Errorf("%s: missing %q", context, needle)
	}
}

func TestComposeMultiSubnetPhysicalIsolation(t *testing.T) {
	doc, raw := loadCompose(t)
	for _, name := range []string{"cp-node", "sofa-cp", "worker-1", "worker-2", "toxiproxy", "versitygw", "consul", "redis", "dapr-placement", "dapr-scheduler"} {
		if _, ok := doc.Services[name]; !ok {
			t.Fatalf("missing service %q", name)
		}
	}
	for _, network := range []string{"cp_net", "w1_net", "w2_net"} {
		if _, ok := doc.Networks[network]; !ok {
			t.Errorf("missing network %q", network)
		}
	}
	want := map[string][]string{
		"cp-node":        {"cp_net"},
		"sofa-cp":        {"cp_net"},
		"worker-1":       {"w1_net"},
		"worker-2":       {"w2_net"},
		"dapr-scheduler": {"cp_net"},
		"toxiproxy":      {"cp_net", "w1_net", "w2_net"},
	}
	for service, networks := range want {
		got := doc.Services[service].Networks
		if len(got) != len(networks) {
			t.Errorf("%s networks = %v, want exactly %v", service, got, networks)
		}
		for _, network := range networks {
			if !got[network] {
				t.Errorf("%s is not attached to %s", service, network)
			}
		}
	}
	for name, svc := range doc.Services {
		if name == "toxiproxy" || name == "worker-1" || name == "worker-2" {
			continue
		}
		if svc.Networks["w1_net"] || svc.Networks["w2_net"] {
			t.Errorf("%s must not join a worker subnet; only toxiproxy bridges them", name)
		}
		if svc.NetworkMode != nil {
			t.Errorf("%s uses network_mode %q; forbidden for Docker/Podman parity", name, *svc.NetworkMode)
		}
	}
	if strings.Contains(raw, "network_mode") {
		t.Error("compose.yaml must not contain network_mode")
	}
}

func TestComposeExternalDaprdPerNode(t *testing.T) {
	doc, _ := loadCompose(t)
	portPattern := regexp.MustCompile(`--dapr-internal-grpc-port[=\s]+(\d+)`)
	ports := map[string]string{}
	for _, node := range []string{"cp-node", "sofa-cp", "worker-1", "worker-2"} {
		svc := doc.Services[node]
		command := string(svc.Command)
		mustContain(t, command, "--dapr-internal-grpc-listen-address 0.0.0.0", node)
		mustContain(t, command, "--dapr-listen-addresses 0.0.0.0", node)
		mustContain(t, command, "--dapr-http-port 3500", node)
		mustContain(t, command, "--placement-host-address toxiproxy:15005", node)
		mustContain(t, command, "--scheduler-host-address toxiproxy:15006", node)
		match := portPattern.FindStringSubmatch(command)
		if match == nil {
			t.Fatalf("%s missing --dapr-internal-grpc-port", node)
		}
		ports[node] = match[1]
		if got := svc.Environment["DAPR_HOST_IP"]; got != "toxiproxy" {
			t.Errorf("%s DAPR_HOST_IP = %q, want toxiproxy", node, got)
		}
		if got := svc.Environment["DAPR_PORT"]; got != match[1] {
			t.Errorf("%s DAPR_PORT = %q, want internal gRPC port %s", node, got, match[1])
		}
	}
	seen := map[string]string{}
	for node, port := range ports {
		if other, ok := seen[port]; ok {
			t.Errorf("%s and %s share internal gRPC port %s", node, other, port)
		}
		seen[port] = node
	}
	if ports["cp-node"] != "15000" || ports["worker-1"] != "15001" || ports["worker-2"] != "15002" || ports["sofa-cp"] != "15003" {
		t.Errorf("unexpected internal ports: %v", ports)
	}
}

func TestComposeStandaloneNibTopology(t *testing.T) {
	doc, raw := loadCompose(t)
	cp := doc.Services["cp-node"]
	cpCommand := string(cp.Command)
	mustContain(t, cpCommand, "/usr/local/bin/nib server", "cp-node runs nib server")
	mustContain(t, cpCommand, "--app-id cp-node", "cp-node nib server app id")
	mustContain(t, cpCommand, "--listen 0.0.0.0:8080", "cp-node public listen")
	mustContain(t, cpCommand, "--internal-listen 127.0.0.1:50050", "cp-node internal callback")
	mustContain(t, cpCommand, "--api-token chaos-api-token", "cp-node public API token")
	mustContain(t, cpCommand, "--dapr-grpc-port 50001", "cp-node external dapr")
	mustContain(t, cpCommand, "--s3-force-path-style", "cp-node s3 path style")
	if strings.Contains(cpCommand, "/usr/local/bin/sofa server") {
		t.Error("cp-node must not run the legacy sofa server")
	}
	if !contains(cp.Ports, "18080:8080") || !contains(cp.Ports, "13500:3500") {
		t.Errorf("cp-node ports = %v, want 18080:8080 and 13500:3500", cp.Ports)
	}
	for _, slot := range []struct {
		name string
		port string
	}{
		{"worker-1", "15001"},
		{"worker-2", "15002"},
	} {
		svc := doc.Services[slot.name]
		command := string(svc.Command)
		mustContain(t, command, "/usr/local/bin/nib worker", slot.name+" runs nib worker")
		mustContain(t, command, "--app-id "+slot.name, slot.name+" app id")
		mustContain(t, command, "--listen 127.0.0.1:8081", slot.name+" internal callback")
		mustContain(t, command, "--dapr-grpc-port 50001", slot.name+" external dapr")
		mustContain(t, command, "--executor-plugin /usr/local/bin/sofa-executor", slot.name+" executor plugin")
		mustContain(t, command, "--max-concurrency 1", slot.name+" concurrency")
		if strings.Contains(command, "/usr/local/bin/sofa worker") {
			t.Errorf("%s must not run the legacy sofa worker", slot.name)
		}
		mustContain(t, command, "--dapr-internal-grpc-port "+slot.port, slot.name+" internal grpc")
	}
	sofaCP, ok := doc.Services["sofa-cp"]
	if !ok {
		t.Fatal("missing sofa-cp control-plane service")
	}
	sofaCommand := string(sofaCP.Command)
	mustContain(t, sofaCommand, "--app-id sofa-cp", "sofa-cp daprd app id")
	mustContain(t, sofaCommand, "/usr/local/bin/sofa server", "sofa-cp runs sofa server")
	mustContain(t, sofaCommand, "--nib-endpoint http://cp-node:8080", "sofa-cp external nib endpoint")
	mustContain(t, sofaCommand, "--dapr-grpc-port 50001", "sofa-cp external dapr")
	mustContain(t, sofaCommand, "--s3-endpoint http://toxiproxy:17070", "sofa-cp s3 endpoint")
	if !contains(sofaCP.Ports, "18081:8080") {
		t.Errorf("sofa-cp ports = %v, want 18081:8080", sofaCP.Ports)
	}
	if sofaCP.Environment["NIB_API_TOKEN"] != "chaos-api-token" {
		t.Errorf("sofa-cp NIB_API_TOKEN = %q, want chaos-api-token", sofaCP.Environment["NIB_API_TOKEN"])
	}
	for _, name := range []string{"cp-node", "sofa-cp", "worker-1", "worker-2"} {
		env := doc.Services[name].Environment
		for _, key := range []string{
			"NIB_REGISTRY_HEARTBEAT_INTERVAL",
			"NIB_REGISTRY_SUSPECT_TIMEOUT",
			"NIB_REGISTRY_PROBE_INTERVAL",
			"NIB_REGISTRY_DEAD_THRESHOLD",
			"NIB_OUTBOX_RETRY_BASE",
		} {
			if _, ok := env[key]; !ok {
				t.Errorf("%s missing fast-clock passthrough %s", name, key)
			}
		}
	}
	if strings.Contains(raw, "/usr/local/bin/sofa worker") {
		t.Error("compose.yaml must not launch the legacy sofa worker")
	}
}

func TestComposeOfficialServiceDiscoveryNoDNS(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join("config", "dapr", "components"))
	if err != nil {
		t.Fatalf("read components dir: %v", err)
	}
	types := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("config", "dapr", "components", entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		var component struct {
			Spec struct {
				Type string `yaml:"type"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal(raw, &component); err != nil {
			t.Fatalf("parse %s: %v", entry.Name(), err)
		}
		types[component.Spec.Type] = true
		if strings.Contains(string(raw), "nameresolution.dns") {
			t.Errorf("%s uses the non-existent dns name resolution component", entry.Name())
		}
		if strings.Contains(string(raw), "nameresolution.consul") {
			t.Errorf("%s uses a Component for name resolution; Dapr requires Configuration.spec.nameResolution", entry.Name())
		}
	}
	if types["nameresolution.consul"] || types["nameresolution.dns"] {
		t.Errorf("components must not declare name resolution types: %v", types)
	}
	configRaw, err := os.ReadFile(filepath.Join("config", "dapr", "config.yaml"))
	if err != nil {
		t.Fatalf("read dapr config.yaml: %v", err)
	}
	var daprConfig struct {
		Spec struct {
			NameResolution struct {
				Component     string `yaml:"component"`
				Configuration struct {
					Client struct {
						Address string `yaml:"address"`
					} `yaml:"client"`
					SelfRegister bool `yaml:"selfRegister"`
				} `yaml:"configuration"`
			} `yaml:"nameResolution"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(configRaw, &daprConfig); err != nil {
		t.Fatalf("parse dapr config.yaml: %v", err)
	}
	if daprConfig.Spec.NameResolution.Component != "consul" {
		t.Errorf("nameResolution.component = %q, want consul", daprConfig.Spec.NameResolution.Component)
	}
	if daprConfig.Spec.NameResolution.Configuration.Client.Address != "toxiproxy:18500" {
		t.Errorf("consul address = %q, want toxiproxy:18500", daprConfig.Spec.NameResolution.Configuration.Client.Address)
	}
	if !daprConfig.Spec.NameResolution.Configuration.SelfRegister {
		t.Error("consul selfRegister must be enabled")
	}
	mustContain(t, string(configRaw), "toxiproxy:18500", "consul resolver must resolve through toxiproxy")
}

func TestComposeVersityGWPresignAndNoNometa(t *testing.T) {
	doc, raw := loadCompose(t)
	gw, ok := doc.Services["versitygw"]
	if !ok {
		t.Fatal("missing versitygw service")
	}
	mustContain(t, gw.Image, "versitygw", "versitygw image")
	if gw.Environment["VGW_BACKEND"] != "posix" {
		t.Errorf("VGW_BACKEND = %q", gw.Environment["VGW_BACKEND"])
	}
	if gw.Environment["VGW_PORT"] != ":7070" {
		t.Errorf("VGW_PORT = %q", gw.Environment["VGW_PORT"])
	}
	if gw.Environment["VGW_HEALTH"] != "/healthz" {
		t.Errorf("VGW_HEALTH = %q", gw.Environment["VGW_HEALTH"])
	}
	command := string(gw.Command)
	mustContain(t, command, "--sidecar", "versitygw command")
	mustContain(t, command, "/data/sidecar", "versitygw command")
	if strings.Contains(command, "--nometa") || strings.Contains(raw, "--nometa") {
		t.Error("VersityGW must never be started with --nometa")
	}
	if !contains(gw.Volumes, "vgw_data:/data") {
		t.Errorf("versitygw volumes = %v, want vgw_data:/data", gw.Volumes)
	}
	cp := doc.Services["cp-node"]
	mustContain(t, string(cp.Command), "--s3-endpoint http://toxiproxy:17070", "cp-node s3 endpoint")
	mustContain(t, string(cp.Command), "--s3-force-path-style", "cp-node s3 path style")
	mustContain(t, string(cp.Command), "--s3-bucket sofa-chaos", "cp-node s3 bucket")
}

func TestToxiproxyBridgesEveryCrossSubnetFlow(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("config", "toxiproxy", "toxiproxy.json"))
	if err != nil {
		t.Fatalf("read toxiproxy.json: %v", err)
	}
	var proxies []struct {
		Name     string `json:"name"`
		Listen   string `json:"listen"`
		Upstream string `json:"upstream"`
		Enabled  bool   `json:"enabled"`
	}
	if err := json.Unmarshal(raw, &proxies); err != nil {
		t.Fatalf("parse toxiproxy.json: %v", err)
	}
	want := map[string]string{
		"toxi_w1_dapr":      "worker-1:15001",
		"toxi_w2_dapr":      "worker-2:15002",
		"toxi_cp_dapr":      "cp-node:15000",
		"toxi_sofa_cp_dapr": "sofa-cp:15003",
		"toxi_placement":    "dapr-placement:50005",
		"toxi_scheduler":    "dapr-scheduler:50006",
		"toxi_vgw":          "versitygw:7070",
		"toxi_redis":        "redis:6379",
		"toxi_consul":       "consul:8500",
	}
	seen := map[string]bool{}
	listen := map[string]string{}
	for _, proxy := range proxies {
		if upstream, ok := want[proxy.Name]; ok && proxy.Upstream != upstream {
			t.Errorf("%s upstream = %q, want %q", proxy.Name, proxy.Upstream, upstream)
		}
		if proxy.Name == "toxi_vgw" && proxy.Listen != "0.0.0.0:17070" {
			t.Errorf("toxi_vgw listen = %q, want 0.0.0.0:17070", proxy.Listen)
		}
		if proxy.Name == "toxi_sofa_cp_dapr" && proxy.Listen != "0.0.0.0:15003" {
			t.Errorf("toxi_sofa_cp_dapr listen = %q, want 0.0.0.0:15003", proxy.Listen)
		}
		if proxy.Name == "toxi_scheduler" && proxy.Listen != "0.0.0.0:15006" {
			t.Errorf("toxi_scheduler listen = %q, want 0.0.0.0:15006", proxy.Listen)
		}
		if !proxy.Enabled {
			t.Errorf("%s must start enabled", proxy.Name)
		}
		seen[proxy.Name] = true
		if other, ok := listen[proxy.Listen]; ok {
			t.Errorf("%s and %s share listen address %s", proxy.Name, other, proxy.Listen)
		}
		listen[proxy.Listen] = proxy.Name
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("missing proxy %q", name)
		}
	}
}

func TestWorkersUseReadOnlyGPUFaultStubWithoutNestedCLI(t *testing.T) {
	doc, _ := loadCompose(t)
	for _, worker := range []string{"worker-1", "worker-2"} {
		svc := doc.Services[worker]
		if !contains(svc.Volumes, "./fixtures/nvidia-smi.sh:/usr/local/bin/nvidia-smi:ro") {
			t.Errorf("%s volumes = %v, want read-only nvidia-smi stub", worker, svc.Volumes)
		}
		if strings.Contains(string(svc.Command), "podman") || strings.Contains(string(svc.Command), "docker") {
			t.Errorf("%s command references a nested container CLI", worker)
		}
	}
	if _, err := os.Stat(filepath.Join("fixtures", "nvidia-smi.sh")); err != nil {
		t.Fatalf("missing gpu stub: %v", err)
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
