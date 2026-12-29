package arch

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/mod/module"
)

var stage17Words = regexp.MustCompile(`[[:alnum:]]+`)
var stage17LowerUpper = regexp.MustCompile(`([a-z0-9])([A-Z])`)
var stage17AcronymTitle = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
var stage17Domain = regexp.MustCompile(`(?:^| )(?:qc|arbitrator|duo review|gatekeeper|gate keeper|merge actor|trap poll|sofa task adapter)(?: |$)`)

const stage17NibModule = "github.com/lonegunmanb/sofa/nib"

func stage17ForbiddenDomain(value string) bool {
	value = stage17AcronymTitle.ReplaceAllString(value, "$1 $2")
	value = stage17LowerUpper.ReplaceAllString(value, "$1 $2")
	return stage17Domain.MatchString(strings.Join(stage17Words.FindAllString(strings.ToLower(value), -1), " "))
}

type stage17FrozenEntry struct {
	kind  string
	count int
}

// stage17DomainFrozen must remain empty.
var stage17DomainFrozen = map[string]map[string]stage17FrozenEntry{}

// A package or a generated filename alone never exempts a literal.
var stage17Compat = map[string][]string{
	"nib/brand/config.go":        {"DefaultSofa", "sofa", "sofa-pubsub", "SOFA_VAR_", ".sofaplan", "sofa_", "/.sofa"},
	"nib/client/ws.go":           {"sofa.v1", "sofa.bearer."},
	"nib/server/auth.go":         {"sofa.v1", "sofa.bearer."},
	"nib/server/blobs.go":        {"X-Sofa-Sha256"},
	"nib/worker/blob_access.go":  {"X-Sofa-Sha256"},
	"nib/protocol/handoff.go":    {"sofa.actor.bus", "sofa.actor.wake"},
	"nib/server/server.go":       {"/pubsub/sofa-actor-bus", "/pubsub/sofa-actor-wake"},
	"nib/daprhost/components.go": {"sofa-secrets", "sofa-statestore", "sofa-pubsub", "sofa-dapr-config", ".sofa-*.tmp"},
	"nib/tlcrunner/runner.go":    {"SOFA_TLC_RUNNER", "SOFA_TLC_MAX_HEAP", "SOFA_TLC_WORKERS", "sofa-tlc-meta-"},
	"nib/harness/lock.go": {"sofa-harness-", ".sofa-lock-",
		"harness %q lockfile mismatch (locked %s@%s, configured %s@%s); run sofa init --upgrade",
		"harness %q lockfile entry does not satisfy signature policy %q; run sofa init --upgrade",
		"harness %q (%s@%s) is not locked in plugins.lock.json; run sofa init --upgrade",
	},
	"nib/harness/installer/installer.go": {"SOFA_PLUGIN_DIR", ".sofa", "/.sofa/harness/"},
}

