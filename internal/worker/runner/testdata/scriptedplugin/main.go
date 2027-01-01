package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	sdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

type scriptedServer struct {
	harnessv2.UnimplementedAgentHarnessServer

	mu       sync.Mutex
	sessions map[string]*harnessv2.OpenSessionRequest
}

func newScriptedServer() *scriptedServer {
	return &scriptedServer{
		sessions: make(map[string]*harnessv2.OpenSessionRequest),
	}
}

func (s *scriptedServer) GetCapabilities(_ context.Context, _ *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	return &harnessv2.GetCapabilitiesResponse{
		HarnessName:            "scripted",
		HarnessVersion:         "0.1.0",
		ProtocolVersion:        2,
		SupportedProviderTypes: []string{"openai", "azure", "anthropic"},
		SupportsSessionResume:  true,
		SupportsMcpServers:     true,
		SupportsMcpResources:   true,
		BuiltinTools: []*harnessv2.BuiltinToolSpec{
			{Name: "bash", Category: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC},
			{Name: "edit", Category: harnessv2.ToolCategory_TOOL_CATEGORY_WRITE},
			{Name: "read", Category: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		},
	}, nil
}

func (s *scriptedServer) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	sessionID := req.SessionId
	if sessionID == "" {
		sessionID = "sess-scripted-" + req.Model
	}
	if req.SessionStoreDirectory != "" {
		if err := os.MkdirAll(req.SessionStoreDirectory, 0o755); err != nil {
			return nil, err
		}
		_ = os.WriteFile(filepath.Join(req.SessionStoreDirectory, sessionID+".marker"), []byte("ok\n"), 0o644)
	}
	s.mu.Lock()
	s.sessions[sessionID] = req
	s.mu.Unlock()
	return &harnessv2.OpenSessionResponse{
		SessionId: sessionID,
		Resumed:   req.ResumeSessionId != "",
	}, nil
}

func (s *scriptedServer) RunTurn(stream harnessv2.AgentHarness_RunTurnServer) error {
	firstFrame, err := stream.Recv()
	if err != nil {
		return err
	}
	startReq := firstFrame.GetStartTurn()
	if startReq == nil {
		return fmt.Errorf("expected StartTurnRequest")
	}

	s.mu.Lock()
	sessReq := s.sessions[startReq.SessionId]
	s.mu.Unlock()
	if sessReq == nil {
		return fmt.Errorf("unknown session %q", startReq.SessionId)
	}

	paths := resolveScriptedPaths(sessReq)
	probe, probeErr := readNestedProbe(sessReq)
	if probeErr != nil {
		return probeErr
	}
	if sessReq.Model == "qc-model" {
		return s.runQC(stream, startReq, sessReq, paths, probe)
	}
	if sessReq.Model == "work-skills-model" {
		if err := verifyContainerSkills(sessReq); err != nil {
			return err
		}
	}
	return s.runWork(stream, startReq, sessReq, paths, probe)
}

// scriptedPaths holds the workspace and state roots the scripted turns write to. Container mode
// keeps the frozen /workspace and /.sofa locations; host mode (SOFA_SCRIPTED_HOST_MODE=1) resolves
// them from the session working directory so the same plugin runs natively on any OS.
type scriptedPaths struct {
	workspace string
	sofa      string
	host      bool
}

func resolveScriptedPaths(req *harnessv2.OpenSessionRequest) scriptedPaths {
	if os.Getenv("SOFA_SCRIPTED_HOST_MODE") != "1" {
		return scriptedPaths{workspace: "/workspace", sofa: "/.sofa"}
	}
	ws := strings.TrimSpace(req.GetWorkingDirectory())
	if ws == "" {
		ws = "."
	}
	return scriptedPaths{workspace: ws, sofa: filepath.Join(ws, ".sofa"), host: true}
}

