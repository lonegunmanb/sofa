# Quickstart: Slice 133 — Tool Out-of-Band Result IPC

## 1. Authoring a tool that uses the channel

A `go_tool` or `external_tool` reads `SOFA_TOOL_RESULT_PATH`. When it is set, write the result JSON
there and use `stdout`/`stderr` for humans only.

```go
func main() {
    if path := os.Getenv("SOFA_TOOL_RESULT_PATH"); path != "" {
        payload, _ := json.Marshal(result{Accepted: true})
        // Publish atomically: a concurrent worker must never read a partial file.
        tmp := path + ".tmp"
        if err := os.WriteFile(tmp, payload, 0o644); err != nil {
            log.Fatal(err)
        }
        if err := os.Rename(tmp, path); err != nil {
            log.Fatal(err)
        }
    } else {
        fmt.Println(`{"accepted":true}`) // legacy stdout contract
    }
}
```

The sofa compiler writes this path atomically for you when the tool is declared with an `output`
schema — you only need to create the file, not the directory.

## 2. What the runtime guarantees

- The path lives at `/.sofa/tool-ipc/<role>/call-<128-bit>/result.json` inside a container, or under
  `<execRoot>/tool-ipc/<role>/call-<128-bit>/result.json` in host mode. It is **never** under
  `/workspace`.
- Work and QC tools get different `role` segments, so neither can read the other's payload.
- The directory is removed when the call returns, and every leftover from a previous attempt is
  scrubbed before a new attempt starts.
- A payload larger than `4 MiB` is a hard failure, as is a symlink, FIFO or hard link.

## 3. Declaring env vars

`SOFA_TOOL_*` is reserved. A workflow that declares one fails immediately:

```
tool environment key "SOFA_TOOL_RESULT_PATH" is reserved by sofa runtime
```

Declare any name outside that namespace.

## 4. Running the tests

```bash
# Tier 1 — invariants, no container needed
go test ./internal/tool/runtime/ ./internal/sandbox/runtime/ ./internal/action/runtime/ \
        ./internal/trap/runtime/ ./internal/worker/... ./internal/session/ -count=1

# Tier 2 — real Podman: noisy stdout, non-root image, symlink escape, clean git tree
go test -tags=integration ./internal/tool/runtime/ ./internal/action/runtime/ \
        -run "Test.*(OutOfBand|NoisyStdout|ToolResultIPC|ToolAction)" -count=1 -v

# Full gate
go run ./scripts/check-go-quality.go
```

## 5. Verifying the work tree stays clean

```bash
sofa apply plan.sofa.hcl
git -C /path/to/workspace status --porcelain   # must not list any tool-ipc path
```

## 6. Migrating an existing tool

1. Keep the `stdout` payload for one release — the runtime still accepts it (dual mode).
2. Add the `SOFA_TOOL_RESULT_PATH` write. Once present, the channel wins unconditionally.
3. Move logs onto `stdout`/`stderr`; slice 134 streams them live to the dashboard's `LogTable`.