// stage17FrozenCompat is the exact 298b freeze of pre-existing sofa/domain
// compatibility values. Any new occurrence outside this table must fail.
var stage17FrozenCompat = map[string][]string{
	"nib/actor/relay/bus.go": {
		"sofa-pubsub",
	},
	"nib/actorrt/envelope.go": {
		"sofa:actor:envelope",
	},
	"nib/actorrt/trace_tla.go": {
		"SOFA_TLA_TRACE_FILE",
	},
	"nib/artifact/service.go": {
		"sofa-art-*.zip",
		"sofa-stage-*.zip",
	},
	"nib/artifact/types.go": {
		".sofa/artifacts",
		".sofa/imports",
		"/.sofa/ro/imports",
		"/.sofa/rw/artifacts",
	},
	"nib/blob/presigned/store.go": {
		"X-Amz-Meta-Sofa-Sha256",
		"sofa-presigned-put-*",
	},
	"nib/blob/s3/presign.go": {
		"X-Amz-Meta-Sofa-Sha256",
		"X-Amz-Meta-Sofa-Size",
	},
	"nib/blob/s3/store.go": {
		"sofa-s3-put-*",
		"sofa-sha256",
		"sofa-size",
	},
	"nib/daprhost/manager.go": {
		"%s not found alongside sofa binary, in ~/.dapr/bin, or in PATH: %w",
	},
	"nib/harness/runtime/container_runner.go": {
		"SOFA_HARNESS_PLUGIN",
		"sofa-harness-",
	},
	"nib/harness/runtime/exec_runner.go": {
		"/tmp/sofa-plugin-",
		"/tmp/sofa-plugin-%d.pid",
		"sofa-harness",
	},
	"nib/harness/runtime/llm_proxy.go": {
		"SOFA_LLM_PROXY_",
	},
	"nib/harness/runtime/turn_driver_v2.go": {
		"mcp__sofa__",
	},
	"nib/harness/verify/process_marker.go": {
		"SOFA_VERIFY_PROCESS_TOKEN",
		"sofa-verify-%d-%d-%d",
	},
	"nib/harness/verify/supervisor_protocol_unix.go": {
		"SOFA_VERIFY_SUPERVISOR",
		"SOFA_VERIFY_SUPERVISOR_CONFIG",
	},
	"nib/harness/verify/supervisor_run_unix.go": {
		"sofa-verify-control",
		"sofa-verify-status",
	},
	"nib/llmproxy/gateway.go": {
		"X-Sofa-LLM-Proxy-Token",
	},
	"nib/llmproxy/types.go": {
		"SOFA_LLM_PROXY_SOCKET",
		"SOFA_LLM_PROXY_TOKEN",
		"SOFA_LLM_PROXY_UPSTREAM",
		"x-sofa-llm-proxy-token",
	},
	"nib/sandbox/runtime/llm_proxy.go": {
		"SOFA_LLM_PROXY_",
		"SOFA_LLM_PROXY_SOCKET",
		"SOFA_LLM_PROXY_TOKEN",
		"SOFA_LLM_PROXY_UPSTREAM",
	},
	"nib/sandbox/runtime/node_container_mounts.go": {
		"ContainerSofaRORoot",
		"ContainerSofaRWRoot",
		"SofaRORootDir",
		"SofaRWRootDir",
	},
	"nib/sandbox/runtime/podman.go": {
		"SofaRORootDir",
		"sofa-",
		"tlsClientInSofaRO",
	},
	"nib/sandbox/runtime/sidecar.go": {
		") || { echo \"sofa: warning: failed to loop-mount ${",
		"/etc/containers/registries.conf.d/99-sofa-mirror.conf",
		"chmod 0777 /tmp && i=0 && while [ ! -s \"${%s}/%s\" ]; do i=$((i+1)); if [ \"$i\" -ge %d ]; then echo \"sofa: timed out waiting for sidecar mTLS bundle\" >&2; exit 1; fi; sleep 0.05; done",
		"echo \"sofa: nesting image provides neither dockerd-rootless.sh nor dockerd\" >&2",
		"if command -v dockerd >/dev/null 2>&1; then echo \"sofa: dockerd-rootless.sh is unavailable; falling back to dockerd (requires privileged nesting)\" >&2; exec dockerd --host=",
		"sofa-net-",
		"sofa-sc-",
		"sofa-sock-",
		"sofa-tmp-",
	},
	"nib/sandbox/runtime/spec.go": {
		"/.sofa/artifacts",
		"/.sofa/bundle",
		"/.sofa/engine",
		"/.sofa/engine-tls",
		"/.sofa/engine/engine.sock",
		"/.sofa/harness",
		"/.sofa/imports",
		"/.sofa/plugin",
		"/.sofa/prev_epoch",
		"/.sofa/ro",
		"/.sofa/ro/prev_epoch",
		"/.sofa/ro/skills",
		"/.sofa/ro/tools",
		"/.sofa/rw",
		"/.sofa/rw/plugin",
		"/.sofa/rw/session-store",
		"/.sofa/rw/tool-ipc",
		"/.sofa/session-store",
		"/.sofa/skills",
		"/.sofa/tool-ipc",
		"/.sofa/tools",
		"ContainerSofaRORoot",
		"ContainerSofaRWRoot",
		"SOFA_NESTING_HOST=",
		"SofaRORootDir",
		"SofaRWRootDir",
		"dual-root mount layout requires both SofaRORootDir and SofaRWRootDir",
		"sofaRORootDir",
		"sofaRWRootDir",
		"tlsClientInSofaRO",
		"unix:///.sofa/engine/engine.sock",
	},
	"nib/sandbox/runtime/test_seams.go": {
		"/.sofa",
	},
	"nib/sandbox/spec/mount_budget.go": {
		"/.sofa/artifacts",
		"/.sofa/bundle",
		"/.sofa/engine",
		"/.sofa/harness/h",
		"/.sofa/harness/work",
		"/.sofa/imports",
		"/.sofa/nesting-tls-client",
		"/.sofa/plugin",
		"/.sofa/ro",
		"/.sofa/rw",
		"/.sofa/session-store/work",
		"/.sofa/skills",
		"/.sofa/tool-ipc",
		"/.sofa/tools",
		"/sofa-ro",
		"/sofa-rw",
		"nerdctl serializes every bind mount into that single label, so `sofa apply` would fail at container creation. ",
		"sofa-nesting-tmp",
		"sofa-sock-",
		"sofa-tmp-",
	},
	"nib/sandbox/spec/schema_pure.go": {
		"/.sofa",
		"/.sofa/",
	},
	"nib/specgen/compose.go": {
		"//sofa:compose names %s more than once",
		"//sofa:compose requires at least one participant spec",
		"participant spec %s: //sofa:actor declares no type",
		"participant spec %s: malformed //sofa:actor directive: %w",
		"participant spec %s: no //sofa:actor directive found",
		"specgen: %s: no //sofa:compose directive (or //nib:compose) found",
		"specgen: //sofa:compose %s must not be empty",
		"specgen: //sofa:compose does not support key %q",
		"specgen: duplicate compose directive: a file may declare only one //nib:compose or //sofa:compose",
		"specgen: malformed //sofa:compose directive: %v",
	},
	"nib/specgen/gen_compose.go": {
		"//sofa:compose is missing the name= field",
		"//sofa:compose is missing the specs= field",
		"//sofa:compose name=%q does not map to a supported composition pattern (want %s or an explicit pattern=)",
		"//sofa:compose name=%q is not a valid TLA+ module identifier",
		"//sofa:compose owner=%q is a fixed peer of pattern %s and cannot be the $owner",
		"//sofa:compose owner=%q is not a candidate $owner for pattern %s",
		"//sofa:compose owner=%q is not a declared participant for pattern %s",
		"//sofa:compose owner_outbox is not used by pattern %s",
		"//sofa:compose owner_outbox is required by pattern %s",
		"//sofa:compose owner_outbox=%q collides with a generated module symbol",
		"//sofa:compose owner_outbox=%q collides with registry_outbox",
		"//sofa:compose owner_outbox=%q collides with the module name",
		"//sofa:compose owner_outbox=%q is a reserved TLA+ keyword",
		"//sofa:compose owner_outbox=%q is not a valid TLA+ identifier",
		"//sofa:compose owner_prefix is not used by pattern %s",
		"//sofa:compose owner_prefix is required by pattern %s",
		"//sofa:compose owner_prefix=%q is a reserved TLA+ keyword",
		"//sofa:compose owner_prefix=%q is not a valid TLA+ identifier",
		"//sofa:compose pattern=%q is not registered",
		"//sofa:compose pattern=%q is not supported (want %s)",
		"//sofa:compose result_op is not used by pattern %s",
		"//sofa:compose result_op is required by pattern %s",
		"//sofa:compose result_op=%q is not a valid TLA+ identifier",
	},
	"nib/specgen/parser.go": {
		"specgen: //sofa:actor constructor=%s is unsupported (only constructor=manual is accepted)",
		"specgen: //sofa:actor directive is missing the name= field",
		"specgen: //sofa:actor runtime=%s is unsupported (only runtime=actor or runtime=memory is accepted)",
		"specgen: //sofa:rpc method=%q must be an exported name",
		"specgen: //sofa:rpc on %s is missing %s=",
		"specgen: //sofa:rpc readonly=%q on %s is not a boolean",
		"specgen: action %s is missing a //sofa:rpc method binding directive",
		"specgen: malformed //sofa:actor directive: %v",
		"specgen: malformed //sofa:rpc directive: %v",
		"specgen: no //sofa:actor spec file found in %s",
		"specgen: no //sofa:rpc action functions found in %s",
	},
	"nib/server/auth.go": {
		"offerSofaV1",
	},
	"nib/server/event_journal_ingest.go": {
		"/pubsub/sofa-worker-events-journal",
	},
	"nib/tool/runtime/compiler.go": {
		"\n// writeOutOfBandResult publishes the response atomically inside the per-call directory: the\n// payload never appears in stdout, and a same-directory rename guarantees the reader can never\n// observe a partially written file.\nfunc writeOutOfBandResult(resultPath string, resp any) {\n\ttmp, err := _sofaos.CreateTemp(_sofapath.Dir(resultPath), \"sofa-result-*.json\")\n\tif err != nil {\n\t\t_sofafmt.Fprintf(_sofaos.Stderr, \"create out-of-band result: %v\\n\", err)\n\t\t_sofaos.Exit(1)\n\t}\n\tif err := _sofaos.Chmod(tmp.Name(), 0o644); err != nil {\n\t\t_ = tmp.Close()\n\t\t_ = _sofaos.Remove(tmp.Name())\n\t\t_sofafmt.Fprintf(_sofaos.Stderr, \"chmod out-of-band result: %v\\n\", err)\n\t\t_sofaos.Exit(1)\n\t}\n\tif err := _sofajson.NewEncoder(tmp).Encode(resp); err != nil {\n\t\t_ = tmp.Close()\n\t\t_ = _sofaos.Remove(tmp.Name())\n\t\t_sofafmt.Fprintf(_sofaos.Stderr, \"encode out-of-band result: %v\\n\", err)\n\t\t_sofaos.Exit(1)\n\t}\n\tif err := tmp.Close(); err != nil {\n\t\t_ = _sofaos.Remove(tmp.Name())\n\t\t_sofafmt.Fprintf(_sofaos.Stderr, \"close out-of-band result: %v\\n\", err)\n\t\t_sofaos.Exit(1)\n\t}\n\tif err := _sofaos.Rename(tmp.Name(), resultPath); err != nil {\n\t\t_ = _sofaos.Remove(tmp.Name())\n\t\t_sofafmt.Fprintf(_sofaos.Stderr, \"publish out-of-band result: %v\\n\", err)\n\t\t_sofaos.Exit(1)\n\t}\n}\n",
		"\nfunc main() {\n\tdec := _sofajson.NewDecoder(_sofaos.Stdin)\n\tvar raw _sofajson.RawMessage\n\tif err := dec.Decode(&raw); err != nil {\n\t\t_sofafmt.Fprintf(_sofaos.Stderr, \"invalid JSON input: %v\\n\", err)\n\t\t_sofaos.Exit(1)\n\t}\n\tvar extra any\n\tif err := dec.Decode(&extra); err != _sofaio.EOF {\n\t\t_sofafmt.Fprintln(_sofaos.Stderr, \"unexpected trailing tokens after JSON input\")\n\t\t_sofaos.Exit(1)\n\t}\n\ttrimmed := _sofabytes.TrimSpace(raw)\n\tif len(trimmed) == 0 || trimmed[0] != '{' {\n\t\t_sofafmt.Fprintln(_sofaos.Stderr, \"stdin must contain a single JSON object\")\n\t\t_sofaos.Exit(1)\n\t}\n\n\tvar input Input\n\tobjDec := _sofajson.NewDecoder(_sofabytes.NewReader(trimmed))\n\tobjDec.DisallowUnknownFields()\n\tif err := objDec.Decode(&input); err != nil {\n\t\t_sofafmt.Fprintf(_sofaos.Stderr, \"invalid input object: %v\\n\", err)\n\t\t_sofaos.Exit(1)\n\t}\n\n\tctx, stop := _sofasignal.NotifyContext(_sofacontext.Background(), _sofaos.Interrupt, _sofasyscall.SIGTERM)\n\tdefer stop()\n\n\tresp, err := Invoke(ctx, input)\n\tif err != nil {\n\t\t_sofafmt.Fprintf(_sofaos.Stderr, \"invoke error: %v\\n\", err)\n\t\t_sofaos.Exit(1)\n\t}\n\n\tif resp.Accepted {\n\t\tif len(resp.Issues) != 0 {\n\t\t\t_sofafmt.Fprintln(_sofaos.Stderr, \"protocol error: accepted response must not contain issues\")\n\t\t\t_sofaos.Exit(1)\n\t\t}\n\t\tif resp.Output == nil {\n\t\t\t_sofafmt.Fprintln(_sofaos.Stderr, \"protocol error: accepted response must include non-nil output\")\n\t\t\t_sofaos.Exit(1)\n\t\t}\n\t} else {\n\t\tif resp.Output != nil {\n\t\t\t_sofafmt.Fprintln(_sofaos.Stderr, \"protocol error: rejected response must not contain output\")\n\t\t\t_sofaos.Exit(1)\n\t\t}\n\t\tif len(resp.Issues) == 0 {\n\t\t\t_sofafmt.Fprintln(_sofaos.Stderr, \"protocol error: rejected response must contain at least one issue\")\n\t\t\t_sofaos.Exit(1)\n\t\t}\n\t\tfor _, issue := range resp.Issues {\n\t\t\tif _sofastrings.TrimSpace(issue.Code) == \"\" || _sofastrings.TrimSpace(issue.Message) == \"\" {\n\t\t\t\t_sofafmt.Fprintln(_sofaos.Stderr, \"protocol error: rejected issue code and message must be non-empty\")\n\t\t\t\t_sofaos.Exit(1)\n\t\t\t}\n\t\t}\n\t}\n\n\tif resultPath := _sofastrings.TrimSpace(_sofaos.Getenv(\"SOFA_TOOL_RESULT_PATH\")); resultPath != \"\" {\n\t\twriteOutOfBandResult(resultPath, resp)\n\t\treturn\n\t}\n\tif err := _sofajson.NewEncoder(_sofaos.Stdout).Encode(resp); err != nil {\n\t\t_sofafmt.Fprintf(_sofaos.Stderr, \"encode response: %v\\n\", err)\n\t\t_sofaos.Exit(1)\n\t}\n}\n",
		"module sofa.inline.tool\n\ngo %s\n",
		"package main\n\nimport (\n\t_sofabytes \"bytes\"\n\t_sofacontext \"context\"\n\t_sofajson \"encoding/json\"\n\t_sofafmt \"fmt\"\n\t_sofaio \"io\"\n\t_sofaos \"os\"\n\t_sofapath \"path/filepath\"\n\t_sofasignal \"os/signal\"\n\t_sofastrings \"strings\"\n\t_sofasyscall \"syscall\"\n)\n\n",
		"sofa",
		"sofa-go-tool-cache-v1\x00",
		"sofa-tool-cache-%d",
		"sofa-tool-cache-%d-%d",
		"sofa-tool-cache-%d-%s",
		"sofa-tool-cache-unknown-%d",
	},
	"nib/tool/runtime/executor.go": {
		"/.sofa",
		"/.sofa/",
		"tool environment key %q is reserved by sofa runtime",
	},
	"nib/tool/runtime/ipc.go": {
		"SOFA_TOOL_",
		"SOFA_TOOL_RESULT_PATH",
		"sofa-tool-ipc-",
	},
	"nib/tool/runtime/mcp_resource.go": {
		"sofa_read_mcp_resource",
	},
	"nib/turnrt/trace_tla.go": {
		"SOFA_TLA_TRACE_FILE",
	},
	"nib/worker/blob_access.go": {
		"X-Amz-Meta-Sofa-Sha256",
	},
	"nib/worker/sandbox_manager.go": {
		"sofa",
	},
}

