package uidemo

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	runnerpkg "github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/zclconf/go-cty/cty"
)

const (
	// RunIDStage12 simulates a 21-node Stage 12 nib substrate extraction pipeline mid-execution:
	// Phase 1-2 (s175..s182 + merge.phase2_join) and s184 have succeeded, s183 (epoch 2) and s185
	// (epoch 1) are actively RUNNING in parallel, and Phase 3 join + Phase 4 (s186..s192 + preserve)
	// are PENDING downstream.
	RunIDStage12 = "demo-stage12-nib-extraction"

	// Stage12RunningNodeA is the primary RUNNING worker on RunIDStage12 (multi-epoch rework in progress).
	Stage12RunningNodeA = "worker.s183"
	// Stage12RunningNodeB is the parallel RUNNING worker on RunIDStage12.
	Stage12RunningNodeB = "worker.s185"
)

type stage12SliceSpec struct {
	addr         string
	slug         string
	title        string
	harness      string
	sandbox      string
	status       run.NodeStatus
	epoch        uint64
	commitSHA    string
	baseSHA      string
	deps         []string
	completedMin int
	checkpoints  []checkpoint.CheckpointRecord
	conversation []session.ConversationEntry
	summaryMD    string
}

func makeStage12WorkerConfig(spec stage12SliceSpec) *run.WorkerConfigSummary {
	sandboxAddr := "sandbox." + spec.sandbox
	return &run.WorkerConfigSummary{
		Source:              "dispatch",
		Model:               stage12WorkerModel(spec.harness),
		Profile:             "stage12-extraction",
		ReasoningEffort:     "high",
		Sandbox:             stage12SandboxSummary(spec),
		Harness:             stage12HarnessSummary(spec),
		ModelProvider:       stage12ProviderSummary(),
		UpstreamRef:         stage12UpstreamRef(spec),
		BaseSHA:             spec.baseSHA,
		RequiredArch:        "linux/amd64",
		Permission:          "workspace_write",
		WritablePaths:       []string{"nib/**", "internal/**", "cmd/**", "tools/**", "specs/**"},
		Timeout:             "60m",
		CheckpointRounds:    4,
		CheckpointToolCalls: 25,
		CheckpointInterval:  "5m",
		MaxProtocolAttempts: 3,
		Retry:               stage12RetrySummary(),
		AllowedTools:        []string{"read_file", "edit_file", "write_file", "run_command", "sofa_post_message"},
		DisallowedTools:     []string{"git_push_force"},
		Skills:              []string{"golang-refactoring", "golang-gopls"},
		Artifacts:           []run.ArtifactDeclSummary{{Name: "summary", Type: "file"}},
		SystemPrompt:        "Follow Stage 12 nib substrate extraction rules: keep nib/ free of internal/ imports, preserve real Go type-alias facades, and verify with go run ./scripts/check-go-quality.go.",
		Prompt:              fmt.Sprintf("Implement Stage 12 Slice %s (`%s`) strictly following `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md`, and `docs/stage12/%s.md`.", strings.TrimPrefix(spec.addr, "worker.s"), spec.slug, spec.slug),
		QC:                  stage12QCSummary(sandboxAddr),
	}
}

func stage12WorkerModel(harness string) string {
	if harness == "copilot" {
		return "claude-sonnet-4"
	}
	return "gpt-5-codex"
}

func stage12UpstreamRef(spec stage12SliceSpec) string {
	if len(spec.deps) == 0 {
		return "refs/heads/main"
	}
	lastDep := spec.deps[len(spec.deps)-1]
	return "sofa/work/" + RunIDStage12 + "/" + strings.ReplaceAll(lastDep, ".", "_")
}

func stage12SandboxSummary(spec stage12SliceSpec) *run.ResolvedSandboxSummary {
	cpus := "4"
	memory := "8Gi"
	if spec.sandbox == "katacontainer" {
		memory = "8g"
	}
	return &run.ResolvedSandboxSummary{
		Address: "sandbox." + spec.sandbox,
		Runtime: spec.sandbox,
		Image:   "ghcr.io/example-org/sofa-dev:go1.27-node22",
		Network: "bridge",
		Resources: &sandboxspec.ResourcesSpec{
			CPUs:   cpus,
			Memory: memory,
		},
		Mounts: []run.SandboxMountSummary{
			{Source: "/var/cache/go-build", Target: "/root/.cache/go-build", ReadOnly: false},
		},
	}
}

func stage12HarnessSummary(spec stage12SliceSpec) *run.ResolvedHarnessSummary {
	harnessName := "sofa-harness-" + spec.harness
	return &run.ResolvedHarnessSummary{
		Address: "harness." + spec.harness,
		Name:    harnessName,
		Source:  "github.com/example-org/" + harnessName,
		Version: "0.5.0",
	}
}

func stage12ProviderSummary() *run.ResolvedProviderSummary {
	return &run.ResolvedProviderSummary{
		Address:   "model_provider.openai",
		Type:      "openai",
		Endpoint:  "https://api.openai.com/v1",
		WireAPI:   "responses",
		Transport: "http",
		APIKeyRef: "secret.WORK_MODEL_API_KEY",
	}
}

func stage12RetrySummary() *run.RetrySummary {
	return &run.RetrySummary{
		LifecycleRetries:  intPtr(2),
		ModelCallRetries:  intPtr(4),
		Interval:          "3s",
		MaxInterval:       "30s",
		ErrorMessageRegex: []string{"rate_limit_exceeded", "503 Service Unavailable"},
	}
}

func stage12QCSummary(sandboxAddr string) *run.WorkerQCSummary {
	return &run.WorkerQCSummary{
		Model:                  "claude-opus-4",
		Profile:                "stage12-qc-auditor",
		ReasoningEffort:        "high",
		ModelProvider:          "model_provider.anthropic",
		Harness:                "harness.claude",
		Sandbox:                sandboxAddr,
		Permission:             "read_only",
		MaxQCRounds:            3,
		MaxQCNegotiationRounds: 2,
		MaxGatekeeperReworks:   2,
		Criteria: map[string]string{
			"nib_boundary":     "No package under nib/ imports any internal/ package (nibboundary linter exits 0).",
			"alias_facades":    "Legacy internal/ packages expose real Go type aliases so downstream callers compile with zero behavioral drift.",
			"quality_gate":     "go run ./scripts/check-go-quality.go and targeted unit tests pass cleanly.",
			"summary_artifact": "Publish summary.md documenting moved packages, facades, and verification evidence.",
		},
		Gatekeepers: []run.GatekeeperSummary{
			{
				Name:             "go_quality_and_nibboundary",
				Command:          []string{"go", "run", "./scripts/check-go-quality.go"},
				WorkingDir:       "/workspace",
				Timeout:          "10m",
				ExpectExitCode:   0,
				RequireCleanTree: true,
			},
		},
		AllowedTools: []string{"read_file", "run_command"},
	}
}

func stage12Phase12All() []string {
	return []string{
		"worker.s175", "worker.s176", "worker.s177", "worker.s178",
		"worker.s179", "worker.s180", "worker.s181", "worker.s182",
	}
}

func stage12Phase3Base() []string {
	return append([]string{"merge.phase2_join"}, stage12Phase12All()...)
}

func stage12Phase4Base() []string {
	base := append([]string{}, stage12Phase12All()...)
	base = append(base, "worker.s183", "worker.s184", "worker.s185")
	return append([]string{"merge.phase2_join", "merge.phase3_join"}, base...)
}

func stage12WithPrev(base []string, extra ...string) []string {
	out := make([]string, 0, len(base)+len(extra))
	out = append(out, base...)
	out = append(out, extra...)
	return out
}

func stage12Slices(now time.Time) []stage12SliceSpec {
	var out []stage12SliceSpec
	out = append(out, stage12SlicesPart1(now)...)
	out = append(out, stage12SlicesPart2(now)...)
	out = append(out, stage12SlicesPart3(now)...)
	out = append(out, stage12SlicesPart4(now)...)
	out = append(out, stage12SlicesPart5(now)...)
	out = append(out, stage12SlicesPart6(now)...)
	out = append(out, stage12SlicesPart7(now)...)
	return out
}