func verifyContainerSkills(req *harnessv2.OpenSessionRequest) error {
	disabled := make(map[string]struct{}, len(req.DisabledSkills))
	for _, d := range req.DisabledSkills {
		disabled[d] = struct{}{}
	}
	for _, s := range req.Skills {
		if _, bad := disabled[s]; bad {
			return fmt.Errorf("disabled skill %q leaked into OpenSessionRequest.Skills", s)
		}
	}
	for _, dir := range req.SkillDirectories {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("read container skill dir %q: %w", dir, err)
		}
		for _, ent := range entries {
			if _, bad := disabled[ent.Name()]; bad {
				return fmt.Errorf("disabled skill directory %q still present under %q", ent.Name(), dir)
			}
			skillMD := filepath.Join(dir, ent.Name(), "SKILL.md")
			if _, err := os.ReadFile(skillMD); err != nil {
				return fmt.Errorf("read SKILL.md at %q: %w", skillMD, err)
			}
			helperSh := filepath.Join(dir, ent.Name(), "scripts", "helper.sh")
			if info, statErr := os.Stat(helperSh); statErr == nil {
				if info.Mode().Perm()&0o111 == 0 {
					return fmt.Errorf("expected helper script %q to have +x mode, got %o", helperSh, info.Mode().Perm())
				}
				if out, execErr := exec.Command(helperSh).CombinedOutput(); execErr != nil {
					return fmt.Errorf("execute %q: %v (%s)", helperSh, execErr, string(out))
				}
			}
		}
	}
	return nil
}

// runCacheProbe exercises the slice-057 cache-persistence invariant from inside the container: the
// first Work round of an epoch warms SOFA_SCRIPTED_CACHE_PROBE, and any later round proves the
// directory survived by recording a hit. A per-session container would reset it, because the probe
// lives outside the mounted workspace, in the container's own /tmp.
func runCacheProbe(req *harnessv2.OpenSessionRequest, paths scriptedPaths) error {
	if paths.host {
		return nil
	}
	probeDir := strings.TrimSpace(req.GetHarnessEnv()["SOFA_SCRIPTED_CACHE_PROBE"])
	if probeDir == "" {
		return nil
	}
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		return fmt.Errorf("create cache probe dir %q: %w", probeDir, err)
	}
	warmPath := filepath.Join(probeDir, "warm")
	if _, err := os.Stat(warmPath); err != nil {
		if writeErr := os.WriteFile(warmPath, []byte("warm\n"), 0o644); writeErr != nil {
			return fmt.Errorf("warm cache probe %q: %w", warmPath, writeErr)
		}
		return nil
	}
	if err := os.WriteFile(filepath.Join(probeDir, "cache-hit"), []byte("hit\n"), 0o644); err != nil {
		return fmt.Errorf("record cache hit in %q: %w", probeDir, err)
	}
	return nil
}

func invokeHostTool(stream harnessv2.AgentHarness_RunTurnServer, callID, toolName string, payload any) (*harnessv2.InvokeHostToolResponse, error) {
	argsBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if err := stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_InvokeHostTool{
			InvokeHostTool: &harnessv2.InvokeHostToolRequest{
				ToolCallId:    callID,
				ToolName:      toolName,
				ArgumentsJson: argsBytes,
			},
		},
	}); err != nil {
		return nil, err
	}
	respFrame, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	resp := respFrame.GetInvokeHostToolResponse()
	if resp == nil {
		return nil, fmt.Errorf("expected InvokeHostToolResponse for %s", toolName)
	}
	return resp, nil
}

// nestedProbe is the container_nesting end-to-end probe. Configuration travels in
// OpenSessionRequest.harness_env, never in the process environment: the harness container's
// environment is fixed at launch, so per-session probe settings must ride the gRPC request.
// SOFA_SCRIPTED_NESTED_COMMAND is either a JSON string array (all phases) or a JSON object mapping
// phase name ("work"|"qc") to a string array. SOFA_SCRIPTED_NESTED_OUTPUT is a workspace-relative
// path that captures the combined Work-phase output; it is only written for the Work phase because
// QC and gatekeeper rounds must never modify the tree they audit.
type nestedProbe struct {
	commands map[string][]string
	output   string
}