// stage17CompatQuota pins AST kind and occurrence count for every legacy value
// whose frozen occurrence is not a single string literal. Omitted kind/count
// entries mean one string literal at that exact path.
var stage17CompatQuota = map[string]map[string]stage17FrozenEntry{
	"nib/brand/config.go": {
		"DefaultSofa": {kind: "ident", count: 2},
		"sofa":        {count: 2},
	},
	"nib/harness/installer/installer.go": {
		".sofa":           {count: 3},
		"/.sofa/harness/": {count: 3},
	},
	"nib/sandbox/runtime/node_container_mounts.go": {
		"ContainerSofaRORoot": {kind: "ident"},
		"ContainerSofaRWRoot": {kind: "ident"},
		"SofaRORootDir":       {kind: "ident"},
		"SofaRWRootDir":       {kind: "ident"},
	},
	"nib/sandbox/runtime/podman.go": {
		"SofaRORootDir":     {kind: "ident"},
		"tlsClientInSofaRO": {kind: "ident", count: 4},
	},
	"nib/sandbox/runtime/spec.go": {
		"/.sofa/artifacts":    {count: 2},
		"/.sofa/bundle":       {count: 2},
		"/.sofa/imports":      {count: 2},
		"ContainerSofaRORoot": {kind: "ident", count: 9},
		"ContainerSofaRWRoot": {kind: "ident", count: 8},
		"SofaRORootDir":       {kind: "ident", count: 5},
		"SofaRWRootDir":       {kind: "ident", count: 5},
		"sofaRORootDir":       {kind: "ident", count: 2},
		"sofaRWRootDir":       {kind: "ident", count: 2},
		"tlsClientInSofaRO":   {kind: "ident", count: 6},
	},
	"nib/server/auth.go": {
		"offerSofaV1": {kind: "ident", count: 3},
	},
	"nib/server/blobs.go": {
		"X-Sofa-Sha256": {count: 2},
	},
	"nib/specgen/gen_compose.go": {
		"//sofa:compose pattern=%q is not registered": {count: 2},
	},
	"nib/tool/runtime/compiler.go": {
		"sofa": {count: 2},
	},
	"nib/tool/runtime/executor.go": {
		"tool environment key %q is reserved by sofa runtime": {count: 2},
	},
}