func stage12SlicesPart1(now time.Time) []stage12SliceSpec {
	return []stage12SliceSpec{
		{
			addr:         "worker.s175",
			slug:         "175-nib-brand-protocol-redact-blob",
			title:        "nib/brand + L0 leaf packages (protocol / redact / blob)",
			harness:      "copilot",
			sandbox:      "podman",
			status:       run.StatusSucceeded,
			epoch:        1,
			commitSHA:    "1750a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c",
			baseSHA:      "0000a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c",
			deps:         nil,
			completedMin: 185,
			checkpoints: []checkpoint.CheckpointRecord{
				{
					Seq: 1, TimelineSeq: 1, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s175", FinalSHA: "1750a1b2c301", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Created nib/brand with frozen Config, DefaultSofa(), WithDefaults() plus literal assertions", "Moved internal/protocol, internal/redact, internal/blob(+presigned,s3) into nib/ with imports rewritten"},
						Decisions:    []string{"Kept nib/brand stdlib-only so every upper nib layer can depend on it without cycles"},
						TestEvidence: []string{"go test ./nib/brand/... ./nib/protocol/... ./nib/redact/... ./nib/blob/... PASS"},
						NextSteps:    []string{"Replace legacy internal packages with real Go type-alias facades"},
					},
				},
				{
					Seq: 2, TimelineSeq: 2, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s175", FinalSHA: "1750a1b2c302", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Added real Go type-alias facades in internal/protocol, internal/redact, internal/blob, internal/blob/presigned, internal/blob/s3", "Wrote summary.md artifact"},
						TestEvidence: []string{"go run ./scripts/check-go-quality.go exit 0", "nibboundary ./nib/... exit 0"},
						NextSteps:    []string{"Submit final checkpoint and hand off to QC"},
					},
				},
			},
			summaryMD: "# Slice 175 — `nib/brand` + L0 Leaf Packages (`protocol` / `redact` / `blob`)\n\n**Type**: pure structural extraction (Stage 12). Zero behavior change.\n\n## Extracted Packages\n\n| Package | Origin | Notes |\n| --- | --- | --- |\n| `nib/brand` | new | Frozen `Config`, `DefaultSofa()`, `WithDefaults()`, stdlib-only |\n| `nib/protocol` | `internal/protocol` | Handoff state tables and transition validators moved verbatim |\n| `nib/redact` | `internal/redact` | Sliding-window stream redactor and tests moved |\n| `nib/blob` (+`presigned`, `s3`) | `internal/blob` | Local, presigned, and S3 blob stores with OS-specific fileops |\n\n## Verification\n- `go run ./scripts/check-go-quality.go`: exit 0\n- `nibboundary ./nib/...`: exit 0\n",
		},
		{
			addr:         "worker.s176",
			slug:         "176-nib-daprhost-relay-and-actorrt",
			title:        "nib/daprhost, relay, actorspec, actorrt & specgen",
			harness:      "codex",
			sandbox:      "docker",
			status:       run.StatusSucceeded,
			epoch:        1,
			commitSHA:    "1760b2c3d4e5f60718293a4b5c6d7e8f9a0b1c2d",
			baseSHA:      "1750a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c",
			deps:         []string{"worker.s175"},
			completedMin: 162,
			checkpoints: []checkpoint.CheckpointRecord{
				{
					Seq: 1, TimelineSeq: 1, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s176", FinalSHA: "1760b2c3d401", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed: []string{"Audited imports across daprhost, relay, actorspec, actorrt, and specgen", "Mapped specgen test coupling to tlcrunner"},
						Decisions: []string{"Use real Go type aliases plus generic wrapper helpers in internal/ facades"},
						NextSteps: []string{"Move actor runtime substrate into nib/ and run full test suite"},
					},
				},
				{
					Seq: 2, TimelineSeq: 2, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s176", FinalSHA: "1760b2c3d402", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Moved daprhost, relay, actorspec, actorrt, specgen to nib/ with zero internal/ imports", "Published summary.md"},
						TestEvidence: []string{"go run ./scripts/check-go-quality.go exit 0", "nibboundary ./nib/... exit 0"},
					},
				},
			},
			conversation: []session.ConversationEntry{
				{ID: "s176-c1", TimelineSeq: 3, Epoch: 1, Kind: session.ConversationKindAgentReply, Text: "Slice 176 implementation, type-alias facades, and summary.md are complete. Full quality gate passed twice.", CreatedAt: now.Add(-163 * time.Minute)},
			},
			summaryMD: "# Slice 176 — `nib/daprhost`, `nib/relay`, `nib/actorspec`, `nib/actorrt`, `nib/specgen`\n\n## Summary\nExtracted the actor runtime, outbox relay bus, Dapr host adapter, and model-driven spec generator into `nib/` with zero `internal/` imports.\n\n## Verification\n- `go test ./nib/daprhost/... ./nib/relay/... ./nib/actorrt/... ./nib/specgen/...`: PASS\n- `go run ./scripts/check-go-quality.go`: exit 0\n",
		},
	}
}

func stage12SlicesPart2(now time.Time) []stage12SliceSpec {
	return []stage12SliceSpec{
		{
			addr:         "worker.s177",
			slug:         "177-nib-sched-sysinfo-devicehealth-and-core-spec",
			title:        "nib/sched, sysinfo, devicehealth & core spec",
			harness:      "copilot",
			sandbox:      "katacontainer",
			status:       run.StatusSucceeded,
			epoch:        1,
			commitSHA:    "1770c3d4e5f60718293a4b5c6d7e8f9a0b1c2d3e",
			baseSHA:      "1750a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c",
			deps:         []string{"worker.s175"},
			completedMin: 168,
			checkpoints: []checkpoint.CheckpointRecord{
				{
					Seq: 1, TimelineSeq: 1, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s177", FinalSHA: "1770c3d4e501", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Moved wontonsched -> nib/sched preserving MPL-2.0 LICENSE and all 6 test suites", "Moved devicehealth and sysinfo (linux/darwin/windows build tags) into nib/"},
						TestEvidence: []string{"go test ./nib/sched/... ./nib/sysinfo/... ./nib/devicehealth/... PASS"},
						NextSteps:    []string{"Extract core spec taints/tolerations and verify cross-platform vet"},
					},
				},
				{
					Seq: 2, TimelineSeq: 2, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s177", FinalSHA: "1770c3d4e502", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Extracted core spec primitives into nib/spec", "Verified internal/ aliases and published summary.md"},
						TestEvidence: []string{"go run ./scripts/check-go-quality.go exit 0"},
					},
				},
			},
			summaryMD: "# Slice 177 — `nib/sched`, `nib/sysinfo`, `nib/devicehealth`, `nib/spec`\n\n## Summary\nRelocated the multi-dimensional GPU scheduler (`nib/sched`, MPL-2.0 preserved), zero-CGo hardware probes (`nib/sysinfo`), device health checks, and core taint/toleration specs into `nib/`.\n\n## Verification\n- `go test ./nib/sched/... ./nib/sysinfo/... ./nib/devicehealth/... ./nib/spec/...`: PASS\n- `go run ./scripts/check-go-quality.go`: exit 0\n",
		},
		{
			addr:         "worker.s178",
			slug:         "178-nib-hcl-core-config-module-provider-mcp-toolspec",
			title:        "nib/hcl core, config, module, provider, mcp & toolspec",
			harness:      "codex",
			sandbox:      "podman",
			status:       run.StatusSucceeded,
			epoch:        1,
			commitSHA:    "1780d4e5f60718293a4b5c6d7e8f9a0b1c2d3e4f",
			baseSHA:      "1770c3d4e5f60718293a4b5c6d7e8f9a0b1c2d3e",
			deps:         []string{"worker.s175", "worker.s177"},
			completedMin: 145,
			checkpoints: []checkpoint.CheckpointRecord{
				{
					Seq: 1, TimelineSeq: 1, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s178", FinalSHA: "1780d4e5f601", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Moved HCL core parser, module loader, provider config, MCP config, and tool spec into nib/"},
						Decisions:    []string{"Preserved exact diagnostic line/column ranges across all HCL validation tests"},
						TestEvidence: []string{"go test ./nib/hcl/... ./nib/provider/... ./nib/tool/spec/... PASS"},
					},
				},
				{
					Seq: 2, TimelineSeq: 2, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s178", FinalSHA: "1780d4e5f602", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"All slice 178 facades and summary.md complete; full quality gate green"},
						TestEvidence: []string{"go run ./scripts/check-go-quality.go exit 0"},
					},
				},
			},
			summaryMD: "# Slice 178 — `nib/hcl`, `nib/provider`, `nib/mcp`, `nib/tool/spec`\n\n## Summary\nExtracted HCL configuration decoding, module resolution, provider specs, MCP server definitions, and tool schema types into `nib/`.\n\n## Verification\n- `go run ./scripts/check-go-quality.go`: exit 0\n",
		},
	}
}

