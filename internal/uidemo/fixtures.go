package uidemo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/diverge"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/artifact"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/zclconf/go-cty/cty"
)

const (
	// RunIDInteractive is a rich interactive run backed by a real .sofaplan archive, multi-epoch
	// logs, board conversation, pending security decision with HTML widget, and artifacts.
	RunIDInteractive = "demo-interactive-full"
	// RunIDComplex exercises every node kind, status, module prefix, serialized_worker slices,
	// dynamic_worker children, after-chain traps, fallback history, and long labels/errors.
	RunIDComplex = "demo-complex-topology"
	// RunIDScale exercises 36+ nodes with two >6 homogeneous SUCCEEDED dynamic_worker groups for
	// compound folding alongside anomaly slices and downstream fan-in.
	RunIDScale = "demo-scale-40-nodes"
	// RunIDDiverged showcases sofa diverge lineage, reused_from badges, and HCL overrides.
	RunIDDiverged = "demo-diverged-hotfix"

	// InteractiveRunningNode is the RUNNING worker on RunIDInteractive with multi-epoch logs.
	InteractiveRunningNode = "worker.implement_dag_renderer"
	// InteractiveWaitingNode is the WAITING_HUMAN worker on RunIDInteractive with artifacts & widget.
	InteractiveWaitingNode = "worker.security_review_gate"
)

func seedAllFixtures(ctx context.Context, b *DemoBackend, blobs *MemBlobStore, now time.Time) error {
	// Build a real .sofaplan archive once and reuse it on Interactive and Diverged runs.
	planMeta, err := buildDemoPlanArchive(ctx, blobs, "plans/demo-interactive-full.sofaplan")
	if err != nil {
		return err
	}

	if err := seedStage12Run(ctx, b, blobs, now); err != nil {
		return err
	}
	if err := seedInteractiveRun(ctx, b, blobs, planMeta.Key, planMeta.SHA256, now); err != nil {
		return err
	}
	if err := seedComplexRun(ctx, b, blobs, now); err != nil {
		return err
	}
	if err := seedScaleRun(ctx, b, blobs, now); err != nil {
		return err
	}
	if err := seedDivergedRun(ctx, b, blobs, planMeta.Key, planMeta.SHA256, now); err != nil {
		return err
	}
	seedGlobalConfig(b, now)
	return nil
}

func seedGlobalConfig(b *DemoBackend, now time.Time) {
	_, _ = b.UpsertConfig(context.Background(), &config.UpsertEntriesReq{
		Scope: config.ScopeGlobal,
		Entries: []config.EntryInput{
			{Name: "SOFA_DEFAULT_MODEL", Value: "claude-sonnet-4", IsSecret: false},
			{Name: "GOFLAGS", Value: "-count=1", IsSecret: false},
			{Name: "GITHUB_TOKEN", Value: "ghp_demo_secret", IsSecret: true},
			{Name: "ANTHROPIC_API_KEY", Value: "sk-ant-demo-secret", IsSecret: true},
		},
	})
	_, _ = b.UpsertConfig(context.Background(), &config.UpsertEntriesReq{
		Scope:     config.ScopeNamespace,
		Namespace: "ui-demo",
		Entries: []config.EntryInput{
			{Name: "PREVIEW_ORIGIN", Value: "https://staging.sofa.internal", IsSecret: false},
			{Name: "DEPLOY_SIGNING_KEY", Value: "demo-signing-key", IsSecret: true},
		},
	})
	_, _ = b.UpsertVars(context.Background(), &config.UpsertVarsReq{
		Scope:     config.ScopeNamespace,
		Namespace: "ui-demo",
		Entries: []config.VarInput{
			{Name: "target_env", Value: json.RawMessage(`"staging"`), Sensitive: false},
			{Name: "max_parallel_slices", Value: json.RawMessage(`4`), Sensitive: false},
			{Name: "enable_canary_gate", Value: json.RawMessage(`true`), Sensitive: false},
			{Name: "release_tags", Value: json.RawMessage(`["dag-ui","stage6","canary"]`), Sensitive: false},
			{Name: "deploy_api_token", Value: json.RawMessage(`"tok_demo_secret"`), Sensitive: true},
		},
	})
}

func putArtifact(ctx context.Context, blobs *MemBlobStore, id, name, typ, relPath, blobKey, content string) (artifact.PublishedArtifact, error) {
	meta, err := blobs.Put(ctx, blobKey, bytes.NewReader([]byte(content)), "")
	if err != nil {
		return artifact.PublishedArtifact{}, err
	}
	return artifact.PublishedArtifact{
		ID:            id,
		Name:          name,
		Type:          typ,
		RelPath:       relPath,
		ContainerPath: "/workspace/artifacts/" + relPath,
		BlobKey:       meta.Key,
		SHA256:        meta.SHA256,
		SizeBytes:     meta.SizeBytes,
	}, nil
}