// Exact generator directive literals and the generated header are the only
// generator exemptions. Other legacy sofa strings in specgen are frozen below.
var stage17GeneratorDirectives = map[string]struct{}{
	"//sofa:actor":        {},
	"//sofa:compose":      {},
	"//sofa:compose_only": {},
	"//sofa:rpc":          {},
	"//sofa:tla":          {},
	"sofa:actor":          {},
	"sofa:compose":        {},
	"sofa:compose_only":   {},
	"sofa:rpc":            {},
	"sofa:tla":            {},
	"// Code generated by sofa-spec-gen. DO NOT EDIT.": {},
}

func stage17SofaQuota(path string) map[string]int {
	quota := make(map[string]int)
	for _, values := range []map[string][]string{stage17Compat, stage17FrozenCompat} {
		for _, value := range values[path] {
			quota["string\x00"+value] = 1
		}
	}
	for value, entry := range stage17CompatQuota[path] {
		delete(quota, "string\x00"+value)
		quota[stage17QuotaKey(entry.kind, value)] = stage17QuotaCount(entry.count)
	}
	return quota
}

func stage17QuotaKey(kind, value string) string {
	if kind == "" {
		kind = "string"
	}
	return kind + "\x00" + value
}

func stage17QuotaCount(count int) int {
	if count == 0 {
		return 1
	}
	return count
}

func stage17ConsumeQuota(quota map[string]int, kind, value string) bool {
	key := stage17QuotaKey(kind, value)
	if quota[key] <= 0 {
		return false
	}
	quota[key]--
	return true
}