func stage12SlicesPart3(now time.Time) []stage12SliceSpec {
	return []stage12SliceSpec{
		{
			addr:         "worker.s179",
			slug:         "179-nib-sandbox-spec-harness-installer-and-plan",
			title:        "nib/sandbox/spec, harness/installer & nib/plan",
			harness:      "copilot",
			sandbox:      "docker",
			status:       run.StatusSucceeded,
			epoch:        1,
			commitSHA:    "1790e5f60718293a4b5c6d7e8f9a0b1c2d3e4f50",
			baseSHA:      "1780d4e5f60718293a4b5c6d7e8f9a0b1c2d3e4f",
			deps:         []string{"worker.s175", "worker.s177", "worker.s178"},
			completedMin: 122,
			checkpoints: []checkpoint.CheckpointRecord{
				{
					Seq: 1, TimelineSeq: 1, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s179", FinalSHA: "1790e5f60701", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Extracted sandbox spec, harness plugin installer, and .sofaplan archive builder/reader into nib/"},
						TestEvidence: []string{"go test ./nib/sandbox/spec/... ./nib/plan/... PASS"},
						NextSteps:    []string{"Verify archive round-trip checksums and publish summary.md"},
					},
				},
			},
			summaryMD: "# Slice 179 — `nib/sandbox/spec`, `nib/harness/installer`, `nib/plan`\n\n## Summary\nMoved sandbox HCL specifications, plugin installer logic, and `.sofaplan` archive serialization into `nib/`.\n\n## Verification\n- `go test ./nib/plan/...`: PASS\n- `go run ./scripts/check-go-quality.go`: exit 0\n",
		},
		{
			addr:         "worker.s180",
			slug:         "180-decouple-and-move-nib-sandbox-runtime",
			title:        "Decouple & move nib/sandbox/runtime",
			harness:      "codex",
			sandbox:      "katacontainer",
			status:       run.StatusSucceeded,
			epoch:        1,
			commitSHA:    "1800f60718293a4b5c6d7e8f9a0b1c2d3e4f5061",
			baseSHA:      "1790e5f60718293a4b5c6d7e8f9a0b1c2d3e4f50",
			deps:         []string{"worker.s175", "worker.s177", "worker.s178", "worker.s179"},
			completedMin: 98,
			checkpoints: []checkpoint.CheckpointRecord{
				{
					Seq: 1, TimelineSeq: 1, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s180", FinalSHA: "1800f6071801", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Decoupled sandbox container engine (podman/docker/nerdctl/katacontainer/gvisor) from sofa-specific paths via nib/brand"},
						Decisions:    []string{"Preserved RSA-4096 SidecarTLSBundle generation and isolated-kernel port bindings verbatim"},
						TestEvidence: []string{"go test ./nib/sandbox/... PASS", "go run ./scripts/check-go-quality.go exit 0"},
					},
				},
			},
			conversation: []session.ConversationEntry{
				{ID: "s180-c1", TimelineSeq: 2, Epoch: 1, Kind: session.ConversationKindAgentReply, Text: "Multi-runtime sandbox engine moved to nib/sandbox/runtime with zero internal/ imports and all sidecar mTLS tests passing.", CreatedAt: now.Add(-99 * time.Minute)},
			},
			summaryMD: "# Slice 180 — `nib/sandbox/runtime` Extraction\n\n## Summary\nDecoupled the multi-runtime container engine (`podman`, `docker`, `nerdctl`, `katacontainer`, `gvisor`) and RSA-4096 mTLS sidecar orchestration into `nib/sandbox/runtime`.\n\n## Verification\n- `go test ./nib/sandbox/...`: PASS\n- `go run ./scripts/check-go-quality.go`: exit 0\n",
		},
	}
}

func stage12SlicesPart4(now time.Time) []stage12SliceSpec {
	return []stage12SliceSpec{
		{
			addr:         "worker.s181",
			slug:         "181-nib-harness-runtime-and-tool-runtime",
			title:        "nib/harness/runtime & nib/tool/runtime",
			harness:      "copilot",
			sandbox:      "podman",
			status:       run.StatusSucceeded,
			epoch:        2,
			commitSHA:    "18100718293a4b5c6d7e8f9a0b1c2d3e4f506172",
			baseSHA:      "1800f60718293a4b5c6d7e8f9a0b1c2d3e4f5061",
			deps:         []string{"worker.s175", "worker.s177", "worker.s178", "worker.s179", "worker.s180"},
			completedMin: 72,
			checkpoints: []checkpoint.CheckpointRecord{
				{
					Seq: 1, TimelineSeq: 1, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s181", FinalSHA: "181007182901", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Moved harness plugin gRPC client and out-of-band tool IPC runner to nib/"},
						TestEvidence: []string{"QC epoch 1 flagged missing brand.ContainerRootDir injection in tool IPC mount helper"},
						NextSteps:    []string{"Rework in epoch 2 to parameterize container root path via nib/brand"},
					},
				},
				{
					Seq: 2, TimelineSeq: 3, Epoch: 2, Branch: "sofa/work/" + RunIDStage12 + "/worker_s181", FinalSHA: "181007182902", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Parameterized tool IPC mount path via nib/brand.Config", "Re-ran full quality gate and tool IPC security tests (symlink/FIFO/hardlink guards)"},
						TestEvidence: []string{"go test ./nib/harness/... ./nib/tool/... PASS", "go run ./scripts/check-go-quality.go exit 0"},
					},
				},
			},
			conversation: []session.ConversationEntry{
				{ID: "s181-r1", TimelineSeq: 2, Epoch: 2, Kind: session.ConversationKindRerunDivider, Text: "rerun: workspace reset to base revision after QC requested nib/brand parameterization for tool IPC paths", CreatedAt: now.Add(-84 * time.Minute)},
				{ID: "s181-c2", TimelineSeq: 4, Epoch: 2, Kind: session.ConversationKindAgentReply, Text: "Resolved QC finding in epoch 2: tool IPC mount paths now derive from brand.Config.ContainerRootDir. All tests pass.", CreatedAt: now.Add(-73 * time.Minute)},
			},
			summaryMD: "# Slice 181 — `nib/harness/runtime` & `nib/tool/runtime`\n\n## Summary\nMoved the `go-plugin` gRPC harness launcher, live streaming line redactor, and out-of-band tool result IPC into `nib/`.\n\n## Epoch 2 Rework\n- Replaced hardcoded container IPC root with `brand.Config.ContainerRootDir`.\n\n## Verification\n- `go test ./nib/harness/... ./nib/tool/...`: PASS\n- `go run ./scripts/check-go-quality.go`: exit 0\n",
		},
		{
			addr:         "worker.s182",
			slug:         "182-decouple-and-move-nib-artifact-and-checkpoint",
			title:        "Decouple & move nib/artifact and nib/checkpoint",
			harness:      "codex",
			sandbox:      "docker",
			status:       run.StatusSucceeded,
			epoch:        1,
			commitSHA:    "182018293a4b5c6d7e8f9a0b1c2d3e4f50617283",
			baseSHA:      "1770c3d4e5f60718293a4b5c6d7e8f9a0b1c2d3e",
			deps:         []string{"worker.s175", "worker.s177"},
			completedMin: 130,
			checkpoints: []checkpoint.CheckpointRecord{
				{
					Seq: 1, TimelineSeq: 1, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s182", FinalSHA: "182018293a01", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Extracted artifact collector/archiver and checkpoint ledger types into nib/artifact and nib/checkpoint"},
						TestEvidence: []string{"go test ./nib/artifact/... ./nib/checkpoint/... PASS", "go run ./scripts/check-go-quality.go exit 0"},
					},
				},
			},
			conversation: []session.ConversationEntry{
				{ID: "s182-c1", TimelineSeq: 2, Epoch: 1, Kind: session.ConversationKindAgentReply, Text: "Artifact publisher and checkpoint record types extracted cleanly into nib/ with real type aliases in internal/.", CreatedAt: now.Add(-131 * time.Minute)},
			},
			summaryMD: "# Slice 182 — `nib/artifact` & `nib/checkpoint`\n\n## Summary\nExtracted artifact packaging/verification and structured checkpoint/diary records into `nib/`.\n\n## Verification\n- `go test ./nib/artifact/... ./nib/checkpoint/...`: PASS\n- `go run ./scripts/check-go-quality.go`: exit 0\n",
		},
	}
}