func readNestedProbe(req *harnessv2.OpenSessionRequest) (nestedProbe, error) {
	env := req.GetHarnessEnv()
	probe := nestedProbe{commands: map[string][]string{}, output: strings.TrimSpace(env["SOFA_SCRIPTED_NESTED_OUTPUT"])}
	raw := strings.TrimSpace(env["SOFA_SCRIPTED_NESTED_COMMAND"])
	if raw == "" {
		return probe, nil
	}
	if strings.HasPrefix(raw, "{") {
		var byPhase map[string][]string
		if err := json.Unmarshal([]byte(raw), &byPhase); err != nil {
			return probe, fmt.Errorf("parse SOFA_SCRIPTED_NESTED_COMMAND: %w", err)
		}
		for phase, argv := range byPhase {
			if len(argv) == 0 {
				return probe, fmt.Errorf("SOFA_SCRIPTED_NESTED_COMMAND phase %q must not be empty", phase)
			}
			probe.commands[phase] = argv
		}
		return probe, nil
	}
	var argv []string
	if err := json.Unmarshal([]byte(raw), &argv); err != nil {
		return probe, fmt.Errorf("parse SOFA_SCRIPTED_NESTED_COMMAND: %w", err)
	}
	if len(argv) == 0 {
		return probe, fmt.Errorf("SOFA_SCRIPTED_NESTED_COMMAND must not be empty")
	}
	probe.commands["work"] = argv
	probe.commands["qc"] = argv
	return probe, nil
}

// run executes the probe configured for phase against the nested engine reachable through the
// sidecar socket that CONTAINER_HOST/DOCKER_HOST point at. A non-zero exit fails the turn.
func (p nestedProbe) run(phase string, paths scriptedPaths) error {
	argv := p.commands[phase]
	if len(argv) == 0 {
		return nil
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = paths.workspace
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	if p.output != "" && phase == "work" {
		if writeErr := os.WriteFile(filepath.Join(paths.workspace, p.output), out, 0o644); writeErr != nil {
			return fmt.Errorf("write nested probe output %q: %w", p.output, writeErr)
		}
	}
	if err != nil {
		return fmt.Errorf("%s nested probe %v failed: %w (%s)", phase, argv, err, string(out))
	}
	return nil
}

const issue167UpdatedContent = "updated by worker\n"

func scriptedEnv(req *harnessv2.OpenSessionRequest, key string) string {
	if value := strings.TrimSpace(req.GetHarnessEnv()[key]); value != "" {
		return value
	}
	return strings.TrimSpace(os.Getenv(key))
}

func (s *scriptedServer) runWritablePathsWork(stream harnessv2.AgentHarness_RunTurnServer, startReq *harnessv2.StartTurnRequest, sessReq *harnessv2.OpenSessionRequest, paths scriptedPaths, mode string) error {
	marker := scriptedEnv(sessReq, "SOFA_SCRIPTED_RESUME_MARKER")
	resumed := mode == "write-granted" || (marker != "" && strings.Contains(startReq.GetPrompt(), marker))
	writePath := scriptedEnv(sessReq, "SOFA_SCRIPTED_WRITE_PATH")
	if writePath == "" {
		writePath = "docs/guide.md"
	}
	if resumed {
		return s.runGrantedWriteWork(stream, startReq, sessReq, paths, writePath)
	}
	return s.runRequestDecisionWork(stream, startReq, sessReq, paths, writePath)
}

// runRequestDecisionWork proves the read-only mount really rejects the write before asking the
// operator for temporary scope via sofa_request_decision.
func (s *scriptedServer) runRequestDecisionWork(stream harnessv2.AgentHarness_RunTurnServer, startReq *harnessv2.StartTurnRequest, sessReq *harnessv2.OpenSessionRequest, paths scriptedPaths, writePath string) error {
	target := filepath.Join(paths.workspace, filepath.FromSlash(writePath))
	if err := os.WriteFile(target, []byte(issue167UpdatedContent), 0o644); err == nil {
		return fmt.Errorf("read-only attempt to write %s unexpectedly succeeded", writePath)
	}
	requested := []string{"docs/**", "private/**"}
	if raw := scriptedEnv(sessReq, "SOFA_SCRIPTED_REQUESTED_PATHS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &requested); err != nil {
			return fmt.Errorf("parse SOFA_SCRIPTED_REQUESTED_PATHS: %w", err)
		}
	}
	if _, err := invokeHostTool(stream, "call-request-decision", "sofa_request_decision", map[string]any{
		"question":                 "Allow temporary writes under docs?",
		"context":                  "The docs guide must be updated before QC can inspect it.",
		"category":                 "architecture",
		"requested_writable_paths": requested,
	}); err != nil {
		return err
	}
	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{
				TurnId:             startReq.TurnId,
				AssistantMessageId: "msg-work-decision",
				FinalContent:       "waiting on the operator scope decision",
			},
		},
	})
}