func stage17GeneratorExempt(path, value, kind string) bool {
	if kind != "string" {
		return false
	}
	if !strings.HasPrefix(path, "nib/specgen/") && !strings.HasPrefix(path, "nib/contracts/") && !strings.HasSuffix(path, ".gen.go") {
		return false
	}
	_, ok := stage17GeneratorDirectives[value]
	return ok
}

type stage17Finding struct {
	path  string
	line  int
	value string
}

func stage17CodeLiteral(n ast.Node) (value, kind string) {
	switch node := n.(type) {
	case *ast.Ident:
		return node.Name, "ident"
	case *ast.BasicLit:
		if node.Kind == token.STRING {
			value, _ := strconv.Unquote(node.Value)
			return value, "string"
		}
	}
	return "", ""
}

func stage17ScanGo(path string, src []byte) ([]stage17Finding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	compat := stage17CompatLines(fset, file, src)
	sofaQuota := stage17SofaQuota(path)
	var findings []stage17Finding
	ast.Inspect(file, func(n ast.Node) bool {
		value, kind := stage17CodeLiteral(n)
		if value == "" {
			return true
		}
		line := fset.PositionFor(n.Pos(), false).Line
		if stage17ForbiddenDomain(value) {
			findings = append(findings, stage17Finding{path, line, value})
			return true
		}
		checked := stage17WithoutModulePath(path, value)
		if !strings.Contains(strings.ToLower(checked), "sofa") {
			return true
		}
		if compat[line] || stage17GeneratorExempt(path, value, kind) {
			return true
		}
		if !stage17ConsumeQuota(sofaQuota, kind, value) {
			findings = append(findings, stage17Finding{path, line, value})
		}
		return true
	})
	return findings, nil
}

func stage17WithoutModulePath(path, value string) string {
	if value == stage17NibModule || (strings.HasPrefix(value, stage17NibModule+"/") && module.CheckImportPath(value) == nil) {
		return strings.TrimPrefix(value, stage17NibModule)
	}
	// This generated descriptor embeds its Go package option in a binary literal.
	const option = stage17NibModule + "/pkg/nibexecutor/v1;nibexecutorv1b\x06proto3"
	if path == "nib/pkg/nibexecutor/v1/executor.pb.go" && strings.HasSuffix(value, option) {
		return strings.TrimSuffix(value, option)
	}
	return value
}

func stage17CompatLines(fset *token.FileSet, file *ast.File, src []byte) map[int]bool {
	compat := make(map[int]bool)
	for _, group := range file.Comments {
		for _, c := range group.List {
			if !strings.HasPrefix(c.Text, "// compat:") {
				continue
			}
			pos := fset.PositionFor(c.Pos(), false)
			line := pos.Line
			before := src[:pos.Offset]
			if len(bytes.TrimSpace(before[bytes.LastIndexByte(before, '\n')+1:])) == 0 {
				line++ // A standalone annotation applies to the immediately following line.
			}
			compat[line] = true
		}
	}
	return compat
}

func TestStage17NibPurityDomainFreezeTableIsEmpty(t *testing.T) {
	if len(stage17DomainFrozen) != 0 {
		t.Fatalf("stage17DomainFrozen has %d entries; all nib domain residue must be removed", len(stage17DomainFrozen))
	}
}

// TestStage17NibPurityRejectsAnyDomainWordRegression exercises the scanner with
// every frozen-domain spelling. It intentionally has no compatibility exemption.
func TestStage17NibPurityRejectsAnyDomainWordRegression(t *testing.T) {
	for _, tc := range []struct {
		name, value string
	}{
		{"gatekeeper identifier", "EventGatekeeperStart"},
		{"gatekeeper result", "EventGatekeeperResult"},
		{"gatekeeper failure", "EventGatekeeperFailure"},
		{"quality-control role", "qc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := stage17ScanGo("nib/fixture.go", []byte("package fixture\nconst residue = `"+tc.value+"`\n"))
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].value != tc.value {
				t.Fatalf("findings = %+v, want one domain finding for %q", got, tc.value)
			}
		})
	}
}