func stage12SlicesPart5(now time.Time) []stage12SliceSpec {
	return []stage12SliceSpec{
		{
			addr:         "worker.s184",
			slug:         "184-split-generic-nib-session-from-sofa-hooks",
			title:        "Split generic nib/session from sofa hooks",
			harness:      "codex",
			sandbox:      "podman",
			status:       run.StatusSucceeded,
			epoch:        1,
			commitSHA:    "18403a4b5c6d7e8f9a0b1c2d3e4f5061728394a5",
			baseSHA:      "2000phase2join9a0b1c2d3e4f5061728394a5b6",
			deps:         stage12Phase3Base(),
			completedMin: 26,
			checkpoints: []checkpoint.CheckpointRecord{
				{
					Seq: 1, TimelineSeq: 1, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s184", FinalSHA: "18403a4b5c01", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed: []string{"Inventoried internal/session files and mapped internal/git + internal/worker/spec coupling", "Added leaf DTOs nib/spec/fallback.go and nib/spec/gitignore.go"},
						Decisions: []string{"Keep concrete QC ledger and duo-review router in internal/session behind nib QCLedger SPI + factory"},
						NextSteps: []string{"Move generic session kernel to nib/session and register git tools via WorkProtocolHook"},
					},
				},
				{
					Seq: 2, TimelineSeq: 2, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s184", FinalSHA: "18403a4b5c02", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Extracted generic session kernel into nib/session with zero internal/ imports", "Registered sofa_git_chmod/sofa_gitignore via nib WorkProtocolHook", "Published summary.md"},
						TestEvidence: []string{"go test ./nib/session/... ./internal/session/... PASS", "go run ./scripts/check-go-quality.go exit 0"},
					},
				},
			},
			summaryMD: "# Slice 184 — Split Generic `nib/session` from `sofa` Hooks\n\n## Summary\nExtracted the generic agent session runner, board conversation timeline, pause gate, and tool-gate kernel into `nib/session` while keeping concrete QC ledger and duo-review arbitration in `internal/session` behind a clean SPI.\n\n## Verification\n- `go test ./nib/session/... ./internal/session/...`: PASS\n- `go run ./scripts/check-go-quality.go`: exit 0\n",
		},
		{
			addr:         Stage12RunningNodeA,
			slug:         "183-nib-actor-registry-and-formal-alignment",
			title:        "nib/actor/registry & TLA+ formal alignment",
			harness:      "copilot",
			sandbox:      "katacontainer",
			status:       run.StatusRunning,
			epoch:        2,
			commitSHA:    "1830293a4b5c6d7e8f9a0b1c2d3e4f5061728394",
			baseSHA:      "2000phase2join9a0b1c2d3e4f5061728394a5b6",
			deps:         stage12Phase3Base(),
			completedMin: 0,
			checkpoints: []checkpoint.CheckpointRecord{
				{
					Seq: 1, TimelineSeq: 1, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s183", FinalSHA: "1830293a4b01", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Audited internal/actor/registry, internal/actor/gen/registry, and pure domain package", "Moved ProcessRegistryActor substrate into nib/actor/registry and nib/actor/gen/registry"},
						Decisions:    []string{"Keep real type-alias facades in internal/actor/registry so existing control-plane callers stay untouched"},
						TestEvidence: []string{"Epoch 1 gatekeeper failed: cmd/sofa-spec-gen still scanned internal/actor/gen only"},
						NextSteps:    []string{"Rework in epoch 2 to align nib/specgen ModuleImports and hookspurity targets"},
					},
				},
				{
					Seq: 2, TimelineSeq: 3, Epoch: 2, Branch: "sofa/work/" + RunIDStage12 + "/worker_s183", FinalSHA: "1830293a4b02", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Aligned nib/specgen ModuleImports, cmd/sofa-spec-gen nib discovery, and contracts/actors anchors", "Updated hookspurity to scan nib/actor/**/domain"},
						Decisions:    []string{"Preserve proofs.lock.json SHA-256 verification across both nib/ and internal/ actor specs"},
						TestEvidence: []string{"go test ./nib/actor/gen/registry/... PASS (0.12s)", "go test ./nib/specgen/... PASS (0.41s)"},
						NextSteps:    []string{"Run full check-go-quality gate and await QC round 1 audit verdict"},
					},
				},
			},
			conversation: []session.ConversationEntry{
				{ID: "s183-r1", TimelineSeq: 2, Epoch: 2, Kind: session.ConversationKindRerunDivider, Text: "rerun: workspace reset to base revision, earlier conversation retained", CreatedAt: now.Add(-19 * time.Minute)},
				{ID: "s183-h1", TimelineSeq: 4, Epoch: 2, Kind: session.ConversationKindHumanMessage, Text: "Make sure `nib/specgen` qualified request tests still resolve `internal/actor/registry` aliases cleanly.", CreatedAt: now.Add(-8 * time.Minute)},
				{ID: "s183-a1", TimelineSeq: 5, Epoch: 2, Kind: session.ConversationKindAgentReply, Text: "Verified in epoch 2: `gen_tla_qualified_req_test.go` passes with both `nib/actor/registry` and `internal/actor/registry` alias bindings. Running QC audit now.", CreatedAt: now.Add(-5 * time.Minute)},
			},
		},
	}
}

func stage12SlicesPart6(now time.Time) []stage12SliceSpec {
	return []stage12SliceSpec{
		{
			addr:         Stage12RunningNodeB,
			slug:         "185-extract-nib-worker-executor-spi",
			title:        "Extract nib/worker/executor SPI",
			harness:      "copilot",
			sandbox:      "docker",
			status:       run.StatusRunning,
			epoch:        1,
			commitSHA:    "18504b5c6d7e8f9a0b1c2d3e4f5061728394a5b6",
			baseSHA:      "18403a4b5c6d7e8f9a0b1c2d3e4f5061728394a5",
			deps:         stage12WithPrev(stage12Phase3Base(), "worker.s184"),
			completedMin: 0,
			checkpoints: []checkpoint.CheckpointRecord{
				{
					Seq: 1, TimelineSeq: 1, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s185", FinalSHA: "18504b5c6d01", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed: []string{"Mapped daemon coupling surface: 5 forbidden imports (worker/runner, action/runtime, trap/runtime, git, worker/spec)", "Defined nib/worker/executor SPI interfaces for sidecar, wire encoding, outcome, git, trap, and control"},
						Decisions: []string{"Keep action wire value encoding byte-identical to pre-slice implementation"},
						NextSteps: []string{"Add unit test suite under nib/worker/executor/ and verify integration build tags"},
					},
				},
				{
					Seq: 2, TimelineSeq: 2, Epoch: 1, Branch: "sofa/work/" + RunIDStage12 + "/worker_s185", FinalSHA: "18504b5c6d02", Status: checkpoint.StatusComplete,
					Diary: session.DiaryInput{
						Completed:    []string{"Added 6 unit test files under nib/worker/executor/ pinning frozen value semantics", "Repaired 3 integration-tagged test files after SPI field refactor"},
						TestEvidence: []string{"go test ./nib/worker/executor/... PASS", "go vet -tags integration ./... exit 0"},
						NextSteps:    []string{"Finish remaining daemon adapter tests and draft summary.md"},
					},
				},
			},
			conversation: []session.ConversationEntry{
				{ID: "s185-a1", TimelineSeq: 3, Epoch: 1, Kind: session.ConversationKindAgentReply, Text: "Integration build-tag vet is green. Finishing final executor SPI edge-case tests before invoking gatekeeper.", CreatedAt: now.Add(-3 * time.Minute)},
			},
		},
		{
			addr:    "worker.s186",
			slug:    "186-move-nib-worker-daemon",
			title:   "Move nib/worker/daemon",
			harness: "codex",
			sandbox: "katacontainer",
			status:  run.StatusPending,
			deps:    stage12Phase4Base(),
		},
		{
			addr:    "worker.s187",
			slug:    "187-decouple-node-actor-git-and-runner-hooks",
			title:   "Decouple NodeActor git and runner hooks",
			harness: "copilot",
			sandbox: "podman",
			status:  run.StatusPending,
			deps:    stage12WithPrev(stage12Phase4Base(), "worker.s186"),
		},
		{
			addr:    "worker.s188",
			slug:    "188-move-nib-actor-node",
			title:   "Move nib/actor/node",
			harness: "codex",
			sandbox: "docker",
			status:  run.StatusPending,
			deps:    stage12WithPrev(stage12Phase4Base(), "worker.s186", "worker.s187"),
		},
		{
			addr:    "worker.s189",
			slug:    "189-decouple-run-actor-merge-diverge-and-git-hooks",
			title:   "Decouple RunActor merge, diverge, and git hooks",
			harness: "copilot",
			sandbox: "katacontainer",
			status:  run.StatusPending,
			deps:    stage12WithPrev(stage12Phase4Base(), "worker.s186", "worker.s187", "worker.s188"),
		},
	}
}