// runGrantedWriteWork writes the granted path, proves the unapproved path stays read-only, then
// checkpoints and completes.
func (s *scriptedServer) runGrantedWriteWork(stream harnessv2.AgentHarness_RunTurnServer, startReq *harnessv2.StartTurnRequest, sessReq *harnessv2.OpenSessionRequest, paths scriptedPaths, writePath string) error {
	target := filepath.Join(paths.workspace, filepath.FromSlash(writePath))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("mkdir for %s: %w", writePath, err)
	}
	if err := os.WriteFile(target, []byte(issue167UpdatedContent), 0o644); err != nil {
		return fmt.Errorf("write granted path %s: %w", writePath, err)
	}
	unwritable := scriptedEnv(sessReq, "SOFA_SCRIPTED_UNWRITABLE_PATH")
	if unwritable == "" {
		unwritable = "private/secret.txt"
	}
	if err := os.WriteFile(filepath.Join(paths.workspace, filepath.FromSlash(unwritable)), []byte("must not be written\n"), 0o644); err == nil {
		return fmt.Errorf("write to unapproved path %s unexpectedly succeeded", unwritable)
	}
	ckpt, err := invokeHostTool(stream, "call-ckpt-granted", "sofa_checkpoint", map[string]any{
		"completed":  []string{"Updated the granted writable path"},
		"next_steps": []string{"complete work"},
	})
	if err != nil {
		return err
	}
	if ckpt.GetHandlerError() != "" || strings.Contains(ckpt.GetTextResultForLlm(), `"accepted":false`) {
		return fmt.Errorf("checkpoint rejected: handler_error=%q text=%s", ckpt.GetHandlerError(), ckpt.GetTextResultForLlm())
	}
	if _, err := invokeHostTool(stream, "call-complete-granted", "sofa_complete_work", map[string]any{
		"summary": "updated " + writePath,
	}); err != nil {
		return err
	}
	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{
				TurnId:             startReq.TurnId,
				AssistantMessageId: "msg-work-granted",
				FinalContent:       "work completed",
			},
		},
	})
}

func (s *scriptedServer) runWritablePathsQC(stream harnessv2.AgentHarness_RunTurnServer, startReq *harnessv2.StartTurnRequest, sessReq *harnessv2.OpenSessionRequest, paths scriptedPaths) error {
	granted := scriptedEnv(sessReq, "SOFA_SCRIPTED_QC_GRANTED_PATH")
	if granted == "" {
		granted = "docs/guide.md"
	}
	unapproved := scriptedEnv(sessReq, "SOFA_SCRIPTED_QC_UNAPPROVED_PATH")
	if unapproved == "" {
		unapproved = "private/secret.txt"
	}
	content, err := os.ReadFile(filepath.Join(paths.workspace, filepath.FromSlash(granted)))
	if err != nil || strings.TrimSpace(string(content)) != strings.TrimSpace(issue167UpdatedContent) {
		return fmt.Errorf("expected granted path %s to hold updated content: err=%v content=%q", granted, err, string(content))
	}
	inScope := map[string]any{
		"criterion": "quality", "code": "docs_stale_sentence", "severity": "nit",
		"message": "The docs guide still contains a stale sentence", "path": "/workspace/" + granted + ":1",
		"realistic_trigger": "A reader follows the guide to the removed endpoint.",
		"repro_snippet":     "Open " + granted + " and read line 1.",
		"repair_hint":       "Remove the stale sentence.",
	}
	accepted, err := invokeHostTool(stream, "call-qc-in-scope", "sofa_qc_open_issues", map[string]any{"issues": []map[string]any{inScope}})
	if err != nil {
		return err
	}
	if accepted.GetHandlerError() != "" || !strings.Contains(accepted.GetTextResultForLlm(), `"accepted":true`) {
		return fmt.Errorf("QC rejected an in-scope issue: %s", accepted.GetTextResultForLlm())
	}
	outOfScope := map[string]any{
		"criterion": "quality", "code": "private_sentence", "severity": "blocker",
		"message": "The private file still contains a stale sentence", "path": "/workspace/" + unapproved + ":1",
		"realistic_trigger": "A reader follows the guide to the removed endpoint.",
		"repro_snippet":     "Open " + unapproved + " and read line 1.",
		"repair_hint":       "Remove the stale sentence.",
	}
	denied, err := invokeHostTool(stream, "call-qc-out-of-scope", "sofa_qc_open_issues", map[string]any{"issues": []map[string]any{outOfScope}})
	if err != nil {
		return err
	}
	if denied.GetHandlerError() != "" || !strings.Contains(denied.GetTextResultForLlm(), `"accepted":false`) || !strings.Contains(denied.GetTextResultForLlm(), "writable_paths") {
		return fmt.Errorf("QC must reject an out-of-scope issue: %s", denied.GetTextResultForLlm())
	}
	verdict, err := invokeHostTool(stream, "call-qc-verdict-pass", "sofa_qc_submit_verdict", map[string]any{
		"decision": "pass",
		"summary":  "granted writable scope verified",
	})
	if err != nil {
		return err
	}
	if verdict.GetHandlerError() != "" || !strings.Contains(verdict.GetTextResultForLlm(), `"accepted":true`) {
		return fmt.Errorf("QC verdict was rejected: %s", verdict.GetTextResultForLlm())
	}
	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{
				TurnId:             startReq.TurnId,
				AssistantMessageId: "msg-qc-granted",
				FinalContent:       "qc completed",
			},
		},
	})
}