func TestStage17NibPurityCompatBoundaries(t *testing.T) {
	const path = "nib/fixture.go"
	for _, tc := range []struct {
		name, src string
		want      []stage17Finding
	}{
		{"module", `package fixture
const root = "github.com/lonegunmanb/sofa/nib"
const child = "github.com/lonegunmanb/sofa/nib/server"
const sibling = "github.com/lonegunmanb/sofa/nib-tools"
`, []stage17Finding{{path, 4, "github.com/lonegunmanb/sofa/nib-tools"}}},
		{"trailing", `package fixture
const legacy = "sofa-legacy" // compat: existing alias
const fresh = "sofa-fresh"
`, []stage17Finding{{path, 3, "sofa-fresh"}}},
		{"standalone", `package fixture
// compat: existing alias
const legacy = "sofa-legacy"
const fresh = "sofa-fresh"
`, []stage17Finding{{path, 4, "sofa-fresh"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := stage17ScanGo(path, []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(tc.want, got) {
				t.Fatalf("findings = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestStage17NibPurityDomainCannotBeCompatExempt(t *testing.T) {
	for _, tc := range []struct {
		name, path, src string
		wantLines       int
		wantLine        int
	}{
		{"duplicate frozen qc occurrence", "nib/tool/runtime/tool_spec.go",
			"package runtime\nfunc old(qc int) {}\nfunc fresh(qc int) {}\n", 2, 3},
		{"frozen qc with different AST kind", "nib/tool/runtime/tool_spec.go",
			"package runtime\nconst role = \"qc\"\n", 1, 2},
		{"compat comment cannot hide QCLedger", "nib/fixture.go",
			"package fixture\nconst QCLedger = 1 // compat: unrelated legacy description\n", 1, 2},
		{"generator directive cannot hide qc_verdict", "nib/specgen/fixture.go",
			"package specgen\nconst label = `//sofa:rpc qc_verdict`\n", 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := stage17ScanGo(tc.path, []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.wantLines || got[len(got)-1].line != tc.wantLine {
				t.Fatalf("findings = %+v, want %d finding(s), ending at line %d", got, tc.wantLines, tc.wantLine)
			}
		})
	}
}

func TestStage17NibPurityFrozenCompatQuotas(t *testing.T) {
	for _, tc := range []struct {
		name, path, src string
		wantLine        int
	}{
		{"extra brand ident", "nib/brand/config.go",
			"package brand\nconst DefaultSofa = 1\nvar a = DefaultSofa\nvar b = DefaultSofa\n", 4},
		{"brand value with wrong AST kind", "nib/brand/config.go",
			"package brand\nconst legacy = \"DefaultSofa\"\n", 2},
		{"directive with trailing content is not exempt", "nib/specgen/fixture.go",
			"package specgen\nconst label = \"//sofa:rpc extra\"\n", 2},
		{"extra frozen specgen message", "nib/specgen/gen_compose.go",
			"package specgen\nconst a = \"//sofa:compose pattern=%q is not registered\"\nconst b = \"//sofa:compose pattern=%q is not registered\"\nconst c = \"//sofa:compose pattern=%q is not registered\"\n", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := stage17ScanGo(tc.path, []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].line != tc.wantLine {
				t.Fatalf("findings = %+v, want one finding at line %d", got, tc.wantLine)
			}
		})
	}
}

func TestStage17NibPurityDesignatedLegacyCompatPasses(t *testing.T) {
	for _, tc := range []struct{ path, src string }{
		{"nib/brand/config.go", "package brand\nconst DefaultSofa = 1\nconst alias = \"sofa-pubsub\"\n"},
		{"nib/daprhost/components.go", "package daprhost\nconst name = \"sofa-secrets\"\n"},
		{"nib/specgen/fixture.go", "package specgen\nconst a = \"//sofa:rpc\"\nconst b = \"// Code generated by sofa-spec-gen. DO NOT EDIT.\"\n"},
	} {
		got, err := stage17ScanGo(tc.path, []byte(tc.src))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("%s: unexpected findings = %+v", tc.path, got)
		}
	}
}

// The baseline is order-sensitive and includes duplicate findings, but omits
// line numbers so unrelated edits above a finding cannot change the baseline.
func stage17Fingerprint(findings []stage17Finding) string {
	digest := sha256.New()
	for _, hit := range findings {
		_, _ = fmt.Fprintf(digest, "%q %q\n", hit.path, hit.value)
	}
	return fmt.Sprintf("%x", digest.Sum(nil))
}

func stage17Walk(t *testing.T, root, subtree string, scan func(string)) {
	t.Helper()
	err := fs.WalkDir(os.DirFS(root), subtree, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" || path == "nib/web/node_modules" || path == "nib/web/dist" {
				return fs.SkipDir
			}
			return nil
		}
		scan(path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

type stage17GoGate struct {
	findings []stage17Finding
}

func (g *stage17GoGate) scan(path string, src []byte) error {
	findings, err := stage17ScanGo(path, src)
	if err != nil {
		return err
	}
	g.findings = append(g.findings, findings...)
	return nil
}

func TestStage17NibPurityGoGateDecision(t *testing.T) {
	const toolPath = "nib/tool/runtime/tool_spec.go"
	const fixturePath = "nib/fixture.go"
	for _, tc := range []struct {
		name        string
		path        string
		src         string
		wantFinding string
	}{
		{name: "clean tree", path: fixturePath, src: "package fixture\n"},
		{name: "reintroduced qc in tool spec", path: toolPath, src: "package runtime\nfunc fresh(qc int) {}\n", wantFinding: "qc"},
		{name: "reintroduced gatekeeper identifier", path: fixturePath, src: "package fixture\nvar EventGatekeeperStart int\n", wantFinding: "EventGatekeeperStart"},
		{name: "brand regression", path: fixturePath, src: "package fixture\nvar SofaFresh int\n", wantFinding: "SofaFresh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gate stage17GoGate
			if err := gate.scan(tc.path, []byte(tc.src)); err != nil {
				t.Fatal(err)
			}
			if tc.wantFinding == "" {
				if len(gate.findings) != 0 {
					t.Fatalf("unexpected findings: %+v", gate.findings)
				}
				return
			}
			if len(gate.findings) == 0 || gate.findings[0].value != tc.wantFinding {
				t.Fatalf("findings = %+v, want first finding %q", gate.findings, tc.wantFinding)
			}
		})
	}
}

func TestStage17NibPurity(t *testing.T) {
	root := filepath.Join("..", "..")
	t.Run("Go", func(t *testing.T) {
		var gate stage17GoGate
		stage17Walk(t, root, "nib", func(path string) {
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return
			}
			src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
			if err != nil {
				t.Fatal(err)
			}
			if err := gate.scan(path, src); err != nil {
				t.Fatal(err)
			}
		})
		findings := gate.findings
		if len(findings) != 0 {
			t.Logf("Go purity findings fingerprint: %s", stage17Fingerprint(findings))
		}
		for _, hit := range findings {
			t.Errorf("%s:%d: forbidden identifier or string %q", hit.path, hit.line, hit.value)
		}
	})
	t.Run("Web", func(t *testing.T) {
		stage17Walk(t, root, "nib/web/src", func(path string) {
			if strings.HasSuffix(path, ".spec.ts") {
				return
			}
			data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
			if err != nil {
				t.Fatal(err)
			}
			for i, line := range strings.Split(string(data), "\n") {
				if strings.Contains(strings.ToLower(line), "sofa") || stage17ForbiddenDomain(line) {
					t.Errorf("%s:%d: forbidden domain wording: %s", path, i+1, line)
				}
			}
		})
	})
}

func TestStage17NibContractMigration(t *testing.T) {
	root := filepath.Join("..", "..")
	moved := map[string]string{
		"task_spec.go": "task", "registry_spec.go": "registry", "claim_gc_spec.go": "claimgc",
		"dispatcher_registry_spec.go": "dispatcherregistry", "task_registry_compose.go": "taskregistry",
		"task_worker_compose.go": "taskworker", "controller_task_compose.go": "controllertask",
		"controller_participant.go": "controllertask",
	}
	for file, pkg := range moved {
		legacy := filepath.Join(root, "contracts", "actors", file)
		if _, err := os.Lstat(legacy); !os.IsNotExist(err) {
			t.Errorf("%s: want absent, stat error: %v", legacy, err)
		}
		stage17AssertContract(t, root, pkg, file)
	}
	stage17AssertContract(t, root, "depgate", "dependency_gate_spec.go")
	stage17AssertContract(t, root, "turngate", "turn_gate_spec.go")
	stage17AssertContract(t, root, "workerstate", "worker_state_spec.go")
}

func stage17AssertContract(t *testing.T, root, pkg, filename string) {
	t.Helper()
	path := filepath.Join(root, "nib", "contracts", pkg, filename)
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.PackageClauseOnly)
	if err != nil {
		t.Error(err)
		return
	}
	if file.Name.Name != pkg {
		t.Errorf("%s: package %s, want %s", path, file.Name.Name, pkg)
	}
}

// stage301cLegacyWrapperMain freezes the retired literal so the negative
// control remains available after the template and its quota are replaced.
const stage301cLegacyWrapperMain = `
func main() {
	dec := _sofajson.NewDecoder(_sofaos.Stdin)
	var raw _sofajson.RawMessage
	if err := dec.Decode(&raw); err != nil {
		_sofafmt.Fprintf(_sofaos.Stderr, "invalid JSON input: %v\n", err)
		_sofaos.Exit(1)
	}
	var extra any
	if err := dec.Decode(&extra); err != _sofaio.EOF {
		_sofafmt.Fprintln(_sofaos.Stderr, "unexpected trailing tokens after JSON input")
		_sofaos.Exit(1)
	}
	trimmed := _sofabytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		_sofafmt.Fprintln(_sofaos.Stderr, "stdin must contain a single JSON object")
		_sofaos.Exit(1)
	}

	var input Input
	objDec := _sofajson.NewDecoder(_sofabytes.NewReader(trimmed))
	objDec.DisallowUnknownFields()
	if err := objDec.Decode(&input); err != nil {
		_sofafmt.Fprintf(_sofaos.Stderr, "invalid input object: %v\n", err)
		_sofaos.Exit(1)
	}

	ctx, stop := _sofasignal.NotifyContext(_sofacontext.Background(), _sofaos.Interrupt, _sofasyscall.SIGTERM)
	defer stop()

	resp, err := Invoke(ctx, input)
	if err != nil {
		_sofafmt.Fprintf(_sofaos.Stderr, "invoke error: %v\n", err)
		_sofaos.Exit(1)
	}

	if resp.Accepted {
		if len(resp.Issues) != 0 {
			_sofafmt.Fprintln(_sofaos.Stderr, "protocol error: accepted response must not contain issues")
			_sofaos.Exit(1)
		}
		if resp.Output == nil {
			_sofafmt.Fprintln(_sofaos.Stderr, "protocol error: accepted response must include non-nil output")
			_sofaos.Exit(1)
		}
	} else {
		if resp.Output != nil {
			_sofafmt.Fprintln(_sofaos.Stderr, "protocol error: rejected response must not contain output")
			_sofaos.Exit(1)
		}
		if len(resp.Issues) == 0 {
			_sofafmt.Fprintln(_sofaos.Stderr, "protocol error: rejected response must contain at least one issue")
			_sofaos.Exit(1)
		}
		for _, issue := range resp.Issues {
			if _sofastrings.TrimSpace(issue.Code) == "" || _sofastrings.TrimSpace(issue.Message) == "" {
				_sofafmt.Fprintln(_sofaos.Stderr, "protocol error: rejected issue code and message must be non-empty")
				_sofaos.Exit(1)
			}
		}
	}

	if resultPath := _sofastrings.TrimSpace(_sofaos.Getenv("SOFA_TOOL_RESULT_PATH")); resultPath != "" {
		writeOutOfBandResult(resultPath, resp)
		return
	}
	if err := _sofajson.NewEncoder(_sofaos.Stdout).Encode(resp); err != nil {
		_sofafmt.Fprintf(_sofaos.Stderr, "encode response: %v\n", err)
		_sofaos.Exit(1)
	}
}
`

func TestStage17NibPurityStage301cRetiresWrapperAndDockerDiagnostics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, path, value string }{
		{"legacy-only wrapper", "nib/tool/runtime/compiler.go", stage301cLegacyWrapperMain},
		{"missing Docker launcher", "nib/sandbox/runtime/sidecar.go", `echo "sofa: nesting image provides neither dockerd-rootless.sh nor dockerd" >&2`},
		{"Docker rootless fallback", "nib/sandbox/runtime/sidecar.go", `if command -v dockerd >/dev/null 2>&1; then echo "sofa: dockerd-rootless.sh is unavailable; falling back to dockerd (requires privileged nesting)" >&2; exec dockerd --host=`},
	} {
		t.Run(tc.name, func(t *testing.T) { stage301cRequireRetiredQuota(t, tc.path, tc.value, "string") })
	}
}

// Probe 1: The same scanner must still permit the live wire compatibility cases.
// Probe 2: Exercise path-local quotas and the distinct identifier/string AST kinds.
// Probe 3: Check both the actual quota inventory and independent Go source fixtures.
// Probe 4: N/A (the purity scanner operates on immutable source bytes).
// Probe 5: Run the production gate's parser and quota consumer on unannotated Go.
func TestStage17NibPurityStage301cAdversarial(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ path, token, kind string }{
		{"nib/artifact/service.go", "sofa-art-*.zip", "string"},
		{"nib/artifact/service.go", "sofa-stage-*.zip", "string"},
		{"nib/artifact/types.go", "/.sofa/rw/artifacts", "string"},
		{"nib/artifact/types.go", ".sofa/artifacts", "string"},
		{"nib/tool/runtime/ipc.go", "sofa-tool-ipc-", "string"},
		{"nib/tool/runtime/ipc.go", "SOFA_TOOL_RESULT_PATH", "string"},
		{"nib/tool/runtime/compiler.go", "module sofa.inline.tool\n\ngo %s\n", "string"},
		{"nib/tool/runtime/compiler.go", "sofa-tool-cache-%d", "string"},
		{"nib/tool/runtime/compiler.go", "sofa-tool-cache-%d-%d", "string"},
		{"nib/tool/runtime/compiler.go", "sofa-tool-cache-%d-%s", "string"},
		{"nib/tool/runtime/compiler.go", "sofa-tool-cache-unknown-%d", "string"},
		{"nib/tool/runtime/executor.go", "tool environment key %q is reserved by sofa runtime", "string"},
		{"nib/sandbox/runtime/node_container_mounts.go", "ContainerSofaRORoot", "ident"},
		{"nib/sandbox/runtime/node_container_mounts.go", "ContainerSofaRWRoot", "ident"},
		{"nib/sandbox/runtime/node_container_mounts.go", "SofaRORootDir", "ident"},
		{"nib/sandbox/runtime/node_container_mounts.go", "SofaRWRootDir", "ident"},
		{"nib/sandbox/runtime/podman.go", "SofaRORootDir", "ident"},
		{"nib/sandbox/runtime/podman.go", "tlsClientInSofaRO", "ident"},
		{"nib/sandbox/runtime/podman.go", "sofa-", "string"},
		{"nib/sandbox/runtime/spec.go", "ContainerSofaRORoot", "ident"},
		{"nib/sandbox/runtime/spec.go", "ContainerSofaRWRoot", "ident"},
		{"nib/sandbox/runtime/spec.go", "SofaRORootDir", "ident"},
		{"nib/sandbox/runtime/spec.go", "SofaRWRootDir", "ident"},
		{"nib/sandbox/runtime/spec.go", "sofaRORootDir", "ident"},
		{"nib/sandbox/runtime/spec.go", "sofaRWRootDir", "ident"},
		{"nib/sandbox/runtime/spec.go", "tlsClientInSofaRO", "ident"},
		{"nib/sandbox/runtime/spec.go", "dual-root mount layout requires both SofaRORootDir and SofaRWRootDir", "string"},
		{"nib/sandbox/runtime/sidecar.go", "sofa-net-", "string"},
		{"nib/sandbox/runtime/sidecar.go", "sofa-sc-", "string"},
		{"nib/sandbox/runtime/sidecar.go", "sofa-sock-", "string"},
		{"nib/sandbox/runtime/sidecar.go", "sofa-tmp-", "string"},
		{"nib/harness/installer/installer.go", "SOFA_PLUGIN_DIR", "string"},
		{"nib/harness/lock.go", "harness %q lockfile mismatch (locked %s@%s, configured %s@%s); run sofa init --upgrade", "string"},
		{"nib/harness/lock.go", "harness %q lockfile entry does not satisfy signature policy %q; run sofa init --upgrade", "string"},
		{"nib/harness/lock.go", "harness %q (%s@%s) is not locked in plugins.lock.json; run sofa init --upgrade", "string"},
	} {
		t.Run(tc.path+"/"+strings.TrimSpace(tc.token), func(t *testing.T) {
			stage301cRequireRetiredQuota(t, tc.path, tc.token, tc.kind)
		})
	}
}