func stage12SlicesPart7(now time.Time) []stage12SliceSpec {
	return []stage12SliceSpec{
		{
			addr:    "worker.s190",
			slug:    "190-move-nib-actor-run-and-operator",
			title:   "Move nib/actor/run and operator",
			harness: "codex",
			sandbox: "podman",
			status:  run.StatusPending,
			deps:    stage12WithPrev(stage12Phase4Base(), "worker.s186", "worker.s187", "worker.s188", "worker.s189"),
		},
		{
			addr:    "worker.s191",
			slug:    "191-nib-server-mcpserver-shell-and-alias-cleanup",
			title:   "nib/server, mcpserver shell & alias cleanup",
			harness: "copilot",
			sandbox: "docker",
			status:  run.StatusPending,
			deps:    stage12WithPrev(stage12Phase4Base(), "worker.s186", "worker.s187", "worker.s188", "worker.s189", "worker.s190"),
		},
		{
			addr:    "worker.s192",
			slug:    "192-nib-minimal-domain-e2e-verification",
			title:   "nib minimal domain E2E verification",
			harness: "codex",
			sandbox: "katacontainer",
			status:  run.StatusPending,
			deps:    stage12WithPrev(stage12Phase4Base(), "worker.s186", "worker.s187", "worker.s188", "worker.s189", "worker.s190", "worker.s191"),
		},
	}
}

func seedStage12Run(ctx context.Context, b *DemoBackend, blobs *MemBlobStore, now time.Time) error {
	slices := stage12Slices(now)

	planMeta, err := buildStage12PlanArchive(ctx, blobs, "plans/"+RunIDStage12+".sofaplan", slices)
	if err != nil {
		return err
	}

	phase12All, phase3All, allUpstream := stage12RunDependencies()
	repoURL := "https://github.com/example-org/sofa.git"
	publishedArts := make(map[string]artifact.PublishedArtifact)
	runNodes := make([]run.NodeRunSummary, 0, len(slices)+3)

	// Add merge and preserve nodes matching the real Stage 12 DAG.
	phase2Branch := "sofa/work/" + RunIDStage12 + "/merge_phase2_join"
	phase2Commit := "2000phase2join9a0b1c2d3e4f5061728394a5b6"
	runNodes = append(runNodes, stage12BaseRunNodes(phase12All, phase3All, allUpstream, repoURL, phase2Branch, phase2Commit)...)

	if err := seedStage12MergeLogs(ctx, blobs, now, phase2Branch, phase2Commit); err != nil {
		return err
	}

	// Build each worker node summary, NodeState, artifacts, and logs.
	for idx, sp := range slices {
		if err := b.seedStage12WorkerNode(ctx, blobs, sp, idx, repoURL, publishedArts, &runNodes, now); err != nil {
			return err
		}
	}

	// Register non-worker NodeState entries so every node in the DAG is queryable.
	b.registerStage12NonWorkerNodes()

	b.runs[RunIDStage12] = &run.GetRunStateResp{
		RunID:       RunIDStage12,
		Namespace:   "default",
		Status:      run.RunStatusRunning,
		PlanBlobKey: planMeta.Key,
		PlanSHA256:  planMeta.SHA256,
		CreatedAt:   now.Add(-3*time.Hour - 15*time.Minute),
		UpdatedAt:   now.Add(-15 * time.Second),
		Nodes:       runNodes,
		Outputs: map[string]run.EvaluatedOutput{
			"phase2_merge_branch": makeEvaluatedOutput(
				"phase2_merge_branch",
				"Intermediate integration branch after Phase 1-2 parallel branches (s176, s181, s182).",
				cty.StringVal(phase2Branch),
				false,
			),
		},
		PublishedArtifacts: publishedArts,
	}
	b.runOrder = append(b.runOrder, RunIDStage12)
	return nil
}

func stage12RunDependencies() (phase12All, phase3All, allUpstream []string) {
	phase12All = []string{
		"worker.s175", "worker.s176", "worker.s177", "worker.s178",
		"worker.s179", "worker.s180", "worker.s181", "worker.s182",
	}
	phase3All = append(append([]string{"merge.phase2_join"}, phase12All...), "worker.s183", "worker.s184", "worker.s185")
	allUpstream = append(append([]string{"merge.phase2_join", "merge.phase3_join"}, phase12All...),
		"worker.s183", "worker.s184", "worker.s185", "worker.s186", "worker.s187",
		"worker.s188", "worker.s189", "worker.s190", "worker.s191", "worker.s192")
	return phase12All, phase3All, allUpstream
}

func stage12BaseRunNodes(phase12All, phase3All, allUpstream []string, repoURL, phase2Branch, phase2Commit string) []run.NodeRunSummary {
	return []run.NodeRunSummary{
		{
			Address:          "merge.phase2_join",
			CanonicalAddress: "merge.phase2_join",
			Kind:             "merge",
			Status:           run.StatusSucceeded,
			CurrentEpoch:     0,
			WorkBranch:       phase2Branch,
			CommitSHA:        phase2Commit,
			RepoURL:          repoURL,
			BaseSHA:          "1750a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c",
			DependsOn:        phase12All,
		},
		{
			Address:          "merge.phase3_join",
			CanonicalAddress: "merge.phase3_join",
			Kind:             "merge",
			Status:           run.StatusPending,
			CurrentEpoch:     0,
			RepoURL:          repoURL,
			DependsOn:        phase3All,
		},
		{
			Address:          "preserve.stage12_branch",
			CanonicalAddress: "preserve.stage12_branch",
			Kind:             "preserve",
			Status:           run.StatusPending,
			CurrentEpoch:     0,
			DependsOn:        allUpstream,
		},
	}
}

func seedStage12MergeLogs(ctx context.Context, blobs *MemBlobStore, now time.Time, phase2Branch, phase2Commit string) error {
	return seedLogShard(ctx, blobs, RunIDStage12, "merge.phase2_join", 0, []runnerpkg.LogEvent{
		{Timestamp: now.Add(-64 * time.Minute), RunID: RunIDStage12, NodeAddr: "merge.phase2_join", Epoch: 0, ProcessID: "worker-cpu-build-02", EventID: "m2-1", Kind: "system", Text: "Merging Phase 1-2 parallel branches (worker.s176, worker.s181, worker.s182) onto base 1750a1b2c3d4", SessionRole: "merge", Round: 1},
		{Timestamp: now.Add(-63 * time.Minute), RunID: RunIDStage12, NodeAddr: "merge.phase2_join", Epoch: 0, ProcessID: "worker-cpu-build-02", EventID: "m2-2", Kind: "tool_call", ToolName: "run_command", Text: "go run ./scripts/check-go-quality.go", SessionRole: "gatekeeper", Round: 1},
		{Timestamp: now.Add(-61 * time.Minute), RunID: RunIDStage12, NodeAddr: "merge.phase2_join", Epoch: 0, ProcessID: "worker-cpu-build-02", EventID: "m2-3", Kind: "tool_result", ToolName: "run_command", Text: "Gatekeeper go_quality_and_nibboundary exited 0 (0 boundary violations, all packages green)", SessionRole: "gatekeeper", Round: 1},
		{Timestamp: now.Add(-60 * time.Minute), RunID: RunIDStage12, NodeAddr: "merge.phase2_join", Epoch: 0, ProcessID: "worker-cpu-build-02", EventID: "m2-4", Kind: "assistant_delta", Text: "Published integration branch " + phase2Branch + " at commit " + phase2Commit[:12], SessionRole: "merge", Round: 1},
	})
}

