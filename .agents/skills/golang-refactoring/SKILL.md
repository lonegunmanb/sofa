---
name: "golang-refactoring"
description: "Safe, tool-driven Go refactoring for sofa: structural-before-behavioral discipline, blast-radius safety net, gopls CLI transforms, gradual package moves via type aliases (e.g. nib/ extraction), and cycle-breaking via consumer-side interfaces."
compatibility: "Requires go and gopls on PATH."
metadata:
  source: "Adapted from samber/cc-skills-golang@golang-refactoring for sofa"
---

# Go Refactoring — Safe Structural Change for `sofa`

Refactoring changes internal structure without changing observable behavior. Go's toolchain (`gopls` CLI, `gofmt -r`, `go fix`, `go vet`) proves key transforms safe by construction; for everything reflection or tags can reach (`json`, `hcl`, `text/template`), tests remain the safety net.

## The Core Loop

**Understand → Safety net → Small tool-driven step → Verify → Atomic single-category commit.**

1. **Understand** — Map blast radius before editing using `gopls references` and `go list -f '{{.Imports}}'`.
2. **Safety net** — Gate caution on the *blast radius's* coverage, not repo-wide coverage:
   - **High (≥80% touched-function coverage):** Refactor with tools; verify with build/vet/test after each step.
   - **Medium (~40–80%):** Add targeted table-driven tests covering the touched paths and confirm they pass *before* refactoring.
   - **Low/Zero (<40% or uncovered touched lines):** Write characterization (pinning) tests first, introduce a minimal consumer-side interface seam if needed, and restrict transforms to `gopls rename` / `gopls codeaction -kind=refactor.inline.call` until a net exists.
   - Check blast-radius coverage with `go test -covermode=atomic -coverpkg=./... -coverprofile=cover.out ./<pkg>/...` then `go tool cover -func=cover.out`. Remember Go reports *statement* coverage (not branch coverage) and drops packages without `_test.go` unless `-coverpkg=./...` is passed.
3. **Small tool-driven step** — Prefer `gopls` CLI or `gofmt -r` over hand-edits (see [references/go-tooling.md](references/go-tooling.md)).
4. **Verify** — Run the repo gates after every step:
   ```powershell
   go build ./...
   go vet ./...
   go run ./cmd/nibboundary ./nib/...
   go run scripts/check-go-quality.go
   ```
   Add `go test -race ./...` for concurrency changes and `benchstat old.txt new.txt` for hot paths.
5. **Atomic single-category commit** — Purely structural or purely behavioral, never both. Start each step from a clean baseline; if a mechanical step goes red, revert and re-attempt instead of patching forward.

## Hard Rules

- **Structural before behavioral — never mix them.** Complete and verify structural moves (package extractions, renames, interface seams) before introducing behavioral changes or bug fixes. Separate a code move from a performance optimization as well.
- **Prefer `gopls` CLI over hand-edits.** `gopls rename -w` and `gopls codeaction -exec -w -kind=refactor.inline.call` are behavior-preserving by construction — they refuse on shadowing, interface breakage, or side-effect duplication. Treat a `gopls` refusal as a real semantic hazard, never a tool bug to bypass by hand.
- **Escalate bulk rewrites instead of manual repetition.** `gofmt -r` → `//go:fix inline` (`go fix`) → `eg` / `gopatch` → `go/analysis` fixer. Never use `sed`/regex replace for structural Go edits.
- **Move types across packages via real type aliases (`type X = newpkg.X`).** Never `type X newpkg.X` (which creates a distinct, incompatible type). Ideal for `sofa` Stage 12 `nib/` extraction: move the definition into `nib/...`, leave a `// Deprecated: use newpkg.X instead.` alias in `internal/...`, migrate callers incrementally, then delete the alias once `gopls references` returns zero call sites. See [references/structural.md](references/structural.md).
- **Break import cycles with a consumer-side interface first.** Define a narrow interface in the consuming package naming only the methods it calls; Go's implicit interface satisfaction decouples the producer with zero call-site changes. See [references/structural.md](references/structural.md).
- **Grep for tags and reflection after any rename.** `gopls rename` only checks compilation — it cannot see `json`/`hcl`/`yaml` struct tags, `text/template` fields, or reflection dispatch.
- **Verify `nib/` dependency boundaries on every extraction step.** Run `go run ./cmd/nibboundary ./nib/...` before committing any package move into `nib/`.

## Risk Stratification

| Risk | Transforms | Verification Gate |
| --- | --- | --- |
| **Low** | `gopls rename`, extract/inline variable or constant, `gofmt -s`, `gopls imports -w`, local `refactor.rewrite.*` | `go build ./...`, `go vet ./...`, targeted `go test` |
| **Medium** | Extract function/method (`gopls` Extract can drop comments — always inspect the diff), cross-package inline call, single-param add/remove, introducing generics | Confirm targeted tests cover the blast radius first, then run full package tests |
| **High** | Cross-package type/function moves (`internal/` → `nib/`), splitting/merging packages, breaking import cycles, wide signature changes, exported API changes | Full safety net + `nibboundary` + `scripts/check-go-quality.go` + explicit review before landing |

## Common Transforms Quick Reference

| Smell / Goal | Mechanical Tool / Technique | Risk |
| --- | --- | --- |
| Misleading symbol or package name | `gopls rename -w file.go:line:col NewName` (or `-pkg <importpath> Old New`) | Low |
| Trivial wrapper / forwarding call | `gopls codeaction -exec -w -kind=refactor.inline.call file.go:line:col` | Low |
| Long function / mixed abstraction | `gopls codeaction -exec -w -kind=refactor.extract.function file.go:#start,#end` (check comments!) | Medium |
| Bloated file in same package | `gopls codeaction -exec -w -kind=refactor.extract.toNewFile file.go:#start,#end` | Low |
| Unused parameter | `gopls codeaction -exec -w -kind=refactor.rewrite.removeUnusedParam file.go:line:col` | Medium |
| Move type to `nib/` or another package | Real alias `type Old = newpkg.New` + incremental caller migration | High |
| Import cycle | Consumer-side interface → leaf package → `internal/` → mediator | High |
| Repeated expression rewrite | `gofmt -r 'pattern -> replacement' -w .` + `gopls imports -w` | Low |
| Deprecation call-site migration | Add `//go:fix inline` on wrapper + run `go fix ./...` | Medium |

## Detailed References

- **[references/structural.md](references/structural.md)** — The 4 cycle-breaking strategies, package boundary design, type-alias gradual code repair (including `nib/` extraction workflow), `init()`/global state decoupling, generics litmus test, and common mistakes.
- **[references/go-tooling.md](references/go-tooling.md)** — `gopls` CLI command reference (no MCP required), `gofmt -r`, `//go:fix inline`, bulk rewrite escalation, `deadcode`, and `sofa`'s `scripts/check-go-quality.go` & `cmd/nibboundary` gates.