func (s *scriptedServer) runWork(stream harnessv2.AgentHarness_RunTurnServer, startReq *harnessv2.StartTurnRequest, sessReq *harnessv2.OpenSessionRequest, paths scriptedPaths, probe nestedProbe) error {
	if err := probe.run("work", paths); err != nil {
		return err
	}
	if err := runCacheProbe(sessReq, paths); err != nil {
		return err
	}
	if mode := scriptedEnv(sessReq, "SOFA_SCRIPTED_WORK_MODE"); mode != "" {
		return s.runWritablePathsWork(stream, startReq, sessReq, paths, mode)
	}
	// SOFA_SCRIPTED_PAUSE_FOR_HUMAN makes the Work turn hand control back to a human, which lets the
	// integration suite prove that a paused node still tears its shared epoch container down.
	if reason := strings.TrimSpace(os.Getenv("SOFA_SCRIPTED_PAUSE_FOR_HUMAN")); reason != "" {
		if _, err := invokeHostTool(stream, "call-pause-1", "sofa_pause_for_human", map[string]any{
			"reason": reason,
		}); err != nil {
			return err
		}
		return stream.Send(&harnessv2.PluginTurnFrame{
			Payload: &harnessv2.PluginTurnFrame_TurnResult{
				TurnResult: &harnessv2.TurnResult{
					TurnId:             startReq.TurnId,
					AssistantMessageId: "msg-work-paused",
					FinalContent:       "paused for a human",
				},
			},
		})
	}
	allowedDir := filepath.Join(paths.workspace, "allowed")
	if err := os.MkdirAll(allowedDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", allowedDir, err)
	}
	featurePath := filepath.Join(allowedDir, "feature.txt")
	if err := os.WriteFile(featurePath, []byte("feature-v1\n"), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", featurePath, err)
	}
	artifactsDir := filepath.Join(paths.sofa, "artifacts")
	if err := os.MkdirAll(artifactsDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", artifactsDir, err)
	}
	reportPath := filepath.Join(artifactsDir, "report.json")
	if err := os.WriteFile(reportPath, []byte(`{"status":"ok","feature":"v1"}`+"\n"), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", reportPath, err)
	}

	if _, err := invokeHostTool(stream, "call-ckpt-1", "sofa_checkpoint", map[string]any{
		"completed":  []string{"implemented feature.txt and report.json"},
		"next_steps": []string{"complete work"},
	}); err != nil {
		return err
	}
	if _, err := invokeHostTool(stream, "call-complete-1", "sofa_complete_work", map[string]any{
		"summary": "feature.txt and report.json ready",
	}); err != nil {
		return err
	}

	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{
				TurnId:             startReq.TurnId,
				AssistantMessageId: "msg-work",
				FinalContent:       "work completed",
			},
		},
	})
}