func (b *DemoBackend) seedStage12WorkerNode(ctx context.Context, blobs *MemBlobStore, sp stage12SliceSpec, idx int, repoURL string, publishedArts map[string]artifact.PublishedArtifact, runNodes *[]run.NodeRunSummary, now time.Time) error {
	workBranch := ""
	if sp.status != run.StatusPending {
		workBranch = "sofa/work/" + RunIDStage12 + "/" + strings.ReplaceAll(sp.addr, ".", "_")
	}
	nodeArts, err := stage12NodeArtifacts(ctx, blobs, sp, publishedArts)
	if err != nil {
		return err
	}
	*runNodes = append(*runNodes, run.NodeRunSummary{
		Address:          sp.addr,
		CanonicalAddress: sp.addr,
		Kind:             "worker",
		Status:           sp.status,
		CurrentEpoch:     sp.epoch,
		WorkBranch:       workBranch,
		CommitSHA:        sp.commitSHA,
		Artifacts:        nodeArts,
		RepoURL:          repoURL,
		BaseSHA:          sp.baseSHA,
		DependsOn:        sp.deps,
	})

	workerModel := "gpt-5-codex"
	if sp.harness == "copilot" {
		workerModel = "claude-sonnet-4"
	}
	procID := "worker-cpu-build-02"
	if idx%2 == 0 {
		procID = "worker-gpu-h100-01"
	}
	b.nodes[nodeKey(RunIDStage12, sp.addr)] = stage12NodeState(sp, workerModel, procID)

	// Seed realistic log shards for completed & running workers.
	switch sp.status {
	case run.StatusSucceeded:
		return seedStage12CompletedLogs(ctx, blobs, sp, procID, workerModel, now)
	case run.StatusRunning:
		return seedStage12RunningLogs(ctx, blobs, sp, procID, workerModel, now)
	}
	return nil
}

func stage12NodeArtifacts(ctx context.Context, blobs *MemBlobStore, sp stage12SliceSpec, publishedArts map[string]artifact.PublishedArtifact) ([]artifact.PublishedArtifact, error) {
	if sp.summaryMD == "" {
		return nil, nil
	}
	artID := fmt.Sprintf("art-stage12-%s-summary", strings.TrimPrefix(sp.addr, "worker."))
	artKey := fmt.Sprintf("artifacts/%s/%s/summary.md", RunIDStage12, strings.ReplaceAll(sp.addr, ".", "_"))
	pub, err := putArtifact(ctx, blobs, artID, "summary", "markdown", "summary.md", artKey, sp.summaryMD)
	if err != nil {
		return nil, err
	}
	publishedArts[pub.ID] = pub
	return []artifact.PublishedArtifact{pub}, nil
}

func stage12NodeState(sp stage12SliceSpec, workerModel, procID string) *run.GetNodeStateResp {
	ns := &run.GetNodeStateResp{
		RunID:        RunIDStage12,
		NodeAddr:     sp.addr,
		CurrentEpoch: sp.epoch,
		Status:       sp.status,
		WorkerConfig: makeStage12WorkerConfig(sp),
		Checkpoints:  sp.checkpoints,
		Conversation: sp.conversation,
	}
	if sp.status == run.StatusPending {
		return ns
	}
	ns.WorkerProcessID = procID
	ns.WorkerSession = &run.SessionConfigSummary{
		Model:           workerModel,
		ReasoningEffort: "high",
		Harness:         sp.harness,
		Sandbox:         sp.sandbox,
		MaxQCRounds:     3,
	}
	ns.QCSession = &run.SessionConfigSummary{
		Model:           "claude-opus-4",
		Profile:         "stage12-qc-auditor",
		ReasoningEffort: "high",
		ModelProvider:   "model_provider.anthropic",
		Harness:         "claude",
		Sandbox:         sp.sandbox,
		MaxQCRounds:     3,
	}
	return ns
}

func (b *DemoBackend) registerStage12NonWorkerNodes() {
	b.nodes[nodeKey(RunIDStage12, "merge.phase2_join")] = &run.GetNodeStateResp{
		RunID:           RunIDStage12,
		NodeAddr:        "merge.phase2_join",
		CurrentEpoch:    0,
		Status:          run.StatusSucceeded,
		WorkerProcessID: "worker-cpu-build-02",
	}
	b.nodes[nodeKey(RunIDStage12, "merge.phase3_join")] = &run.GetNodeStateResp{
		RunID:        RunIDStage12,
		NodeAddr:     "merge.phase3_join",
		CurrentEpoch: 0,
		Status:       run.StatusPending,
	}
	b.nodes[nodeKey(RunIDStage12, "preserve.stage12_branch")] = &run.GetNodeStateResp{
		RunID:        RunIDStage12,
		NodeAddr:     "preserve.stage12_branch",
		CurrentEpoch: 0,
		Status:       run.StatusPending,
	}
}

