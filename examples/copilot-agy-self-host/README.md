# Copilot + Antigravity (`agy`) Self-Hosting Template (`copilot-agy-self-host`)

This template runs a cross-harness self-hosting pipeline on **sofa** (`runtime = "host"` in `sofa server --dev` mode):

1. **Slice Planning & Implementation (`worker.plan_slices`, `dynamic_worker.implement_slices`)**: `harness.copilot` + `model_provider.work` inside `sandbox.go_dev` (`runtime = "host"`), restricted to `var.writable_paths` and required to produce `summary.md`.
2. **Deterministic Cross-Platform Gatekeeper (`go_quality`)**: Runs `go run ./scripts/check-go-quality.go` (`gofmt -l .`, `go vet ./...`, and `go test ./... -count=1`) inside `sandbox.qc_audit` with `require_clean_worktree = true` before the LLM audit.
3. **Independent Cross-Harness Read-Only QC (`qc`)**: `harness.agy` (`model_provider = null`, `model = "gemini-4-carbon-medium"`) auditing the isolated read-only shallow clone and `summary.md` via local signed-in `agy acp` (or `GEMINI_API_KEY` when `var.agy_gemini_api_key_ref` is set).
4. **Rebase Merge & Preservation (`merge.integrate`, `preserve.integration_branch`)**: Rebases verified slice branches and preserves the resulting integration branch.

---

## 1. Install Local Host Plugins (`copilot` + `agy`)

From the `sofa` repository root, install both `sofa-harness-copilot` and `sofa-harness-agy` for your host OS/architecture into `~/.sofa/plugins`:

```bash
go run ./scripts/install-local-plugins.go -host
```

Ensure you have signed in once via `agy` (or `agy acp --login`), or set `agy_gemini_api_key_ref = "GEMINI_API_KEY"` for API-key mode.

---

## 2. Configure `copilot.auto.sofavars` & Generate a Plan

Edit `examples/copilot-agy-self-host/copilot.auto.sofavars` (`*.sofavars` is gitignored) with your `work_*` model provider settings and `slice_prompt`, then initialize and inspect the compiled plan:

```bash
go run ./cmd/sofa init ./examples/copilot-agy-self-host --state-dir ./examples/copilot-agy-self-host/.sofa
go run ./cmd/sofa plan --state-dir ./examples/copilot-agy-self-host/.sofa --out ./examples/copilot-agy-self-host/.sofa/self-host.sofaplan
```

---

## 3. Start `sofa server --dev` & Apply

```bash
go run ./cmd/sofa server --dev
go run ./cmd/sofa apply ./examples/copilot-agy-self-host
```