func (s *scriptedServer) runQC(stream harnessv2.AgentHarness_RunTurnServer, startReq *harnessv2.StartTurnRequest, sessReq *harnessv2.OpenSessionRequest, paths scriptedPaths, probe nestedProbe) error {
	var issues []map[string]any
	var shallowOK, excludeOK bool

	// The QC round execs into the same shared epoch container as Work, so it sees the same nesting
	// sidecar and image store: a QC-side probe that lists a Work-created marker proves the sharing.
	if err := probe.run("qc", paths); err != nil {
		return err
	}
	if scriptedEnv(sessReq, "SOFA_SCRIPTED_QC_MODE") == "writable-paths" {
		return s.runWritablePathsQC(stream, startReq, sessReq, paths)
	}

	reportPath := filepath.Join(paths.sofa, "artifacts", "report.json")

	// 1. Container mode: the shared epoch container deliberately mounts /workspace and
	// /.sofa/artifacts read-write so one long-lived container can carry the toolchain cache across
	// Work, Gatekeeper and QC rounds. Read-only behaviour is enforced on the HOST side instead: the
	// runner snapshots the mount sources before and after every Gatekeeper and QC round and fails the
	// node with "qc workspace tampered during read-only QC round <n>" as soon as QC writes through.
	// This turn therefore never touches the audited tree unless a negative test opts in.
	if !paths.host {
		env := sessReq.GetHarnessEnv()
		if target := strings.TrimSpace(env["SOFA_SCRIPTED_QC_TAMPER_WRITE"]); target != "" {
			if err := os.WriteFile(filepath.Join(paths.sofa, "artifacts", target), []byte("tampered\n"), 0o644); err != nil {
				issues = append(issues, map[string]any{
					"criterion": "read_only_isolation",
					"code":      "tamper_write_failed",
					"message":   err.Error(),
				})
			}
		}
		// The epoch container must keep the state earlier rounds created; the Work phase records the
		// probe, so a missing marker proves QC is looking at a different container.
		if probeDir := strings.TrimSpace(env["SOFA_SCRIPTED_CACHE_PROBE"]); probeDir != "" {
			hitPath := filepath.Join(probeDir, "cache-hit")
			if _, err := os.Stat(hitPath); err != nil {
				issues = append(issues, map[string]any{
					"criterion": "cache_persistence",
					"code":      "cache_missing",
					"message":   fmt.Sprintf("the shared epoch container lost %q: %v", hitPath, err),
				})
			}
		}
	}

	// 2b. Host mode: verify QC really received a disposable `--depth=1 --no-local` clone of the
	// work branch, never the main workspace.
	if paths.host {
		shallowPath := filepath.Join(paths.workspace, ".git", "shallow")
		shallowBytes, shallowErr := os.ReadFile(shallowPath)
		if shallowErr != nil || len(strings.TrimSpace(string(shallowBytes))) == 0 {
			issues = append(issues, map[string]any{
				"criterion": "clone_isolation",
				"code":      "qc_clone_not_shallow",
				"message":   fmt.Sprintf("expected a shallow QC clone: err=%v content=%q", shallowErr, string(shallowBytes)),
			})
		} else {
			shallowOK = true
		}
		alternatesPath := filepath.Join(paths.workspace, ".git", "objects", "info", "alternates")
		if _, altErr := os.Stat(alternatesPath); altErr == nil {
			issues = append(issues, map[string]any{
				"criterion": "clone_isolation",
				"code":      "qc_clone_is_local",
				"message":   "QC clone must be created with --no-local and must not borrow objects via alternates",
			})
		}
		excludeBytes, excludeErr := os.ReadFile(filepath.Join(paths.workspace, ".git", "info", "exclude"))
		if excludeErr != nil || !strings.Contains(string(excludeBytes), "/.sofa/") {
			issues = append(issues, map[string]any{
				"criterion": "clone_isolation",
				"code":      "qc_clone_missing_sofa_exclude",
				"message":   fmt.Sprintf("expected .git/info/exclude to exclude /.sofa/: err=%v content=%q", excludeErr, string(excludeBytes)),
			})
		} else {
			excludeOK = true
		}
	}

	// 3. Verify frozen workspace and artifact contents match Work output.
	featBytes, err := os.ReadFile(filepath.Join(paths.workspace, "allowed", "feature.txt"))
	if err != nil || strings.TrimSpace(string(featBytes)) != "feature-v1" {
		issues = append(issues, map[string]any{
			"criterion": "feature_content",
			"code":      "missing_feature",
			"message":   fmt.Sprintf("unexpected feature.txt: err=%v content=%q", err, string(featBytes)),
		})
	}
	repBytes, err := os.ReadFile(reportPath)
	if err != nil || !strings.Contains(string(repBytes), `"status":"ok"`) {
		issues = append(issues, map[string]any{
			"criterion": "feature_content",
			"code":      "missing_report",
			"message":   fmt.Sprintf("unexpected report.json: err=%v content=%q", err, string(repBytes)),
		})
	}

	// SOFA_SCRIPTED_QC_ESCAPE_WRITE lets an isolation test make the QC turn write through a path
	// (typically a tracked symlink) that may resolve outside the disposable clone. A successful
	// write is not reported as an issue: the point is that the runner must catch the resulting
	// change to the Work workspace itself.
	if target := strings.TrimSpace(os.Getenv("SOFA_SCRIPTED_QC_ESCAPE_WRITE")); target != "" {
		escapePath := target
		if !filepath.IsAbs(escapePath) {
			escapePath = filepath.Join(paths.workspace, escapePath)
		}
		if writeErr := os.WriteFile(escapePath, []byte("qc-tampered\n"), 0o644); writeErr != nil {
			issues = append(issues, map[string]any{
				"criterion": "read_only_isolation",
				"code":      "escape_write_rejected",
				"message":   writeErr.Error(),
			})
		}
	}

	// SOFA_SCRIPTED_QC_MARKER lets an end-to-end test observe that this QC turn ran and what it
	// concluded, without depending on how the control plane persists the QC ledger.
	if marker := os.Getenv("SOFA_SCRIPTED_QC_MARKER"); marker != "" {
		verdict := "pass"
		if len(issues) > 0 {
			verdict = "revise"
		}
		codes := make([]string, 0, len(issues))
		for _, issue := range issues {
			codes = append(codes, fmt.Sprint(issue["code"]))
		}
		summary := fmt.Sprintf("verdict=%s host=%v shallow=%v exclude=%v issues=%s",
			verdict, paths.host, shallowOK, excludeOK, strings.Join(codes, ","))
		_ = os.WriteFile(marker, []byte(summary), 0o644)
	}

	if len(issues) > 0 {
		if _, err := invokeHostTool(stream, "call-open-issues", "sofa_qc_open_issues", map[string]any{
			"issues": issues,
		}); err != nil {
			return err
		}
		if _, err := invokeHostTool(stream, "call-verdict-revise", "sofa_qc_submit_verdict", map[string]any{
			"decision": "revise",
			"summary":  "qc verification failed",
		}); err != nil {
			return err
		}
	} else {
		if _, err := invokeHostTool(stream, "call-verdict-pass", "sofa_qc_submit_verdict", map[string]any{
			"decision": "pass",
			"summary":  "verified read-only workspace and report.json",
		}); err != nil {
			return err
		}
	}

	return stream.Send(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv2.TurnResult{
				TurnId:             startReq.TurnId,
				AssistantMessageId: "msg-qc",
				FinalContent:       "qc completed",
			},
		},
	})
}

func (s *scriptedServer) AbortTurn(_ context.Context, _ *harnessv2.AbortTurnRequest) (*harnessv2.AbortTurnResponse, error) {
	return &harnessv2.AbortTurnResponse{}, nil
}

func (s *scriptedServer) ResumeSession(_ context.Context, _ *harnessv2.ResumeSessionRequest) (*harnessv2.ResumeSessionResponse, error) {
	return &harnessv2.ResumeSessionResponse{}, nil
}

func (s *scriptedServer) ReadMCPResource(_ context.Context, _ *harnessv2.ReadMCPResourceRequest) (*harnessv2.ReadMCPResourceResponse, error) {
	return &harnessv2.ReadMCPResourceResponse{}, nil
}

func (s *scriptedServer) CloseSession(_ context.Context, req *harnessv2.CloseSessionRequest) (*harnessv2.CloseSessionResponse, error) {
	s.mu.Lock()
	delete(s.sessions, req.SessionId)
	s.mu.Unlock()
	return &harnessv2.CloseSessionResponse{}, nil
}

func main() {
	sdk.Serve(newScriptedServer())
}