func seedStage12CompletedLogs(ctx context.Context, blobs *MemBlobStore, sp stage12SliceSpec, procID, workerModel string, now time.Time) error {
	baseTime := now.Add(-time.Duration(sp.completedMin+12) * time.Minute)
	if sp.epoch >= 2 {
		// Seed epoch 1 rework shard for multi-epoch slices (e.g. worker.s181).
		ep1 := []runnerpkg.LogEvent{
			{Timestamp: baseTime, RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: sp.addr + "-ep1-1", Kind: "system", Text: "Workspace initialized for " + sp.slug + " (epoch 1)", SessionRole: "worker", Round: 1, SessionID: "sess-" + sp.addr + "-ep1", Model: workerModel},
			{Timestamp: baseTime.Add(2 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: sp.addr + "-ep1-2", Kind: "tool_call", ToolName: "run_command", Text: "go test ./nib/... -count=1", SessionRole: "worker", Round: 1, SessionID: "sess-" + sp.addr + "-ep1", Model: workerModel},
			{Timestamp: baseTime.Add(5 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: sp.addr + "-ep1-3", Kind: "tool_result", ToolName: "sofa_qc_submit_verdict", Text: `{"accepted":true,"decision":"rework","summary":"Parameterize container root path via nib/brand.Config before approving."}`, SessionRole: "qc", Round: 1, SessionID: "sess-qc-" + sp.addr + "-ep1", Model: "claude-opus-4"},
			{Timestamp: baseTime.Add(5*time.Minute + 5*time.Second), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: sp.addr + "-ep1-4", Kind: "error", Error: "QC requested rework in epoch 1; scheduling epoch 2.", Text: "Epoch 1 terminated for QC rework.", SessionRole: "qc", Round: 1, SessionID: "sess-qc-" + sp.addr + "-ep1", Model: "claude-opus-4"},
		}
		if err := seedLogShard(ctx, blobs, RunIDStage12, sp.addr, 1, ep1); err != nil {
			return err
		}
		baseTime = baseTime.Add(6 * time.Minute)
	}

	finalEpoch := sp.epoch
	events := []runnerpkg.LogEvent{
		{Timestamp: baseTime, RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: finalEpoch, ProcessID: procID, EventID: sp.addr + "-1", Kind: "system", Text: fmt.Sprintf("Started %s (%s) on sandbox=%s harness=%s", sp.addr, sp.title, sp.sandbox, sp.harness), SessionRole: "worker", Round: 1, SessionID: "sess-" + sp.addr, Model: workerModel},
		{Timestamp: baseTime.Add(1 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: finalEpoch, ProcessID: procID, EventID: sp.addr + "-2", Kind: "tool_call", ToolName: "read_file", Text: fmt.Sprintf("Reading docs/stage12/%s.md and auditing import graph", sp.slug), SessionRole: "worker", Round: 1, SessionID: "sess-" + sp.addr, Model: workerModel},
		{Timestamp: baseTime.Add(3 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: finalEpoch, ProcessID: procID, EventID: sp.addr + "-3", Kind: "tool_call", ToolName: "edit_file", Text: "Extracting packages into nib/ and generating real Go type-alias facades in internal/", SessionRole: "worker", Round: 1, SessionID: "sess-" + sp.addr, Model: workerModel},
		{Timestamp: baseTime.Add(5 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: finalEpoch, ProcessID: procID, EventID: sp.addr + "-4", Kind: "tool_result", ToolName: "run_command", Text: "go run ./scripts/check-go-quality.go -> exit 0 (nibboundary clean, all tests PASS)", SessionRole: "worker", Round: 1, SessionID: "sess-" + sp.addr, Model: workerModel},
		{Timestamp: baseTime.Add(6 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: finalEpoch, ProcessID: procID, EventID: sp.addr + "-5", Kind: "assistant_usage", Text: "Worker turn completed", Usage: &harnessruntime.TokenUsage{InputTokens: 48200, OutputTokens: 6140, ReasoningTokens: 3200, CacheReadTokens: 31500}, SessionRole: "worker", Round: 1, SessionID: "sess-" + sp.addr, Model: workerModel},
		{Timestamp: baseTime.Add(7 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: finalEpoch, ProcessID: procID, EventID: sp.addr + "-6", Kind: "tool_result", ToolName: "go_quality_and_nibboundary", Text: "Gatekeeper go_quality_and_nibboundary exited 0 (clean tree verified)", SessionRole: "gatekeeper", Round: 1},
		{Timestamp: baseTime.Add(8 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: finalEpoch, ProcessID: procID, EventID: sp.addr + "-7", Kind: "tool_result", ToolName: "sofa_qc_submit_verdict", Text: fmt.Sprintf(`{"accepted":true,"decision":"pass","summary":"Slice %s QC audit passed: nibboundary clean, type-alias facades verified, summary.md published."}`, strings.TrimPrefix(sp.addr, "worker.s")), SessionRole: "qc", Round: 1, SessionID: "sess-qc-" + sp.addr, Model: "claude-opus-4"},
		{Timestamp: baseTime.Add(8*time.Minute + 10*time.Second), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: finalEpoch, ProcessID: procID, EventID: sp.addr + "-8", Kind: "assistant_usage", Text: "QC audit completed", Usage: &harnessruntime.TokenUsage{InputTokens: 22400, OutputTokens: 1980, ReasoningTokens: 1420, CacheReadTokens: 15800}, SessionRole: "qc", Round: 1, SessionID: "sess-qc-" + sp.addr, Model: "claude-opus-4"},
	}
	return seedLogShard(ctx, blobs, RunIDStage12, sp.addr, finalEpoch, events)
}

func seedStage12RunningLogs(ctx context.Context, blobs *MemBlobStore, sp stage12SliceSpec, procID, workerModel string, now time.Time) error {
	if sp.addr == Stage12RunningNodeA {
		// Epoch 1 rework shard for worker.s183.
		ep1 := []runnerpkg.LogEvent{
			{Timestamp: now.Add(-42 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: "s183-ep1-1", Kind: "system", Text: "Started worker.s183 (nib/actor/registry & TLA+ alignment) epoch 1 on sandbox=katacontainer", SessionRole: "worker", Round: 1, SessionID: "sess-s183-ep1", Model: workerModel},
			{Timestamp: now.Add(-34 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: "s183-ep1-2", Kind: "tool_call", ToolName: "run_command", Text: "go test ./nib/actor/registry/... ./nib/actor/gen/registry/...", SessionRole: "worker", Round: 1, SessionID: "sess-s183-ep1", Model: workerModel},
			{Timestamp: now.Add(-25 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: "s183-ep1-3", Kind: "tool_result", ToolName: "go_quality_and_nibboundary", Text: "Gatekeeper failed: cmd/sofa-spec-gen discovery missed nib/actor/gen/registry", SessionRole: "gatekeeper", Round: 1},
			{Timestamp: now.Add(-24 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: "s183-ep1-4", Kind: "error", Error: "Gatekeeper rejected epoch 1: specgen discovery path mismatch", Text: "Scheduling epoch 2 rework for worker.s183.", SessionRole: "gatekeeper", Round: 1},
		}
		if err := seedLogShard(ctx, blobs, RunIDStage12, sp.addr, 1, ep1); err != nil {
			return err
		}

		// Epoch 2 active logs (worker -> gatekeeper -> QC round 1 in progress).
		ep2 := []runnerpkg.LogEvent{
			{Timestamp: now.Add(-18 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 2, ProcessID: procID, EventID: "s183-ep2-1", Kind: "system", Text: "Started epoch 2 rework for worker.s183 on sandbox=katacontainer", SessionRole: "worker", Round: 1, SessionID: "sess-s183-ep2", Model: workerModel},
			{Timestamp: now.Add(-15 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 2, ProcessID: procID, EventID: "s183-ep2-2", Kind: "tool_call", ToolName: "edit_file", Text: "Updating nib/specgen/parser.go and cmd/sofa-spec-gen to discover nib/actor/gen/* targets", SessionRole: "worker", Round: 1, SessionID: "sess-s183-ep2", Model: workerModel},
			{Timestamp: now.Add(-12 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 2, ProcessID: procID, EventID: "s183-ep2-3", Kind: "tool_result", ToolName: "run_command", Text: "ok github.com/example-org/sofa/nib/actor/gen/registry 0.116s", SessionRole: "worker", Round: 1, SessionID: "sess-s183-ep2", Model: workerModel},
			{Timestamp: now.Add(-9 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 2, ProcessID: procID, EventID: "s183-ep2-4", Kind: "tool_result", ToolName: "run_command", Text: "ok github.com/example-org/sofa/nib/specgen 0.412s (qualified request TLA+ codegen verified)", SessionRole: "worker", Round: 1, SessionID: "sess-s183-ep2", Model: workerModel},
			{Timestamp: now.Add(-6 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 2, ProcessID: procID, EventID: "s183-ep2-5", Kind: "assistant_usage", Text: "Worker epoch 2 checkpoint #2 saved", Usage: &harnessruntime.TokenUsage{InputTokens: 61400, OutputTokens: 7820, ReasoningTokens: 4310, CacheReadTokens: 42100}, SessionRole: "worker", Round: 1, SessionID: "sess-s183-ep2", Model: workerModel},
			{Timestamp: now.Add(-4 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 2, ProcessID: procID, EventID: "s183-ep2-6", Kind: "tool_result", ToolName: "go_quality_and_nibboundary", Text: "Gatekeeper go_quality_and_nibboundary exited 0 (hookspurity + nibboundary clean)", SessionRole: "gatekeeper", Round: 1},
			{Timestamp: now.Add(-2 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 2, ProcessID: procID, EventID: "s183-ep2-7", Kind: "assistant_delta", Text: "QC round 1 audit in progress: inspecting diff across nib/specgen/parser.go and proofs.lock.json anchors.", SessionRole: "qc", Round: 1, SessionID: "sess-qc-s183-ep2", Model: "claude-opus-4"},
			{Timestamp: now.Add(-40 * time.Second), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 2, ProcessID: procID, EventID: "s183-ep2-8", Kind: "assistant_usage", Text: "QC round 1 turn telemetry", Usage: &harnessruntime.TokenUsage{InputTokens: 19200, OutputTokens: 1640, ReasoningTokens: 1180, CacheReadTokens: 13400}, SessionRole: "qc", Round: 1, SessionID: "sess-qc-s183-ep2", Model: "claude-opus-4"},
		}
		return seedLogShard(ctx, blobs, RunIDStage12, sp.addr, 2, ep2)
	}

	// Parallel RUNNING worker: worker.s185 (epoch 1 active implementation).
	ep1 := []runnerpkg.LogEvent{
		{Timestamp: now.Add(-21 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: "s185-1", Kind: "system", Text: "Started worker.s185 (Extract nib/worker/executor SPI) epoch 1 on sandbox=docker", SessionRole: "worker", Round: 1, SessionID: "sess-s185-ep1", Model: workerModel},
		{Timestamp: now.Add(-17 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: "s185-2", Kind: "tool_call", ToolName: "read_file", Text: "Auditing daemon imports against nib/worker/executor SPI boundary", SessionRole: "worker", Round: 1, SessionID: "sess-s185-ep1", Model: workerModel},
		{Timestamp: now.Add(-11 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: "s185-3", Kind: "tool_call", ToolName: "write_file", Text: "Writing 6 unit test files under nib/worker/executor/ (sidecar, wire, outcome, git, trap, control)", SessionRole: "worker", Round: 1, SessionID: "sess-s185-ep1", Model: workerModel},
		{Timestamp: now.Add(-6 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: "s185-4", Kind: "tool_result", ToolName: "run_command", Text: "go vet -tags integration ./... exited 0", SessionRole: "worker", Round: 1, SessionID: "sess-s185-ep1", Model: workerModel},
		{Timestamp: now.Add(-2 * time.Minute), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: "s185-5", Kind: "assistant_delta", Text: "Checkpoint #2 saved; running final executor SPI edge-case tests before writing summary.md.", SessionRole: "worker", Round: 1, SessionID: "sess-s185-ep1", Model: workerModel},
		{Timestamp: now.Add(-30 * time.Second), RunID: RunIDStage12, NodeAddr: sp.addr, Epoch: 1, ProcessID: procID, EventID: "s185-6", Kind: "assistant_usage", Text: "Worker turn telemetry", Usage: &harnessruntime.TokenUsage{InputTokens: 41800, OutputTokens: 5290, ReasoningTokens: 2840, CacheReadTokens: 27900}, SessionRole: "worker", Round: 1, SessionID: "sess-s185-ep1", Model: workerModel},
	}
	return seedLogShard(ctx, blobs, RunIDStage12, sp.addr, 1, ep1)
}

func buildStage12PlanArchive(ctx context.Context, store *MemBlobStore, blobKey string, slices []stage12SliceSpec) (blob.ObjectMeta, error) {
	tmpDir, err := os.MkdirTemp("", "sofa-uidemo-stage12-*")
	if err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("create temp stage12 plan dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	configDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(configDir, 0o750); err != nil {
		return blob.ObjectMeta{}, err
	}

	var hclBuf strings.Builder
	hclBuf.WriteString(stage12PlanHCLPreamble)
	nodes, lineCursor := buildStage12WorkerSpecs(slices, &hclBuf)
	nodes = append(nodes, buildStage12MergeSpecs(lineCursor, &hclBuf)...)

	hclPath := filepath.Join(configDir, "main.sofa.hcl")
	if err := os.WriteFile(hclPath, []byte(hclBuf.String()), 0o600); err != nil {
		return blob.ObjectMeta{}, err
	}

	planned, err := plan.New(plan.Args{
		Directory:  configDir,
		BundlePath: "config",
		Nodes:      nodes,
		Context: map[string]cty.Value{
			"var": stage12PlanVars(),
		},
	})
	if err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("construct stage12 demo plan: %w", err)
	}

	return saveStage12PlanArchive(ctx, store, blobKey, tmpDir, configDir, planned)
}

const stage12PlanHCLPreamble = `variable "repo_url" {
  type        = string
  default     = "https://github.com/example-org/sofa.git"
  description = "Git repository URL for the Stage 12 nib substrate extraction pipeline."
}

variable "base_branch" {
  type        = string
  default     = "main"
  description = "Base Git branch to branch Stage 12 workers from."
}

variable "work_sandbox_image" {
  type        = string
  default     = "ghcr.io/example-org/sofa-dev:go1.27-node22"
  description = "Container image used by worker and merge sandboxes."
}

variable "work_model" {
  type        = string
  default     = "claude-sonnet-4"
  description = "Model identifier used by Copilot implementation workers."
}

variable "codex_model" {
  type        = string
  default     = "gpt-5-codex"
  description = "Model identifier used by Codex implementation workers."
}

variable "qc_model" {
  type        = string
  default     = "claude-opus-4"
  description = "Model identifier used by Claude QC audit sessions."
}

variable "work_api_key" {
  type        = string
  sensitive   = true
  description = "Sensitive API key for worker model provider (masked in Variables drawer)."
}

variable "qc_api_key" {
  type        = string
  sensitive   = true
  description = "Sensitive API key for QC model provider (masked in Variables drawer)."
}
`

func buildStage12WorkerSpecs(slices []stage12SliceSpec, hclBuf *strings.Builder) ([]plan.NodeSpec, int) {
	nodes := make([]plan.NodeSpec, 0, len(slices)+3)
	lineCursor := 50
	for _, sp := range slices {
		name := strings.TrimPrefix(sp.addr, "worker.")
		prompt := fmt.Sprintf("Implement Stage 12 Slice %s (%s).", strings.TrimPrefix(name, "s"), sp.slug)
		src := fmt.Sprintf(`worker %q {
  harness = harness.%s
  sandbox = sandbox.%s
  prompt  = %q
}`, name, sp.harness, sp.sandbox, prompt)
		hclBuf.WriteString("\n" + src + "\n")
		nodes = append(nodes, plan.NodeSpec{
			Address:          sp.addr,
			CanonicalAddress: sp.addr,
			Kind:             "worker",
			Dependencies:     sp.deps,
			Config: cty.ObjectVal(map[string]cty.Value{
				"prompt":  cty.StringVal(prompt),
				"harness": cty.StringVal("harness." + sp.harness),
				"sandbox": cty.StringVal("sandbox." + sp.sandbox),
			}),
			Origin: plan.Origin{
				Filename:    "main.sofa.hcl",
				StartLine:   lineCursor,
				StartColumn: 1,
				EndLine:     lineCursor + 4,
				EndColumn:   2,
				Source:      src,
			},
		})
		lineCursor += 6
	}
	return nodes, lineCursor
}

func buildStage12MergeSpecs(lineCursor int, hclBuf *strings.Builder) []plan.NodeSpec {
	phase2Src := `merge "phase2_join" {
  depends_on = [worker.s176, worker.s181, worker.s182]
}`
	phase3Src := `merge "phase3_join" {
  depends_on = [worker.s183, worker.s185]
}`
	preserveSrc := `preserve "stage12_branch" {
  depends_on = [worker.s192]
}`
	hclBuf.WriteString("\n" + phase2Src + "\n\n" + phase3Src + "\n\n" + preserveSrc + "\n")

	return []plan.NodeSpec{
		{
			Address:          "merge.phase2_join",
			CanonicalAddress: "merge.phase2_join",
			Kind:             "merge",
			Dependencies:     []string{"worker.s175", "worker.s176", "worker.s177", "worker.s178", "worker.s179", "worker.s180", "worker.s181", "worker.s182"},
			Config:           cty.EmptyObjectVal,
			Origin:           plan.Origin{Filename: "main.sofa.hcl", StartLine: lineCursor, StartColumn: 1, EndLine: lineCursor + 2, EndColumn: 2, Source: phase2Src},
		},
		{
			Address:          "merge.phase3_join",
			CanonicalAddress: "merge.phase3_join",
			Kind:             "merge",
			Dependencies:     []string{"merge.phase2_join", "worker.s183", "worker.s184", "worker.s185"},
			Config:           cty.EmptyObjectVal,
			Origin:           plan.Origin{Filename: "main.sofa.hcl", StartLine: lineCursor + 4, StartColumn: 1, EndLine: lineCursor + 6, EndColumn: 2, Source: phase3Src},
		},
		{
			Address:          "preserve.stage12_branch",
			CanonicalAddress: "preserve.stage12_branch",
			Kind:             "preserve",
			Dependencies:     []string{"worker.s192"},
			Config:           cty.EmptyObjectVal,
			Origin:           plan.Origin{Filename: "main.sofa.hcl", StartLine: lineCursor + 8, StartColumn: 1, EndLine: lineCursor + 10, EndColumn: 2, Source: preserveSrc},
		},
	}
}

func stage12PlanVars() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"repo_url":           cty.StringVal("https://github.com/example-org/sofa.git"),
		"base_branch":        cty.StringVal("main"),
		"work_sandbox_image": cty.StringVal("ghcr.io/example-org/sofa-dev:go1.27-node22"),
		"work_model":         cty.StringVal("claude-sonnet-4"),
		"codex_model":        cty.StringVal("gpt-5-codex"),
		"qc_model":           cty.StringVal("claude-opus-4"),
		"work_api_key":       cty.StringVal("demo-masked-work-key"),
		"qc_api_key":         cty.StringVal("demo-masked-qc-key"),
	})
}

func saveStage12PlanArchive(ctx context.Context, store *MemBlobStore, blobKey, tmpDir, configDir string, planned *plan.Plan) (blob.ObjectMeta, error) {
	archivePath := filepath.Join(tmpDir, "stage12.sofaplan")
	if err := plan.SaveArchive(archivePath, planned, plan.ArchiveSource{
		ConfigDir:     configDir,
		RootSourceDir: configDir,
	}); err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("save stage12 demo plan archive: %w", err)
	}
	//nolint:gosec // G304: archivePath is the temporary archive file created by the demo fixture
	raw, err := os.ReadFile(archivePath)
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	return store.Put(ctx, blobKey, bytes.NewReader(raw), "")
}
