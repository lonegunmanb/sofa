# Spec: Slice 141 — Worker `supported_runtimes` / `nested_virt` API, CLI and Demo Projection

**Feature**: `specs/141-workers-api-and-cli-runtime-nested-virt/`
**Blueprint**: `docs/stage9/141-workers-api-and-cli-runtime-nested-virt.md`
**Design**: `docs/stage9/multi-runtime-sandbox-and-nested-virt-scheduling-design.md` §1, §3, §5
**Depends on**: `136` (`sysinfo.Probe` emits `Attributes["runtime"]` and `Attributes["cpu.nested_virt"]`)

## 1. Problem statement

Slice 136 made every worker advertise which container runtimes it can drive (through the
comma-joined `runtime` attribute) and whether its host exposes a usable nested-virtualization
capability (through `cpu.nested_virt = "true" | "false"`). Slice 135 froze the scheduler side:
`katacontainer` / `gvisor` only inject a `runtime set_contains <name>` implicit constraint and never
auto-lock `cpu.nested_virt`, so an operator can opt into L2 KVM with an explicit
`constraint { attribute = "cpu.nested_virt" ... }`.

The control plane still hides that capability. `GET /api/v1/workers` only forwards the raw
comma-joined string to whoever remembers to split it, and — critically —
`sanitizedAttributes` drops `cpu.nested_virt` because the allow-list is limited to
`os`/`arch`/`hostname`/`ip`/`runtime`/`meta.*`. `sofa workers list` has no column for either fact,
and the `--ui-demo` fleet fixture uses attribute keys (`host.ip`, `container.rt`, `region`) that the
sanitizer strips, so the demo projection cannot exercise the new fields at all.

## 2. User stories

- **US1 — Typed runtime list**: as an API consumer (dashboard, MCP resource
  `sofa://workers/capacity`, external automation), `GET /api/v1/workers` returns
  `supported_runtimes` as a sorted, de-duplicated, always-non-`nil` `[]string` and
  `nested_virt` as a `bool`, so no client has to parse the `runtime` attribute.
- **US2 — Capability visibility**: as an operator, `cpu.nested_virt` survives the attribute
  sanitizer, so the advertised hardware capability is observable through the same endpoint.
- **US3 — CLI parity**: as an operator, `sofa workers list` renders `RUNTIMES` and
  `NESTED_VIRT` (`yes` / `no`) columns, while `--json` passes the raw server payload through
  untouched.
- **US4 — Backward compatibility**: as an operator running a newer CLI against an older
  control plane, the table falls back to the legacy `runtime` attribute and
  `allow_host_sandbox`, so the columns are still populated.
- **US5 — Faithful demo fleet**: as a reviewer of `--ui-demo`, the fixture workers advertise
  real sanitizer-visible keys (`os`, `arch`, `hostname`, `ip`, `runtime`, `cpu.nested_virt`,
  `meta.*`) covering `docker`, `podman`, `nerdctl`, `katacontainer`, `gvisor` and `host`.

## 3. Functional requirements

- **FR-001** `server.WorkerView` gains `SupportedRuntimes []string` (`json:"supported_runtimes"`)
  and `NestedVirt bool` (`json:"nested_virt"`).
- **FR-002** `SupportedRuntimes` is derived from `Attributes["runtime"]` split on `,` or `;`,
  whitespace-trimmed, empty tokens dropped, de-duplicated, plus `host` when
  `AllowHostSandbox` is true, then sorted ascending (`sort.Strings`). The empty case returns a
  non-`nil` `[]string{}` so JSON encodes `[]`, never `null`.
- **FR-003** `NestedVirt` is `strings.EqualFold(strings.TrimSpace(Attributes["cpu.nested_virt"]), "true")`.
- **FR-004** `sanitizedAttributes` must additionally allow the exact key `cpu.nested_virt`;
  every other key keeps its current verdict (credentials and unrelated keys stay stripped).
- **FR-005** `cli.workerListEntry` gains the same two JSON fields, `writeWorkersTable` adds
  `RUNTIMES` after `STATUS` and `NESTED_VIRT` after it, and single-flight row rendering uses
  `workerRuntimes` / `workerNestedVirt`.
- **FR-006** `workerRuntimes` prefers `supported_runtimes`; when empty it falls back to
  splitting `attributes.runtime` on `,`, de-duplicating in encounter order and appending `host`
  when `allow_host_sandbox` is true and not already present; with nothing at all it renders `-`.
- **FR-007** `workerNestedVirt` renders `yes` when `nested_virt` is true **or** the legacy
  `attributes["cpu.nested_virt"]` is `"true"` case-insensitively; otherwise `no`.
- **FR-008** `--json` output is the indented server payload, so the new fields round-trip
  unmodified.
- **FR-009** `internal/uidemo.DemoWorkers` fixtures populate exactly the sanitizer-visible key
  set for all three demo nodes, with the runtime and nested-virt matrices from the blueprint.
- **FR-010** MCP resource `sofa://workers/capacity` inherits the new fields because it
  serializes the same `server.WorkersResponse`; no MCP code change is permitted or needed.

## 4. Acceptance criteria

1. `go test ./internal/server/ ./internal/cli/ -count=1` passes with the new assertions.
2. `GET /api/v1/workers` for a DEAD record without a `runtime` attribute still encodes
   `"supported_runtimes":[]`.
3. `sofa workers list` prints the header
   `PROCESS_ID HOST/OS IP STATUS RUNTIMES NESTED_VIRT CPU (USED/ALLOC) MEMORY (USED/ALLOC) GPUS (USED/HEALTHY/TOTAL) NOTES`.
4. `go run ./scripts/check-go-quality.go` passes.
5. `git diff --exit-code internal/actor/ web/` shows no changes.

## 5. Out of scope

- Any Vue/TypeScript change (slice `142` owns `web/`).
- Any change to `internal/actor/*` or `internal/third_party/wontonsched`.
- New probing logic (slice `136`) or new engine dispatch (slice `137`).
