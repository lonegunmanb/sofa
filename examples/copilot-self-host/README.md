# Dual-Copilot Podman Self-Hosting Template (`copilot-self-host`)

This template runs a containerized self-hosting pipeline on **sofa** using **`runtime = "podman"`** for both Work and QC, with **`harness.copilot`** driving both phases through independent `model_provider` configurations (`model_provider.work` and `model_provider.qc`):

1. **Slice Planning & Implementation (`worker.plan_slices`, `dynamic_worker.implement_slices`)**: `harness.copilot` + `model_provider.work` inside `sandbox.go_dev` (`runtime = "podman"`), restricted to `var.writable_paths` and required to produce `summary.md`.
2. **Deterministic Cross-Platform Gatekeeper (`go_quality`)**: Runs `go run ./scripts/check-go-quality.go` (`gofmt -l .`, `go vet ./...`, and `go test ./... -count=1`) inside `sandbox.go_dev` with `require_clean_worktree = true` before the LLM audit.
3. **Independent Read-Only QC (`qc`)**: `harness.copilot` + `model_provider.qc` auditing a read-only workspace mount of `sandbox.go_dev` together with `summary.md`. QC always runs in the owning worker's sandbox (`sandbox.go_dev`, `runtime = "podman"`); the read-only container workspace is what isolates the audit, and host shallow-clone isolation applies only when the worker sandbox is `runtime = "host"`.
4. **Rebase Merge & Preservation (`merge.integrate`, `preserve.integration_branch`)**: Rebases verified slice branches and preserves the resulting integration branch.

> **Recommended patterns:** For complex stateful slices and bug fixes, see [`examples/two-worker-test-first`](../two-worker-test-first) and [`examples/README.md`](../README.md) for the **Two-Worker Test-First (`*_tests` → `*_impl`)**, **Contract-First**, and **Incremental Gatekeeper** patterns.

---

## 1. Install Local Linux Plugin (`copilot`)

From the `sofa` repository root, install `sofa-harness-copilot` for container execution into `~/.sofa/plugins`:

```bash
go run ./scripts/install-local-plugins.go -only copilot
```

---

## 2. Configure `copilot.auto.sofavars` & Generate a Plan

Edit `examples/copilot-self-host/copilot.auto.sofavars` (`*.sofavars` is gitignored) with your `work_*` and `qc_*` model provider settings and `slice_prompt`, then initialize and inspect the compiled plan:

```bash
go run ./cmd/sofa init ./examples/copilot-self-host --state-dir ./examples/copilot-self-host/.sofa
go run ./cmd/sofa plan --state-dir ./examples/copilot-self-host/.sofa --out ./examples/copilot-self-host/.sofa/self-host.sofaplan
```

---

## 3. Start `sofa server --dev` & Apply

```bash
go run ./cmd/sofa server --dev
go run ./cmd/sofa apply ./examples/copilot-self-host
```