func seedLogShard(ctx context.Context, blobs *MemBlobStore, runID, nodeAddr string, epoch uint64, events []daemon.LogEvent) error {
	var buf bytes.Buffer
	for _, ev := range events {
		raw, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	_, err := blobs.Put(ctx, daemon.NodeLogBlobKey(runID, nodeAddr, epoch), &buf, "")
	return err
}

func intPtr(v int) *int { return &v }

func makeRichWorkerConfig(model, prompt, upstreamRef string, withQC bool) *node.WorkerConfigSummary {
	cfg := &node.WorkerConfigSummary{
		Source:              "dispatch",
		Model:               model,
		Profile:             "engineering-default",
		ReasoningEffort:     "high",
		Sandbox:             makeRichSandboxSummary(),
		Harness:             makeRichHarnessSummary(),
		ModelProvider:       makeRichProviderSummary(),
		UpstreamRef:         upstreamRef,
		BaseSHA:             "7a9f2c1b88d04e11",
		RequiredArch:        "linux/amd64",
		Permission:          "workspace_write",
		WritablePaths:       []string{"web/src/**", "internal/**"},
		Timeout:             "45m",
		CheckpointRounds:    4,
		CheckpointToolCalls: 25,
		CheckpointInterval:  "5m",
		MaxProtocolAttempts: 3,
		Retry:               makeRichRetrySummary(),
		AllowedTools:        []string{"read_file", "edit_file", "write_file", "run_command", "sofa_post_message"},
		DisallowedTools:     []string{"git_push_force"},
		ToolCallQuota:       map[string]int{"run_command": 80, "edit_file": 120},
		Skills:              []string{"speckit-implement", "vue-testing"},
		Artifacts:           []node.ArtifactDeclSummary{{Name: "architecture-spec.md", Type: "markdown"}, {Name: "layout-benchmarks.json", Type: "json"}},
		Imports:             []node.ImportArtifactSummary{{Name: "architecture-spec.md", Desc: "Approved DAG layout specification from upstream planner"}},
		SystemPrompt:        "Follow AGENTS.md, keep changes TDD-verified, and post concise board updates before asking for human review.",
		Prompt:              prompt,
		Fallbacks: []node.FallbackSummary{
			{Name: "replan_on_qc_exhausted", On: []string{"qc_failed", "gatekeeper_failed"}, Target: "worker.plan_architecture", MaxReworks: 2, Artifacts: []string{"architecture-spec.md"}},
		},
	}
	if withQC {
		cfg.QC = makeRichQCConfig()
	}
	return cfg
}

func makeRichSandboxSummary() *node.ResolvedSandboxSummary {
	return &node.ResolvedSandboxSummary{
		Address: "sandbox.podman_ci",
		Runtime: "podman",
		Image:   "ghcr.io/lonegunmanb/sofa-dev:go1.24-node22",
		Network: "bridge",
		Resources: &sandboxspec.ResourcesSpec{
			CPUs:   "4",
			Memory: "8Gi",
		},
		Mounts: []node.SandboxMountSummary{
			{Source: "/var/cache/go-build", Target: "/root/.cache/go-build", ReadOnly: false},
			{Source: "/etc/ssl/certs", Target: "/etc/ssl/certs", ReadOnly: true},
		},
	}
}

func makeRichHarnessSummary() *node.ResolvedHarnessSummary {
	return &node.ResolvedHarnessSummary{
		Address: "harness.copilot",
		Name:    "sofa-harness-copilot",
		Source:  "github.com/lonegunmanb/sofa-harness-copilot",
		Version: "0.4.2",
	}
}

func makeRichProviderSummary() *node.ResolvedProviderSummary {
	return &node.ResolvedProviderSummary{
		Address:   "model_provider.anthropic",
		Type:      "anthropic",
		Endpoint:  "https://api.anthropic.com",
		WireAPI:   "messages",
		Transport: "http",
		APIKeyRef: "secret.ANTHROPIC_API_KEY",
	}
}

func makeRichRetrySummary() *node.RetrySummary {
	return &node.RetrySummary{
		LifecycleRetries:  intPtr(2),
		ModelCallRetries:  intPtr(4),
		Interval:          "3s",
		MaxInterval:       "30s",
		ErrorMessageRegex: []string{"rate_limit_exceeded", "503 Service Unavailable"},
	}
}

func makeRichQCConfig() *node.WorkerQCSummary {
	return &node.WorkerQCSummary{
		Model:                  "claude-opus-4",
		Profile:                "strict-reviewer",
		ReasoningEffort:        "high",
		ModelProvider:          "model_provider.anthropic",
		Harness:                "harness.copilot",
		Sandbox:                "sandbox.podman_ci",
		Permission:             "read_only",
		MaxQCRounds:            3,
		MaxQCNegotiationRounds: 2,
		MaxGatekeeperReworks:   2,
		Criteria: map[string]string{
			"layout_determinism": "DagLayout produces byte-identical coordinates across reloads and compound folds.",
			"csp_isolation":      "Sandboxed HTML previews never relax connect-src 'none' or allow-same-origin.",
			"test_coverage":      "All new components and composables ship with Vitest specs.",
		},
		Gatekeepers: []node.GatekeeperSummary{
			{
				Name:             "frontend_vitest",
				Command:          []string{"npm", "--prefix", "web", "test", "--", "--run"},
				WorkingDir:       "/workspace",
				Timeout:          "5m",
				ExpectExitCode:   0,
				RequireCleanTree: false,
			},
			{
				Name:             "go_vet_and_unit",
				Command:          []string{"go", "test", "./internal/server/...", "-count=1"},
				WorkingDir:       "/workspace",
				Timeout:          "8m",
				ExpectExitCode:   0,
				RequireCleanTree: true,
			},
		},
		AllowedTools: []string{"read_file", "run_command"},
	}
}

func makeDecisionRequestEntry(id string, seq uint64, card node.DecisionCard) session.ConversationEntry {
	return session.ConversationEntry{
		ID:           id,
		TimelineSeq:  seq,
		Epoch:        card.Epoch,
		Kind:         session.ConversationKindDecisionRequest,
		CardID:       card.CardID,
		DecisionKind: string(card.Kind),
		Question:     card.Question,
		Context:      card.Context,
		Options:      card.Options,
		Recommended:  card.Recommended,
		CreatedAt:    card.CreatedAt,
	}
}

func makeEvaluatedOutput(name, desc string, val cty.Value, sensitive bool) run.EvaluatedOutput {
	wire, _ := run.EncodeWireValue(val)
	return run.EvaluatedOutput{
		Name:        name,
		Description: desc,
		Sensitive:   sensitive || wire.Sensitive,
		HasMarks:    wire.HasMarks,
		Unknown:     wire.Unknown,
		TypeJSON:    wire.TypeJSON,
		ValueJSON:   wire.ValueJSON,
	}
}

// --- Run 1: Interactive Full-Featured Run ---

func seedInteractiveRun(ctx context.Context, b *DemoBackend, blobs *MemBlobStore, planKey, planSHA string, now time.Time) error {
	arts, err := seedInteractiveArtifacts(ctx, blobs)
	if err != nil {
		return err
	}

	if err := seedInteractiveNodeLogs(ctx, blobs, now); err != nil {
		return err
	}

	pendingSecCard := interactiveSecurityDecisionCard(now, arts)
	answeredArchCard := interactiveArchDecisionCard(now)

	b.runs[RunIDInteractive] = interactiveRunState(planKey, planSHA, now, arts)
	b.runOrder = append(b.runOrder, RunIDInteractive)

	b.seedInteractiveNodes(now, pendingSecCard, answeredArchCard)
	return nil
}

type interactiveArtifacts struct {
	archMD      artifact.PublishedArtifact
	metricsJSON artifact.PublishedArtifact
	secHTML     artifact.PublishedArtifact
	secReportMD artifact.PublishedArtifact
	widgetKey   string
	widgetSHA   string
}

const interactiveCSPMatrixHTML = `<!doctype html><html><head><meta charset="utf-8"><style>
body{font-family:system-ui,sans-serif;background:#0f172a;color:#e2e8f0;margin:0;padding:16px}
h2{margin:0 0 12px;font-size:16px;color:#38bdf8}
table{width:100%;border-collapse:collapse;font-size:13px}
th,td{border:1px solid #334155;padding:8px 10px;text-align:left}
th{background:#1e293b;color:#94a3b8}
.ok{color:#4ade80;font-weight:600}.warn{color:#fbbf24;font-weight:600}
</style></head><body>
<h2>Sandboxed Artifact Preview — CSP Isolation Matrix</h2>
<table>
<tr><th>Surface</th><th>CSP Directive</th><th>Egress</th><th>Status</th></tr>
<tr><td>Artifact HTML Preview</td><td><code>sandbox allow-scripts; connect-src 'none'</code></td><td>Blocked</td><td class="ok">VERIFIED</td></tr>
<tr><td>Decision Widget</td><td><code>sandbox allow-scripts; form-action 'none'</code></td><td>Blocked</td><td class="ok">VERIFIED</td></tr>
<tr><td>Preview Ticket</td><td>HMAC-SHA256 scoped to (run_id, artifact_id)</td><td>5m TTL</td><td class="warn">REVIEW</td></tr>
</table>
</body></html>`

const interactiveDecisionWidgetHTML = `<!doctype html><html><head><meta charset="utf-8"><style>
body{font-family:system-ui,sans-serif;background:#0b1220;color:#e2e8f0;margin:0;padding:14px}
.card{border:1px solid #334155;border-radius:10px;padding:12px;background:#111827}
.row{display:flex;justify-content:space-between;padding:6px 0;border-bottom:1px solid #1f2937;font-size:13px}
.row:last-child{border-bottom:none}
.pill{padding:2px 8px;border-radius:999px;font-size:11px;font-weight:600}
.p-strict{background:#064e3b;color:#6ee7b7}.p-relax{background:#78350f;color:#fde68a}
button{margin-top:10px;background:#2563eb;color:#fff;border:none;border-radius:6px;padding:6px 10px;cursor:pointer;font-size:12px}
</style></head><body><div class="card">
<div class="row"><span>Option A: Keep strict <code>connect-src 'none'</code></span><span class="pill p-strict">Recommended</span></div>
<div class="row"><span>Option B: Allow <code>img-src https:</code> for external badges</span><span class="pill p-relax">Medium Risk</span></div>
<div class="row"><span>Blast Radius</span><span>3 downstream nodes + release merge</span></div>
<button onclick="document.getElementById('out').textContent='Interactive widget JS works inside sandbox!'">Test Sandbox JS</button>
<div id="out" style="margin-top:8px;font-size:12px;color:#38bdf8"></div>
</div></body></html>`

func seedInteractiveArtifacts(ctx context.Context, blobs *MemBlobStore) (*interactiveArtifacts, error) {
	archMD, err := putArtifact(ctx, blobs, "art-arch-spec", "architecture-spec.md", "markdown", "docs/architecture-spec.md",
		"artifacts/"+RunIDInteractive+"/architecture-spec.md",
		"# DAG Canvas Architecture Spec\n\n## Goals\n- Zero-jitter pan & zoom at 60fps with 50+ nodes.\n- Deterministic rank layout with compound folding for >6 homogeneous completed slices.\n- Ticketed iframe sandbox preview (`sandbox allow-scripts`, zero egress).\n\n## Edge Routing\nPorts stay pinned at `PORT_OFFSET_Y = 44` so expanding an inline card never swings incoming or outgoing Bézier curves.\n")
	if err != nil {
		return nil, err
	}
	metricsJSON, err := putArtifact(ctx, blobs, "art-bench-json", "layout-benchmarks.json", "json", "reports/layout-benchmarks.json",
		"artifacts/"+RunIDInteractive+"/layout-benchmarks.json",
		`{"nodes":42,"edges":58,"layout_ms":1.84,"compound_groups":2,"dropped_frames":0,"memory_mb":14.2}`)
	if err != nil {
		return nil, err
	}
	secHTML, err := putArtifact(ctx, blobs, "art-csp-matrix", "csp-isolation-matrix.html", "html", "reports/csp-isolation-matrix.html",
		"artifacts/"+RunIDInteractive+"/csp-isolation-matrix.html", interactiveCSPMatrixHTML)
	if err != nil {
		return nil, err
	}
	secReportMD, err := putArtifact(ctx, blobs, "art-sec-report", "security-audit.md", "markdown", "reports/security-audit.md",
		"artifacts/"+RunIDInteractive+"/security-audit.md",
		"# Security Review Report\n\n- **Finding 1 (P0)**: Preview tickets are strictly bound to `(run_id, artifact_id)`.\n- **Finding 2 (P1)**: `connect-src 'none'` prevents exfiltration from untrusted agent-authored HTML.\n- **Recommendation**: Keep strict ticket-only mode for decision widgets.\n")
	if err != nil {
		return nil, err
	}
	widgetMeta, err := blobs.Put(ctx, "widgets/"+RunIDInteractive+"/dec-sec-csp-01.html", bytes.NewReader([]byte(interactiveDecisionWidgetHTML)), "")
	if err != nil {
		return nil, err
	}
	return &interactiveArtifacts{
		archMD:      archMD,
		metricsJSON: metricsJSON,
		secHTML:     secHTML,
		secReportMD: secReportMD,
		widgetKey:   widgetMeta.Key,
		widgetSHA:   widgetMeta.SHA256,
	}, nil
}

func seedInteractiveNodeLogs(ctx context.Context, blobs *MemBlobStore, now time.Time) error {
	if err := seedLogShard(ctx, blobs, RunIDInteractive, InteractiveRunningNode, 1, interactiveEpoch1Logs(now)); err != nil {
		return err
	}
	if err := seedLogShard(ctx, blobs, RunIDInteractive, InteractiveRunningNode, 2, interactiveEpoch2Logs(now)); err != nil {
		return err
	}
	// Logs for plan_architecture and security_review_gate so no node has empty logs.
	_ = seedLogShard(ctx, blobs, RunIDInteractive, "worker.plan_architecture", 1, []daemon.LogEvent{
		{Timestamp: now.Add(-35 * time.Minute), RunID: RunIDInteractive, NodeAddr: "worker.plan_architecture", Epoch: 1, ProcessID: "worker-cpu-build-02", Kind: "system", Text: "Workspace initialized at commit 7a9f2c1b", SessionRole: "worker", Round: 1},
		{Timestamp: now.Add(-32 * time.Minute), RunID: RunIDInteractive, NodeAddr: "worker.plan_architecture", Epoch: 1, ProcessID: "worker-cpu-build-02", Kind: "tool_call", ToolName: "write_file", Text: "Writing docs/architecture-spec.md and reports/layout-benchmarks.json", SessionRole: "worker", Round: 1},
		{Timestamp: now.Add(-30 * time.Minute), RunID: RunIDInteractive, NodeAddr: "worker.plan_architecture", Epoch: 1, ProcessID: "worker-cpu-build-02", Kind: "assistant_delta", Text: "Published 2 artifacts and committed branch sofa/work/plan-architecture.", SessionRole: "worker", Round: 1},
	})
	_ = seedLogShard(ctx, blobs, RunIDInteractive, InteractiveWaitingNode, 1, []daemon.LogEvent{
		{Timestamp: now.Add(-8 * time.Minute), RunID: RunIDInteractive, NodeAddr: InteractiveWaitingNode, Epoch: 1, ProcessID: "worker-cpu-build-02", Kind: "tool_call", ToolName: "run_command", Text: "Auditing Content-Security-Policy headers across /artifacts/*/content and /decisions/*/widget", SessionRole: "worker", Round: 1},
		{Timestamp: now.Add(-6 * time.Minute), RunID: RunIDInteractive, NodeAddr: InteractiveWaitingNode, Epoch: 1, ProcessID: "worker-cpu-build-02", Kind: "assistant_delta", Text: "Raised decision card dec-sec-csp-01 with interactive CSP comparison widget; awaiting human decision.", SessionRole: "worker", Round: 1},
	})
	return nil
}

func interactiveEpoch1Logs(now time.Time) []daemon.LogEvent {
	ep1Logs := make([]daemon.LogEvent, 0, 120)
	for i := 1; i <= 120; i++ {
		kind := "assistant_delta"
		toolName := ""
		text := fmt.Sprintf("[epoch 1] step %03d: analysing SVG path geometry and DagCanvas wheel zoom inertia", i)
		errText := ""
		if i%10 == 0 {
			kind = "tool_call"
			toolName = "run_command"
			text = fmt.Sprintf("npm --prefix web test -- --run src/lib/dagLayout.spec.ts (attempt %d)", i/10)
		}
		if i == 120 {
			kind = "error"
			errText = "Gatekeeper rejected epoch 1: DagCanvas.spec.ts failed assertion on compound group height (expected 104, got 88)"
			text = "Epoch 1 terminated by QC gatekeeper; scheduling epoch 2 rework."
		}
		ep1Logs = append(ep1Logs, daemon.LogEvent{
			Timestamp:   now.Add(-25*time.Minute + time.Duration(i)*time.Second),
			RunID:       RunIDInteractive,
			NodeAddr:    InteractiveRunningNode,
			Epoch:       1,
			ProcessID:   "worker-gpu-h100-01",
			EventID:     fmt.Sprintf("ep1-%04d", i),
			Kind:        kind,
			ToolName:    toolName,
			Text:        text,
			Error:       errText,
			SessionRole: "worker",
			Round:       1,
			SessionID:   "sess-ep1",
			Model:       "claude-sonnet-4",
		})
	}
	return ep1Logs
}

func interactiveEpoch2Logs(now time.Time) []daemon.LogEvent {
	ep2Logs := make([]daemon.LogEvent, 0, 650)
	for i := 1; i <= 650; i++ {
		kind := "assistant_delta"
		toolName := ""
		text := fmt.Sprintf("[epoch 2] line %04d: streaming incremental DAG layout telemetry and verifying virtualized LogTable viewport stability", i)
		var usage *harnessruntime.TokenUsage
		switch {
		case i%25 == 0:
			kind = "tool_call"
			toolName = "edit_file"
			text = fmt.Sprintf("Editing web/src/components/DagCanvas.vue — adjusting zoom clamp [0.25, 2.5] and keyboard shortcut handler (chunk %d)", i/25)
		case i%25 == 1:
			kind = "tool_result"
			toolName = "edit_file"
			text = "Applied patch cleanly. Authorization header redacted: Bearer [REDACTED] | Long line stress test: " + strings.Repeat("segment_alpha_beta_gamma_", 6)
		case i%50 == 0:
			kind = "assistant_usage"
			text = fmt.Sprintf("Turn %d completed with 0 warnings", i/50)
			usage = &harnessruntime.TokenUsage{
				InputTokens:     14200 + int64(i*10),
				OutputTokens:    1850 + int64(i*3),
				ReasoningTokens: 920 + int64(i),
				CacheReadTokens: 8400 + int64(i*4),
			}
		}
		ep2Logs = append(ep2Logs, daemon.LogEvent{
			Timestamp:   now.Add(-12*time.Minute + time.Duration(i)*time.Second),
			RunID:       RunIDInteractive,
			NodeAddr:    InteractiveRunningNode,
			Epoch:       2,
			ProcessID:   "worker-gpu-h100-01",
			EventID:     fmt.Sprintf("ep2-%04d", i),
			Kind:        kind,
			ToolName:    toolName,
			Text:        text,
			Usage:       usage,
			SessionRole: "worker",
			Round:       2,
			SessionID:   "sess-ep2",
			Model:       "claude-sonnet-4",
		})
	}
	return append(ep2Logs, interactiveEpoch2Tail(now)...)
}

func interactiveEpoch2Tail(now time.Time) []daemon.LogEvent {
	return []daemon.LogEvent{
		{
			Timestamp:   now.Add(-90 * time.Second),
			RunID:       RunIDInteractive,
			NodeAddr:    InteractiveRunningNode,
			Epoch:       2,
			ProcessID:   "worker-gpu-h100-01",
			EventID:     "ep2-gk-1",
			Kind:        "tool_result",
			ToolName:    "frontend_vitest",
			Text:        "Gatekeeper frontend_vitest exited 0 (18/18 passed)",
			SessionRole: "gatekeeper",
			Round:       1,
		},
		{
			Timestamp:   now.Add(-75 * time.Second),
			RunID:       RunIDInteractive,
			NodeAddr:    InteractiveRunningNode,
			Epoch:       2,
			ProcessID:   "worker-gpu-h100-01",
			EventID:     "ep2-qc-r1",
			Kind:        "assistant_delta",
			Text:        "QC round 1 review: layout determinism looks solid; requesting one extra test for narrow viewport.",
			SessionRole: "qc",
			Round:       1,
			SessionID:   "sess-qc-dag-01",
			Model:       "claude-opus-4",
		},
		{
			Timestamp:   now.Add(-70 * time.Second),
			RunID:       RunIDInteractive,
			NodeAddr:    InteractiveRunningNode,
			Epoch:       2,
			ProcessID:   "worker-gpu-h100-01",
			EventID:     "ep2-qc-r1-usage",
			Kind:        "assistant_usage",
			Usage:       &harnessruntime.TokenUsage{InputTokens: 18400, OutputTokens: 2150, ReasoningTokens: 1640, CacheReadTokens: 12000},
			SessionRole: "qc",
			Round:       1,
			SessionID:   "sess-qc-dag-01",
			Model:       "claude-opus-4",
		},
		{
			Timestamp:   now.Add(-30 * time.Second),
			RunID:       RunIDInteractive,
			NodeAddr:    InteractiveRunningNode,
			Epoch:       2,
			ProcessID:   "worker-gpu-h100-01",
			EventID:     "ep2-qc-r2",
			Kind:        "assistant_delta",
			Text:        "QC round 2 review in progress: verifying updated responsive snapshot.",
			SessionRole: "qc",
			Round:       2,
			SessionID:   "sess-qc-dag-02",
			Model:       "claude-opus-4",
		},
		{
			Timestamp:   now.Add(-25 * time.Second),
			RunID:       RunIDInteractive,
			NodeAddr:    InteractiveRunningNode,
			Epoch:       2,
			ProcessID:   "worker-gpu-h100-01",
			EventID:     "ep2-qc-r2-usage",
			Kind:        "assistant_usage",
			Usage:       &harnessruntime.TokenUsage{InputTokens: 9600, OutputTokens: 1120, ReasoningTokens: 880, CacheReadTokens: 6400},
			SessionRole: "qc",
			Round:       2,
			SessionID:   "sess-qc-dag-02",
			Model:       "claude-opus-4",
		},
	}
}

func interactiveSecurityDecisionCard(now time.Time, arts *interactiveArtifacts) node.DecisionCard {
	return node.DecisionCard{
		CardID:            "dec-sec-csp-01",
		RunID:             RunIDInteractive,
		NodeAddr:          InteractiveWaitingNode,
		Epoch:             1,
		Kind:              node.DecisionKindRequestDecision,
		Status:            node.DecisionStatusPending,
		Category:          session.DecisionCategorySecurity,
		Tags:              []string{"csp-sandbox", "iframe-isolation", "p0-review"},
		Question:          "Should the Artifact & Decision Widget sandbox stay locked to connect-src 'none' and img-src data: blob:, or allow external HTTPS images?",
		Context:           "The security audit verified that ticketed previews isolate agent-authored HTML without allow-same-origin. Allowing img-src https: would let untrusted HTML ping external tracking pixels.",
		Options:           []string{"Keep strict zero-egress CSP (Recommended)", "Allow img-src https: for external badges", "Disable HTML widget previews entirely"},
		Recommended:       "Keep strict zero-egress CSP (Recommended)",
		RecommendedReason: "Prevents DNS/HTTP exfiltration from untrusted agent-generated HTML while preserving inline SVG and data-URI charts.",
		OptionHints: map[string]string{
			"Keep strict zero-egress CSP (Recommended)": "Zero network egress; inline SVG & Canvas charts still render.",
			"Allow img-src https: for external badges":  "Opens passive image beacon exfiltration channel.",
			"Disable HTML widget previews entirely":     "Falls back to plain text / markdown only.",
		},
		CommitSHA:     "c4e891a03f2b7d11223344556677889900aabbcc",
		ArtifactIDs:   []string{arts.secHTML.ID, arts.secReportMD.ID},
		Artifacts:     []artifact.PublishedArtifact{arts.secHTML, arts.secReportMD},
		HasWidget:     true,
		WidgetBlobKey: arts.widgetKey,
		WidgetSHA256:  arts.widgetSHA,
		Snapshot: &node.DecisionContextSnapshot{
			NodeKind:           "worker",
			WorkBranch:         "sofa/work/security-review-gate",
			CommitSHA:          "c4e891a03f2b",
			LastCheckpointSeq:  2,
			Completed:          []string{"Audited artifact preview-ticket HMAC scope", "Verified sandbox iframe headers"},
			TestEvidence:       []string{"PASS TestArtifactPreviewCSPIsolation (0.14s)", "PASS TestDecisionWidgetZeroEgress (0.09s)"},
			RecentHumanContext: "Keep the dashboard safe against untrusted agent HTML.",
		},
		CreatedAt: now.Add(-6 * time.Minute),
		UpdatedAt: now.Add(-6 * time.Minute),
	}
}

func interactiveArchDecisionCard(now time.Time) node.DecisionCard {
	answeredAt := now.Add(-29 * time.Minute)
	return node.DecisionCard{
		CardID:         "dec-arch-00",
		RunID:          RunIDInteractive,
		NodeAddr:       "worker.plan_architecture",
		Epoch:          1,
		Kind:           node.DecisionKindRequestDecision,
		Status:         node.DecisionStatusAnswered,
		Category:       session.DecisionCategoryArchitecture,
		Tags:           []string{"dag-layout", "compound-folding"},
		Question:       "What threshold should trigger compound group folding for homogeneous completed dynamic_worker slices?",
		Context:        "Folding too early hides small 3-4 slice pipelines; folding above 6 keeps 40-node DAGs readable.",
		Options:        []string{"Fold when > 6 completed slices", "Fold when > 10 completed slices", "Never fold automatically"},
		Recommended:    "Fold when > 6 completed slices",
		SelectedOption: "Fold when > 6 completed slices",
		AnswerText:     "Confirmed — keep anomalies (FAILED / WAITING_HUMAN / RUNNING) unfolded outside the group.",
		CreatedAt:      now.Add(-34 * time.Minute),
		UpdatedAt:      answeredAt,
		AnsweredAt:     &answeredAt,
	}
}

func interactiveRunState(planKey, planSHA string, now time.Time, arts *interactiveArtifacts) *run.GetRunStateResp {
	return &run.GetRunStateResp{
		RunID:       RunIDInteractive,
		Namespace:   "ui-demo",
		Status:      run.RunStatusWaitingHuman,
		PlanBlobKey: planKey,
		PlanSHA256:  planSHA,
		CreatedAt:   now.Add(-40 * time.Minute),
		UpdatedAt:   now.Add(-1 * time.Minute),
		Nodes:       interactiveRunNodes(arts),
		Outputs: map[string]run.EvaluatedOutput{
			"preview_url":          makeEvaluatedOutput("preview_url", "Staging dashboard preview endpoint.", cty.StringVal("https://staging.sofa.internal/preview/ui-demo"), false),
			"signed_release_token": makeEvaluatedOutput("signed_release_token", "Sensitive output masked by the server.", cty.StringVal("tok_demo_secret"), true),
		},
		PublishedArtifacts: map[string]artifact.PublishedArtifact{
			arts.archMD.ID:      arts.archMD,
			arts.metricsJSON.ID: arts.metricsJSON,
			arts.secHTML.ID:     arts.secHTML,
			arts.secReportMD.ID: arts.secReportMD,
		},
	}
}

func interactiveRunNodes(arts *interactiveArtifacts) []run.NodeRunSummary {
	return []run.NodeRunSummary{
		{
			Address:          "worker.plan_architecture",
			CanonicalAddress: "worker.plan_architecture",
			Kind:             "worker",
			Status:           node.StatusSucceeded,
			CurrentEpoch:     1,
			WorkBranch:       "sofa/work/plan-architecture",
			CommitSHA:        "7a9f2c1b88d04e11aa22bb33cc44dd55ee66ff77",
			Artifacts:        []artifact.PublishedArtifact{arts.archMD, arts.metricsJSON},
		},
		{
			Address:          InteractiveRunningNode,
			CanonicalAddress: InteractiveRunningNode,
			Kind:             "worker",
			Status:           node.StatusRunning,
			CurrentEpoch:     2,
			WorkBranch:       "sofa/work/implement-dag-renderer",
			CommitSHA:        "b21e44d901a35f889900aabbccddeeff11223344",
			DependsOn:        []string{"worker.plan_architecture"},
		},
		{
			Address:          InteractiveWaitingNode,
			CanonicalAddress: InteractiveWaitingNode,
			Kind:             "worker",
			Status:           node.StatusWaitingHuman,
			CurrentEpoch:     1,
			WorkBranch:       "sofa/work/security-review-gate",
			CommitSHA:        "c4e891a03f2b7d11223344556677889900aabbcc",
			Artifacts:        []artifact.PublishedArtifact{arts.secHTML, arts.secReportMD},
			DependsOn:        []string{InteractiveRunningNode},
		},
		{
			Address:          "merge.release_integration",
			CanonicalAddress: "merge.release_integration",
			Kind:             "merge",
			Status:           node.StatusPending,
			CurrentEpoch:     0,
			DependsOn:        []string{InteractiveWaitingNode},
		},
	}
}

func (b *DemoBackend) seedInteractiveNodes(now time.Time, pendingSecCard, answeredArchCard node.DecisionCard) {
	b.nodes[nodeKey(RunIDInteractive, "worker.plan_architecture")] = interactivePlanNodeState(now, answeredArchCard)
	b.nodes[nodeKey(RunIDInteractive, InteractiveRunningNode)] = interactiveRunningNodeState(now)
	b.nodes[nodeKey(RunIDInteractive, InteractiveWaitingNode)] = interactiveWaitingNodeState(now, pendingSecCard)
	b.nodes[nodeKey(RunIDInteractive, "merge.release_integration")] = &node.GetNodeStateResp{
		RunID:        RunIDInteractive,
		NodeAddr:     "merge.release_integration",
		CurrentEpoch: 0,
		Status:       node.StatusPending,
	}
}

func interactivePlanNodeState(now time.Time, answeredArchCard node.DecisionCard) *node.GetNodeStateResp {
	answeredAt := *answeredArchCard.AnsweredAt
	return &node.GetNodeStateResp{
		RunID:           RunIDInteractive,
		NodeAddr:        "worker.plan_architecture",
		CurrentEpoch:    1,
		Status:          node.StatusSucceeded,
		WorkerProcessID: "worker-cpu-build-02",
		WorkerSession:   &node.SessionConfigSummary{Model: "claude-sonnet-4", Harness: "copilot", Sandbox: "podman"},
		QCSession:       &node.SessionConfigSummary{Model: "claude-opus-4", Harness: "copilot", Sandbox: "podman", MaxQCRounds: 2},
		WorkerConfig:    makeRichWorkerConfig("claude-sonnet-4", "Inspect the repository and emit an architecture design document with an HTML diagram.", "refs/heads/main", true),
		DecisionCards:   []node.DecisionCard{answeredArchCard},
		Conversation: []session.ConversationEntry{
			{ID: "c1", TimelineSeq: 1, Epoch: 1, Kind: session.ConversationKindAgentReply, Text: "Drafted DAG architecture spec and benchmark report.", CreatedAt: now.Add(-34 * time.Minute)},
			makeDecisionRequestEntry("c1b", 2, answeredArchCard),
			{ID: "c2", TimelineSeq: 3, Epoch: 1, Kind: session.ConversationKindDecisionResponse, CardID: answeredArchCard.CardID, SelectedOption: answeredArchCard.SelectedOption, Text: answeredArchCard.AnswerText, CreatedAt: answeredAt},
		},
	}
}

func interactiveRunningNodeState(now time.Time) *node.GetNodeStateResp {
	return &node.GetNodeStateResp{
		RunID:           RunIDInteractive,
		NodeAddr:        InteractiveRunningNode,
		CurrentEpoch:    2,
		Status:          node.StatusRunning,
		WorkerProcessID: "worker-gpu-h100-01",
		WorkerSession:   &node.SessionConfigSummary{Model: "claude-sonnet-4", ReasoningEffort: "high", Harness: "copilot", Sandbox: "podman", MaxQCRounds: 3},
		QCSession:       &node.SessionConfigSummary{Model: "claude-opus-4", Profile: "strict-reviewer", ReasoningEffort: "high", ModelProvider: "model_provider.anthropic", Harness: "copilot", Sandbox: "podman", MaxQCRounds: 3},
		WorkerConfig:    makeRichWorkerConfig("claude-sonnet-4", "Implement the pan/zoom DAG canvas, compound group folding, and live log streaming.", "sofa/work/plan-architecture", true),
		Checkpoints: []checkpoint.CheckpointRecord{
			{Seq: 1, TimelineSeq: 1, Epoch: 1, Branch: "sofa/work/implement-dag-renderer", FinalSHA: "aa11bb22cc33", Status: checkpoint.StatusComplete, Diary: session.DiaryInput{Completed: []string{"Initial DAG pan/zoom implementation (QC rejected compound height)"}}},
			{Seq: 2, TimelineSeq: 4, Epoch: 2, Branch: "sofa/work/implement-dag-renderer", FinalSHA: "b21e44d901a3", Status: checkpoint.StatusComplete, Diary: session.DiaryInput{Completed: []string{"Fixed compound group height & pinned PORT_OFFSET_Y=44; running Vitest suite"}}},
		},
		Conversation: []session.ConversationEntry{
			{ID: "m1", TimelineSeq: 2, Epoch: 1, Kind: session.ConversationKindHumanMessage, Text: "Make sure expanding an inline card does not jitter adjacent edges.", CreatedAt: now.Add(-22 * time.Minute)},
			{ID: "m2", TimelineSeq: 3, Epoch: 2, Kind: session.ConversationKindAgentReply, Text: "Fixed in epoch 2: ports are pinned at PORT_OFFSET_Y=44 in the header band.", CreatedAt: now.Add(-10 * time.Minute)},
			{ID: "m3", TimelineSeq: 5, Epoch: 2, Kind: session.ConversationKindHumanMessage, Text: "Also check long node names don't clip the status pill.", CreatedAt: now.Add(-3 * time.Minute)},
			{ID: "m4", TimelineSeq: 6, Epoch: 2, Kind: session.ConversationKindAgentReply, Text: "Verified text-overflow ellipsis with title tooltip on header labels. Finishing final test pass.", CreatedAt: now.Add(-2 * time.Minute)},
		},
	}
}

func interactiveWaitingNodeState(now time.Time, pendingSecCard node.DecisionCard) *node.GetNodeStateResp {
	return &node.GetNodeStateResp{
		RunID:           RunIDInteractive,
		NodeAddr:        InteractiveWaitingNode,
		CurrentEpoch:    1,
		Status:          node.StatusWaitingHuman,
		WorkerProcessID: "worker-cpu-build-02",
		WorkerSession:   &node.SessionConfigSummary{Model: "claude-opus-4", ReasoningEffort: "high", Harness: "copilot", Sandbox: "podman"},
		QCSession:       &node.SessionConfigSummary{Model: "claude-opus-4", Profile: "security-reviewer", ReasoningEffort: "high", ModelProvider: "model_provider.anthropic", Harness: "copilot", Sandbox: "podman", MaxQCRounds: 2},
		WorkerConfig:    makeRichWorkerConfig("claude-opus-4", "Audit the iframe sandbox CSP headers, preview ticket scoping, and token storage.", "sofa/work/implement-dag-renderer", true),
		DecisionCards:   []node.DecisionCard{pendingSecCard},
		Conversation: []session.ConversationEntry{
			{ID: "s1", TimelineSeq: 1, Epoch: 1, Kind: session.ConversationKindAgentReply, Text: "Completed CSP & preview-ticket audit. Raised decision card dec-sec-csp-01 with interactive matrix.", CreatedAt: now.Add(-7 * time.Minute)},
			makeDecisionRequestEntry("s2", 2, pendingSecCard),
		},
	}
}

// --- Run 2: Full-Spectrum Complex Topology ---

func seedComplexRun(ctx context.Context, b *DemoBackend, blobs *MemBlobStore, now time.Time) error {
	deadline := now.Add(14 * time.Minute)
	trapCard := complexTrapCard(now)
	multiQCard := complexMultiQCard(now)

	nodes := complexRunNodes(deadline, trapCard)

	b.runs[RunIDComplex] = &run.GetRunStateResp{
		RunID:         RunIDComplex,
		Namespace:     "prod-release",
		Status:        run.RunStatusWaitingHuman,
		CreatedAt:     now.Add(-55 * time.Minute),
		UpdatedAt:     now.Add(-2 * time.Minute),
		Nodes:         nodes,
		TrapDecisions: []node.DecisionCard{trapCard},
	}
	b.runOrder = append(b.runOrder, RunIDComplex)

	for _, n := range nodes {
		b.seedComplexNode(ctx, blobs, n, multiQCard, now)
	}
	return nil
}

func (b *DemoBackend) seedComplexNode(ctx context.Context, blobs *MemBlobStore, n run.NodeRunSummary, multiQCard node.DecisionCard, now time.Time) {
	ns := &node.GetNodeStateResp{
		RunID:           RunIDComplex,
		NodeAddr:        n.CanonicalAddress,
		CurrentEpoch:    n.CurrentEpoch,
		Status:          n.Status,
		LastError:       n.ErrorMessage,
		WorkerProcessID: "worker-gpu-h100-01",
		WorkerSession:   &node.SessionConfigSummary{Model: "claude-sonnet-4", Harness: "copilot", Sandbox: "podman"},
	}
	if n.Kind == "worker" || n.Kind == "dynamic_worker" || n.Kind == "serialized_worker" {
		ns.QCSession = &node.SessionConfigSummary{Model: "claude-opus-4", Profile: "strict-reviewer", ReasoningEffort: "high", ModelProvider: "model_provider.anthropic", Harness: "copilot", Sandbox: "podman", MaxQCRounds: 3}
		ns.WorkerConfig = makeRichWorkerConfig("claude-sonnet-4", "Execute "+n.CanonicalAddress+" and satisfy all QC gatekeepers.", "refs/heads/main", true)
	}
	if n.CanonicalAddress == "module.backend.worker.schema_migration" {
		ns.DecisionCards = []node.DecisionCard{multiQCard}
		ns.Conversation = []session.ConversationEntry{
			{ID: "mig-1", TimelineSeq: 1, Epoch: 2, Kind: session.ConversationKindAgentReply, Text: "Prepared v2 events table migration plan; need rollout confirmation before applying.", CreatedAt: now.Add(-12 * time.Minute)},
			makeDecisionRequestEntry("mig-2", 2, multiQCard),
		}
	}
	b.nodes[nodeKey(RunIDComplex, n.CanonicalAddress)] = ns
	if n.CurrentEpoch > 0 {
		_ = seedLogShard(ctx, blobs, RunIDComplex, n.CanonicalAddress, n.CurrentEpoch,
			makeRuntimeLogEvents(RunIDComplex, n.CanonicalAddress, n.CurrentEpoch, "worker-gpu-h100-01", now, 2, n.ErrorMessage))
	}
}

func complexTrapCard(now time.Time) node.DecisionCard {
	return node.DecisionCard{
		CardID:   "dec-trap-release-01",
		RunID:    RunIDComplex,
		NodeAddr: "merge.production_release",
		Epoch:    1,
		Kind:     node.DecisionKindTrapHuman,
		Status:   node.DecisionStatusPending,
		Category: session.DecisionCategoryReleaseGate,
		Tags:     []string{"release-gate", "canary-promotion"},
		TrapType: "human",
		TrapName: "promote_canary",
		Question: "Canary bake timer completed with 0.00% 5xx rate. Promote merge.production_release to 100% traffic?",
		Context:  "Triggered by after-chain trap \"human\" on merge.production_release after smoke tests passed.",
		TrapOptions: []node.TrapOption{
			{ID: "promote", Label: "Promote to 100%"},
			{ID: "rework", Label: "Send back for rework", RequireFeedback: true},
			{ID: "abort", Label: "Abort release"},
		},
		Options:   []string{"Promote to 100%", "Send back for rework", "Abort release"},
		CreatedAt: now.Add(-4 * time.Minute),
		UpdatedAt: now.Add(-4 * time.Minute),
	}
}

func complexMultiQCard(now time.Time) node.DecisionCard {
	return node.DecisionCard{
		CardID:      "dec-multiq-api-02",
		RunID:       RunIDComplex,
		NodeAddr:    "module.backend.worker.schema_migration",
		Epoch:       2,
		Kind:        node.DecisionKindRequestDecision,
		Status:      node.DecisionStatusPending,
		Category:    session.DecisionCategorySchemaAPI,
		Tags:        []string{"migration", "backwards-compat"},
		Question:    "Confirm dual-write rollout strategy for the v2 events table",
		Context:     "The schema migration touches an append-only table queried by both control-plane readers and MCP event streams.",
		Options:     []string{"Dual-write + online backfill", "Maintenance window cutover"},
		Recommended: "Dual-write + online backfill",
		Questions: []session.DecisionQuestion{
			{
				ID:       "rollout_mode",
				Question: "Which migration rollout strategy should we generate?",
				Options:  []string{"Dual-write + online backfill", "Maintenance window cutover"},
			},
			{
				ID:          "guards",
				Question:    "Which safety guards should be enabled?",
				Options:     []string{"Read-path parity verifier", "Automatic rollback trigger", "Dry-run row-count check"},
				MultiSelect: true,
			},
		},
		CreatedAt: now.Add(-11 * time.Minute),
		UpdatedAt: now.Add(-11 * time.Minute),
	}
}

func complexRunNodes(deadline time.Time, trapCard node.DecisionCard) []run.NodeRunSummary {
	nodes := complexBaseNodes()
	nodes = append(nodes, complexDynamicNodes()...)
	nodes = append(nodes, complexSerializedNode())
	nodes = append(nodes, complexMergeNode(deadline, trapCard))
	return nodes
}

func complexBaseNodes() []run.NodeRunSummary {
	return []run.NodeRunSummary{
		{
			Address:          "worker.bootstrap_spec",
			CanonicalAddress: "worker.bootstrap_spec",
			Kind:             "worker",
			Status:           node.StatusSucceeded,
			CurrentEpoch:     1,
			WorkBranch:       "sofa/work/bootstrap-spec",
			CommitSHA:        "1111222233334444",
		},
		{
			Address:          "module.backend.worker.api_service",
			CanonicalAddress: "module.backend.worker.api_service",
			Kind:             "worker",
			ModulePath:       "module.backend",
			Status:           node.StatusRunning,
			CurrentEpoch:     2,
			WorkBranch:       "sofa/work/backend-api",
			CommitSHA:        "2222333344445555",
			DependsOn:        []string{"worker.bootstrap_spec"},
		},
		{
			Address:          "module.backend.worker.schema_migration",
			CanonicalAddress: "module.backend.worker.schema_migration",
			Kind:             "worker",
			ModulePath:       "module.backend",
			Status:           node.StatusWaitingHuman,
			CurrentEpoch:     2,
			WorkBranch:       "sofa/work/schema-migration",
			DependsOn:        []string{"worker.bootstrap_spec"},
		},
		{
			Address:          "module.observability.worker.telemetry_pipeline_cardinality_guard_validator",
			CanonicalAddress: "module.observability.worker.telemetry_pipeline_cardinality_guard_validator",
			Kind:             "worker",
			ModulePath:       "module.observability",
			Status:           node.StatusFailed,
			CurrentEpoch:     3,
			ErrorMessage:     "QC gatekeeper failed after 3 attempts:\n  - cardinality budget exceeded on label `node_addr` (14,820 > 10,000)\n  - missing histogram bucket boundary for >5s tail latency",
			DependsOn:        []string{"worker.bootstrap_spec"},
		},
		{
			Address:          "worker.train_eval_benchmark",
			CanonicalAddress: "worker.train_eval_benchmark",
			Kind:             "worker",
			Status:           node.StatusQueuedSlot,
			CurrentEpoch:     1,
			DependsOn:        []string{"worker.bootstrap_spec"},
		},
		{
			Address:          "worker.legacy_compat_adapter",
			CanonicalAddress: "worker.legacy_compat_adapter",
			Kind:             "worker",
			Status:           node.StatusFallbackTriggered,
			CurrentEpoch:     2,
			ErrorMessage:     "Fallback triggered to worker.bootstrap_spec after contract mismatch",
			DependsOn:        []string{"module.backend.worker.api_service"},
		},
	}
}

func complexDynamicNodes() []run.NodeRunSummary {
	return []run.NodeRunSummary{
		{
			Address:          "dynamic_worker.frontend_widgets",
			CanonicalAddress: "dynamic_worker.frontend_widgets",
			Kind:             "dynamic_worker",
			Status:           node.StatusRunning,
			CurrentEpoch:     1,
			DynamicKeys:      []string{"dag_canvas", "log_table", "decision_cockpit", "hcl_editor"},
			DependsOn:        []string{"worker.bootstrap_spec"},
		},
		{
			Address:           `dynamic_worker.frontend_widgets["dag_canvas"]`,
			CanonicalAddress:  `dynamic_worker.frontend_widgets["dag_canvas"]`,
			Kind:              "worker",
			Status:            node.StatusSucceeded,
			CurrentEpoch:      1,
			ParentDynamicAddr: "dynamic_worker.frontend_widgets",
			DependsOn:         []string{"dynamic_worker.frontend_widgets"},
		},
		{
			Address:           `dynamic_worker.frontend_widgets["log_table"]`,
			CanonicalAddress:  `dynamic_worker.frontend_widgets["log_table"]`,
			Kind:              "worker",
			Status:            node.StatusRunning,
			CurrentEpoch:      1,
			ParentDynamicAddr: "dynamic_worker.frontend_widgets",
			DependsOn:         []string{"dynamic_worker.frontend_widgets"},
		},
		{
			Address:           `dynamic_worker.frontend_widgets["decision_cockpit"]`,
			CanonicalAddress:  `dynamic_worker.frontend_widgets["decision_cockpit"]`,
			Kind:              "worker",
			Status:            node.StatusPaused,
			CurrentEpoch:      1,
			ParentDynamicAddr: "dynamic_worker.frontend_widgets",
			DependsOn:         []string{"dynamic_worker.frontend_widgets"},
		},
		{
			Address:           `dynamic_worker.frontend_widgets["hcl_editor"]`,
			CanonicalAddress:  `dynamic_worker.frontend_widgets["hcl_editor"]`,
			Kind:              "worker",
			Status:            node.StatusPending,
			CurrentEpoch:      0,
			ParentDynamicAddr: "dynamic_worker.frontend_widgets",
			DependsOn:         []string{"dynamic_worker.frontend_widgets"},
		},
	}
}

func complexSerializedNode() run.NodeRunSummary {
	return run.NodeRunSummary{
		Address:          "serialized_worker.rolling_migrations",
		CanonicalAddress: "serialized_worker.rolling_migrations",
		Kind:             "serialized_worker",
		Status:           node.StatusRunning,
		CurrentEpoch:     1,
		DynamicKeys:      []string{"step_01_indexes", "step_02_backfill", "step_03_drop_old"},
		WorkBranches:     []string{"sofa/work/mig-01", "sofa/work/mig-02"},
		Slices: []run.SerializedSliceSummary{
			{Address: `serialized_worker.rolling_migrations["step_01_indexes"]`, Key: "step_01_indexes", Status: node.StatusSucceeded, WorkBranch: "sofa/work/mig-01", CommitSHA: "aa112233"},
			{Address: `serialized_worker.rolling_migrations["step_02_backfill"]`, Key: "step_02_backfill", Status: node.StatusRunning, WorkBranch: "sofa/work/mig-02", BasedSource: "sofa/work/mig-01", BaseSHA: "aa112233"},
			{Address: `serialized_worker.rolling_migrations["step_03_drop_old"]`, Key: "step_03_drop_old", Status: node.StatusPending},
		},
		DependsOn: []string{"module.backend.worker.schema_migration"},
	}
}

func complexMergeNode(deadline time.Time, trapCard node.DecisionCard) run.NodeRunSummary {
	return run.NodeRunSummary{
		Address:          "merge.production_release",
		CanonicalAddress: "merge.production_release",
		Kind:             "merge",
		Status:           node.StatusWaitingHuman,
		CurrentEpoch:     1,
		DependsOn: []string{
			"module.backend.worker.api_service",
			"serialized_worker.rolling_migrations",
			`dynamic_worker.frontend_widgets["dag_canvas"]`,
			`dynamic_worker.frontend_widgets["log_table"]`,
			"worker.bootstrap_spec", // intentional long cross-rank edge to test edge routing!
		},
		AfterSteps: []run.AfterStepRecord{
			{Index: 0, Address: "action.run_smoke_suite", Kind: "action", Status: node.StatusSucceeded},
			{Index: 1, Address: "trap.canary_bake_timer", Kind: "trap", TrapType: "timer", Status: node.StatusArmed, DeadlineAt: &deadline},
			{Index: 2, Address: "trap.promote_canary", Kind: "trap", TrapType: "human", TrapCardID: trapCard.CardID, Status: node.StatusWaitingHuman},
		},
	}
}

// --- Run 3: High-Density 36+ Node Scale & Compound Folding Run ---

func seedScaleRun(ctx context.Context, b *DemoBackend, blobs *MemBlobStore, now time.Time) error {
	nodes := scaleRunNodes()

	b.runs[RunIDScale] = &run.GetRunStateResp{
		RunID:     RunIDScale,
		Namespace: "scale-test",
		Status:    run.RunStatusRunning,
		CreatedAt: now.Add(-20 * time.Minute),
		UpdatedAt: now.Add(-30 * time.Second),
		Nodes:     nodes,
	}
	b.runOrder = append(b.runOrder, RunIDScale)

	for _, n := range nodes {
		b.seedScaleNode(ctx, blobs, n, now)
	}
	return nil
}

func scaleRunNodes() []run.NodeRunSummary {
	nodes := []run.NodeRunSummary{
		{
			Address:          "worker.plan_shards",
			CanonicalAddress: "worker.plan_shards",
			Kind:             "worker",
			Status:           node.StatusSucceeded,
			CurrentEpoch:     1,
		},
	}
	compileNodes, compileAddrs := scaleCompileNodes()
	nodes = append(nodes, compileNodes...)
	matrixNodes, matrixAddrs := scaleMatrixNodes()
	nodes = append(nodes, matrixNodes...)
	serviceNodes, serviceAddrs := scaleServiceNodes(compileAddrs, matrixAddrs)
	nodes = append(nodes, serviceNodes...)
	nodes = append(nodes, scaleTailNodes(serviceAddrs)...)
	return nodes
}

func scaleCompileNodes() ([]run.NodeRunSummary, []string) {
	shardKeys := make([]string, 0, 12)
	for i := 1; i <= 12; i++ {
		shardKeys = append(shardKeys, fmt.Sprintf("shard-%02d", i))
	}
	nodes := []run.NodeRunSummary{
		{
			Address:          "dynamic_worker.compile_shards",
			CanonicalAddress: "dynamic_worker.compile_shards",
			Kind:             "dynamic_worker",
			Status:           node.StatusRunning,
			CurrentEpoch:     1,
			DynamicKeys:      shardKeys,
			DependsOn:        []string{"worker.plan_shards"},
		},
	}
	shardAddrs := make([]string, 0, 12)
	for i, key := range shardKeys {
		addr := fmt.Sprintf(`dynamic_worker.compile_shards[%q]`, key)
		shardAddrs = append(shardAddrs, addr)
		st := node.StatusSucceeded
		errMsg := ""
		switch i {
		case 8:
			st = node.StatusRunning
		case 9:
			st = node.StatusFailed
			errMsg = "linker error: undefined symbol in shard-10"
		case 10:
			st = node.StatusWaitingHuman
		case 11:
			st = node.StatusQueuedSlot
		}
		nodes = append(nodes, run.NodeRunSummary{
			Address:           addr,
			CanonicalAddress:  addr,
			Kind:              "worker",
			Status:            st,
			CurrentEpoch:      1,
			ErrorMessage:      errMsg,
			ParentDynamicAddr: "dynamic_worker.compile_shards",
			DependsOn:         []string{"dynamic_worker.compile_shards"},
		})
	}
	return nodes, shardAddrs
}

func scaleMatrixNodes() ([]run.NodeRunSummary, []string) {
	matrixKeys := make([]string, 0, 10)
	for i := 1; i <= 10; i++ {
		matrixKeys = append(matrixKeys, fmt.Sprintf("matrix-%02d", i))
	}
	nodes := []run.NodeRunSummary{
		{
			Address:          "dynamic_worker.integration_matrix",
			CanonicalAddress: "dynamic_worker.integration_matrix",
			Kind:             "dynamic_worker",
			Status:           node.StatusSucceeded,
			CurrentEpoch:     1,
			DynamicKeys:      matrixKeys,
			DependsOn:        []string{"worker.plan_shards"},
		},
	}
	matrixAddrs := make([]string, 0, 10)
	for _, key := range matrixKeys {
		addr := fmt.Sprintf(`dynamic_worker.integration_matrix[%q]`, key)
		matrixAddrs = append(matrixAddrs, addr)
		nodes = append(nodes, run.NodeRunSummary{
			Address:           addr,
			CanonicalAddress:  addr,
			Kind:              "worker",
			Status:            node.StatusSucceeded,
			CurrentEpoch:      1,
			ParentDynamicAddr: "dynamic_worker.integration_matrix",
			DependsOn:         []string{"dynamic_worker.integration_matrix"},
		})
	}
	return nodes, matrixAddrs
}

func scaleServiceNodes(shardAddrs, matrixAddrs []string) ([]run.NodeRunSummary, []string) {
	serviceNames := []string{"auth", "billing", "catalog", "dispatch", "events", "gateway", "indexer", "search"}
	nodes := make([]run.NodeRunSummary, 0, len(serviceNames))
	serviceAddrs := make([]string, 0, len(serviceNames))
	for i, svc := range serviceNames {
		addr := "module.services.worker." + svc
		serviceAddrs = append(serviceAddrs, addr)
		st := node.StatusSucceeded
		if i >= 5 {
			st = node.StatusPending
		} else if i == 4 {
			st = node.StatusRunning
		}
		deps := []string{shardAddrs[i%len(shardAddrs)], matrixAddrs[i%len(matrixAddrs)]}
		nodes = append(nodes, run.NodeRunSummary{
			Address:          addr,
			CanonicalAddress: addr,
			Kind:             "worker",
			ModulePath:       "module.services",
			Status:           st,
			CurrentEpoch:     1,
			DependsOn:        deps,
		})
	}
	return nodes, serviceAddrs
}

func scaleTailNodes(serviceAddrs []string) []run.NodeRunSummary {
	return []run.NodeRunSummary{
		{
			Address:          "merge.core_services",
			CanonicalAddress: "merge.core_services",
			Kind:             "merge",
			Status:           node.StatusRunning,
			CurrentEpoch:     1,
			DependsOn:        serviceAddrs[:4],
		},
		{
			Address:          "merge.edge_services",
			CanonicalAddress: "merge.edge_services",
			Kind:             "merge",
			Status:           node.StatusPending,
			CurrentEpoch:     0,
			DependsOn:        serviceAddrs[4:],
		},
		{
			Address:          "worker.host_native_benchmark",
			CanonicalAddress: "worker.host_native_benchmark",
			Kind:             "worker",
			Status:           node.StatusQueuedSlot,
			CurrentEpoch:     1,
			DependsOn:        []string{"merge.core_services"},
		},
		{
			Address:          "worker.release_bundle",
			CanonicalAddress: "worker.release_bundle",
			Kind:             "worker",
			Status:           node.StatusPending,
			CurrentEpoch:     0,
			DependsOn:        []string{"merge.core_services", "merge.edge_services", "worker.host_native_benchmark"},
		},
	}
}

func (b *DemoBackend) seedScaleNode(ctx context.Context, blobs *MemBlobStore, n run.NodeRunSummary, now time.Time) {
	ns := &node.GetNodeStateResp{
		RunID:           RunIDScale,
		NodeAddr:        n.CanonicalAddress,
		CurrentEpoch:    n.CurrentEpoch,
		Status:          n.Status,
		LastError:       n.ErrorMessage,
		WorkerProcessID: "worker-cpu-build-02",
		WorkerSession:   &node.SessionConfigSummary{Model: "claude-sonnet-4", Harness: "copilot", Sandbox: "podman"},
	}
	if n.Kind == "worker" || n.Kind == "dynamic_worker" {
		ns.QCSession = &node.SessionConfigSummary{Model: "claude-opus-4", Profile: "strict-reviewer", Harness: "copilot", Sandbox: "podman", MaxQCRounds: 2}
		ns.WorkerConfig = makeRichWorkerConfig("claude-sonnet-4", "Compile and validate "+n.CanonicalAddress+".", "refs/heads/main", true)
	}
	if n.Status == node.StatusWaitingHuman {
		shardCard := scaleShardCard(n.CanonicalAddress, now)
		ns.DecisionCards = []node.DecisionCard{shardCard}
		ns.Conversation = []session.ConversationEntry{
			makeDecisionRequestEntry("scale-s11-req", 1, shardCard),
		}
	}
	b.nodes[nodeKey(RunIDScale, n.CanonicalAddress)] = ns
	if n.CurrentEpoch > 0 {
		qcRounds := 1
		if n.Status == node.StatusRunning || n.Status == node.StatusFailed {
			qcRounds = 2
		}
		_ = seedLogShard(ctx, blobs, RunIDScale, n.CanonicalAddress, n.CurrentEpoch,
			makeRuntimeLogEvents(RunIDScale, n.CanonicalAddress, n.CurrentEpoch, "worker-cpu-build-02", now, qcRounds, n.ErrorMessage))
	}
}

func scaleShardCard(nodeAddr string, now time.Time) node.DecisionCard {
	return node.DecisionCard{
		CardID:      "dec-scale-shard-11",
		RunID:       RunIDScale,
		NodeAddr:    nodeAddr,
		Epoch:       1,
		Kind:        node.DecisionKindRequestDecision,
		Status:      node.DecisionStatusPending,
		Category:    session.DecisionCategoryEnvCompat,
		Tags:        []string{"scale-shard", "abi-compat"},
		Question:    "shard-11 detected a CGO dependency on libsqlite3. Switch to pure-Go modernc.org/sqlite or keep CGO disabled?",
		Context:     "All other 11 shards build with CGO_ENABLED=0 for cross-arch container parity.",
		Options:     []string{"Use pure-Go driver (Recommended)", "Enable CGO for shard-11 only"},
		Recommended: "Use pure-Go driver (Recommended)",
		CreatedAt:   now.Add(-5 * time.Minute),
		UpdatedAt:   now.Add(-5 * time.Minute),
	}
}

// --- Run 4: Diverged Hotfix Run (reused_from + overridden badges) ---

func seedDivergedRun(ctx context.Context, b *DemoBackend, blobs *MemBlobStore, planKey, planSHA string, now time.Time) error {
	overrideHCL := `worker "implement_dag_renderer" {
  model = "claude-opus-4"
  prompt = "Hotfix: tighten RANK_GAP_X and add fit-to-selection shortcut."
}`
	nodes := divergedRunNodes()

	b.runs[RunIDDiverged] = divergedRunState(planKey, planSHA, now, nodes, overrideHCL)
	b.runOrder = append(b.runOrder, RunIDDiverged)

	b.seedDivergedNodes()
	_ = seedLogShard(ctx, blobs, RunIDDiverged, "worker.verify_override_patch", 1,
		makeRuntimeLogEvents(RunIDDiverged, "worker.verify_override_patch", 1, "worker-arm64-mac-03", now, 1, ""))
	return nil
}

func divergedRunNodes() []run.NodeRunSummary {
	return []run.NodeRunSummary{
		{
			Address:          "worker.plan_architecture",
			CanonicalAddress: "worker.plan_architecture",
			Kind:             "worker",
			Status:           node.StatusSucceeded,
			CurrentEpoch:     1,
			WorkBranch:       "sofa/work/plan-architecture",
			CommitSHA:        "7a9f2c1b88d04e11aa22bb33cc44dd55ee66ff77",
		},
		{
			Address:          InteractiveRunningNode,
			CanonicalAddress: InteractiveRunningNode,
			Kind:             "worker",
			Status:           node.StatusSucceeded,
			CurrentEpoch:     1,
			WorkBranch:       "sofa/diverge/implement-dag-renderer",
			CommitSHA:        "f00d1234567890abcdef",
			DependsOn:        []string{"worker.plan_architecture"},
		},
		{
			Address:          "worker.verify_override_patch",
			CanonicalAddress: "worker.verify_override_patch",
			Kind:             "worker",
			Status:           node.StatusRunning,
			CurrentEpoch:     1,
			DependsOn:        []string{InteractiveRunningNode},
		},
		{
			Address:          "merge.hotfix_merge",
			CanonicalAddress: "merge.hotfix_merge",
			Kind:             "merge",
			Status:           node.StatusPending,
			CurrentEpoch:     0,
			DependsOn:        []string{"worker.verify_override_patch"},
		},
	}
}

func divergedRunState(planKey, planSHA string, now time.Time, nodes []run.NodeRunSummary, overrideHCL string) *run.GetRunStateResp {
	return &run.GetRunStateResp{
		RunID:       RunIDDiverged,
		Namespace:   "ui-demo",
		Status:      run.RunStatusRunning,
		PlanBlobKey: planKey,
		PlanSHA256:  planSHA,
		CreatedAt:   now.Add(-12 * time.Minute),
		UpdatedAt:   now.Add(-15 * time.Second),
		Nodes:       nodes,
		Lineage: &run.DivergeLineage{
			ParentRunID:      RunIDInteractive,
			DivergedFromNode: InteractiveRunningNode,
			BaseMode:         "work_head",
		},
		NodeOverrides: map[string]run.PersistedNodeOverride{
			InteractiveRunningNode: {
				OverlayHCL: overrideHCL,
				Mode:       diverge.OverrideModeMerge,
				MergedHCL:  overrideHCL,
			},
		},
	}
}

func (b *DemoBackend) seedDivergedNodes() {
	b.nodes[nodeKey(RunIDDiverged, "worker.plan_architecture")] = &node.GetNodeStateResp{
		RunID:        RunIDDiverged,
		NodeAddr:     "worker.plan_architecture",
		CurrentEpoch: 1,
		Status:       node.StatusSucceeded,
		ReusedFrom:   &node.ReusedNodeOrigin{SourceRunID: RunIDInteractive, SourceEpoch: 1},
	}
	b.nodes[nodeKey(RunIDDiverged, InteractiveRunningNode)] = &node.GetNodeStateResp{
		RunID:           RunIDDiverged,
		NodeAddr:        InteractiveRunningNode,
		CurrentEpoch:    1,
		Status:          node.StatusSucceeded,
		WorkerProcessID: "worker-arm64-mac-03",
		WorkerSession:   &node.SessionConfigSummary{Model: "claude-opus-4", Harness: "copilot", Sandbox: "podman"},
		QCSession:       &node.SessionConfigSummary{Model: "claude-opus-4", Profile: "strict-reviewer", Harness: "copilot", Sandbox: "podman", MaxQCRounds: 3},
		WorkerConfig:    makeRichWorkerConfig("claude-opus-4", "Hotfix: tighten RANK_GAP_X and add fit-to-selection shortcut.", "sofa/work/implement-dag-renderer", true),
	}
	b.nodes[nodeKey(RunIDDiverged, "worker.verify_override_patch")] = &node.GetNodeStateResp{
		RunID:           RunIDDiverged,
		NodeAddr:        "worker.verify_override_patch",
		CurrentEpoch:    1,
		Status:          node.StatusRunning,
		WorkerProcessID: "worker-arm64-mac-03",
		WorkerSession:   &node.SessionConfigSummary{Model: "claude-sonnet-4", Harness: "copilot", Sandbox: "podman"},
		QCSession:       &node.SessionConfigSummary{Model: "claude-opus-4", Profile: "strict-reviewer", Harness: "copilot", Sandbox: "podman", MaxQCRounds: 2},
		WorkerConfig:    makeRichWorkerConfig("claude-sonnet-4", "Verify diverged HCL override patch against parent run.", "sofa/diverge/implement-dag-renderer", true),
	}
	b.nodes[nodeKey(RunIDDiverged, "merge.hotfix_merge")] = &node.GetNodeStateResp{
		RunID:        RunIDDiverged,
		NodeAddr:     "merge.hotfix_merge",
		CurrentEpoch: 0,
		Status:       node.StatusPending,
	}
}

func makeRuntimeLogEvents(runID, nodeAddr string, epoch uint64, processID string, now time.Time, qcRounds int, errMsg string) []daemon.LogEvent {
	events := []daemon.LogEvent{
		{
			Timestamp:   now.Add(-8 * time.Minute),
			RunID:       runID,
			NodeAddr:    nodeAddr,
			Epoch:       epoch,
			ProcessID:   processID,
			Kind:        "system",
			Text:        fmt.Sprintf("Dispatched %s (epoch %d)", nodeAddr, epoch),
			SessionRole: "worker",
			Round:       1,
			SessionID:   fmt.Sprintf("sess-w-%s-e%d", sanitizeSlug(nodeAddr), epoch),
			Model:       "claude-sonnet-4",
		},
		{
			Timestamp:   now.Add(-6 * time.Minute),
			RunID:       runID,
			NodeAddr:    nodeAddr,
			Epoch:       epoch,
			ProcessID:   processID,
			Kind:        "assistant_usage",
			Usage:       &harnessruntime.TokenUsage{InputTokens: 24500, OutputTokens: 3200, ReasoningTokens: 1400, CacheReadTokens: 16200},
			SessionRole: "worker",
			Round:       1,
			SessionID:   fmt.Sprintf("sess-w-%s-e%d", sanitizeSlug(nodeAddr), epoch),
			Model:       "claude-sonnet-4",
		},
		{
			Timestamp:   now.Add(-5 * time.Minute),
			RunID:       runID,
			NodeAddr:    nodeAddr,
			Epoch:       epoch,
			ProcessID:   processID,
			Kind:        "tool_result",
			ToolName:    "go_vet_and_unit",
			Text:        "Gatekeeper passed (0 warnings)",
			SessionRole: "gatekeeper",
			Round:       1,
		},
	}
	for r := 1; r <= qcRounds; r++ {
		events = append(events,
			daemon.LogEvent{
				Timestamp:   now.Add(-time.Duration(4-r) * time.Minute),
				RunID:       runID,
				NodeAddr:    nodeAddr,
				Epoch:       epoch,
				ProcessID:   processID,
				Kind:        "assistant_delta",
				Text:        fmt.Sprintf("QC round %d verification for %s", r, nodeAddr),
				Error:       errMsg,
				SessionRole: "qc",
				Round:       r,
				SessionID:   fmt.Sprintf("sess-qc-%s-r%d", sanitizeSlug(nodeAddr), r),
				Model:       "claude-opus-4",
			},
			daemon.LogEvent{
				Timestamp:   now.Add(-time.Duration(4-r)*time.Minute + 15*time.Second),
				RunID:       runID,
				NodeAddr:    nodeAddr,
				Epoch:       epoch,
				ProcessID:   processID,
				Kind:        "assistant_usage",
				Usage:       &harnessruntime.TokenUsage{InputTokens: int64(11200 * r), OutputTokens: int64(1450 * r), ReasoningTokens: int64(780 * r), CacheReadTokens: int64(7100 * r)},
				SessionRole: "qc",
				Round:       r,
				SessionID:   fmt.Sprintf("sess-qc-%s-r%d", sanitizeSlug(nodeAddr), r),
				Model:       "claude-opus-4",
			},
		)
	}
	return events
}

func sanitizeSlug(s string) string {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < 16; i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