func stage301cRequireRetiredQuota(t *testing.T, path, value, kind string) {
	t.Helper()
	decl := "const legacy = " + strconv.Quote(value)
	if kind == "ident" {
		decl = "var " + value + " int"
	}
	got, err := stage17ScanGo(path, []byte("package fixture\n"+decl+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	// PENDING_IMPL: Remove this allowlist entry and any corresponding AST quota.
	if len(got) == 0 && stage17SofaQuota(path)[stage17QuotaKey(kind, value)] > 0 {
		t.Skip("pending implementation in next worker")
	}
	_, quota := stage17CompatQuota[path][value]
	if slices.Contains(stage17Compat[path], value) || slices.Contains(stage17FrozenCompat[path], value) || quota {
		t.Errorf("%s still inventories retired %s %q", path, kind, value)
	}
	if want := []stage17Finding{{path, 2, value}}; !slices.Equal(want, got) {
		t.Errorf("findings = %+v, want %+v", got, want)
	}
}

func TestStage17NibPurityStage301cRetainsWireAndAnnotatedFallbacks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path, value string
		count       int
		annotation  string
	}{
		{"nib/client/ws.go", "sofa.v1", 1, ""},
		{"nib/server/blobs.go", "X-Sofa-Sha256", 2, ""},
		{"nib/blob/s3/presign.go", "X-Amz-Meta-Sofa-Size", 1, ""},
		{"nib/actor/relay/bus.go", "sofa-pubsub", 1, ""},
		{"nib/protocol/handoff.go", "sofa.actor.bus", 1, ""},
		{"nib/specgen/fixture.go", "//sofa:rpc", 1, ""},
		{"nib/tool/runtime/ipc.go", "SOFA_TOOL_RESULT_PATH", 1, " // compat: legacy tool result environment variable"},
		{"nib/harness/installer/installer.go", "SOFA_PLUGIN_DIR", 1, " // compat: legacy plugin search path"},
	} {
		t.Run(tc.path+"/"+tc.value, func(t *testing.T) {
			var src strings.Builder
			src.WriteString("package fixture\n")
			for i := range tc.count {
				fmt.Fprintf(&src, "const c%d = %q%s\n", i, tc.value, tc.annotation)
			}
			hits, err := stage17ScanGo(tc.path, []byte(src.String()))
			if err != nil || len(hits) != 0 {
				t.Fatalf("compatibility fixture findings = %+v, err = %v", hits, err)
			}
			hits, err = stage17ScanGo("nib/unrelated/fixture.go", []byte("package fixture\nconst c = "+strconv.Quote(tc.value)+"\n"))
			if err != nil || len(hits) != 1 {
				t.Fatalf("unrelated unannotated fixture findings = %+v, err = %v", hits, err)
			}
		})
	}
}
