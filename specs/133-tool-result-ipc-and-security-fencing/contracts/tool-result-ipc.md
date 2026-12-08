# Contract: Out-of-Band Tool Result Channel

**Slice**: `133` · **Package**: `internal/tool/runtime`

## 1. Environment contract

| Key | Direction | Contract |
|---|---|---|
| `SOFA_TOOL_RESULT_PATH` | sofa → tool | absolute path of the per-call result file. The directory exists; the file does not. |
| `(?i)SOFA_TOOL_*` | tool author → sofa | reserved. Declaring one is a permanent error. |

The tool must treat `SOFA_TOOL_RESULT_PATH` as write-once and must never `Mkdir` its parent.

## 2. Read contract

```go
type readOutcome struct {
    Payload json.RawMessage // non-nil only when Err == nil && Used
    Used    bool            // true whenever the channel was touched, including failures
    Err     error           // symlink, FIFO, hard link, oversize, empty, malformed JSON
}
```

### Invariants

1. `Used == false` **iff** the result file did not exist (`fs.ErrNotExist`).
2. `Err != nil ⇒ Used == true`. A tool can therefore never fall back to `stdout` after failing the
   out-of-band write.
3. The file is opened with `os.OpenRoot(root)` + `root.OpenFile(name, O_RDONLY|O_NOFOLLOW|O_NONBLOCK, 0)`.
4. `stat.Nlink` must be exactly `1`.
5. `len(payload) <= maxResultBytes` (`4 MiB` by default) enforced with `io.LimitReader(max+1)`.
6. `json.Valid(bytes.TrimSpace(payload))` must hold; an all-whitespace file is an error.

## 3. Dual-mode resolution

| channel used | stdout | outcome |
|---|---|---|
| no | valid JSON under cap | **legacy success** |
| no | over cap | error `... stdout exceeds maximum captured size of N bytes without SOFA_TOOL_RESULT_PATH` |
| no | invalid JSON | error `... invalid JSON stdout: ...` |
| yes | anything | channel payload is authoritative; stdout is ignored |
| yes, malformed | anything | error `... invalid out-of-band result: <cause>` |

## 4. Filesystem contract

```
<host root>                      0o700  (0o711 when the root is mounted into a container)
└── call-<32 hex chars>          0o700 host / 0o777 container
    └── result.json              created by the tool
```

- `<host root>` is `/.sofa/tool-ipc/{work,qc}` inside the container and
  `<execRoot>/tool-ipc/{work,qc}` on the host. **It is never inside the workspace.**
- The call directory name carries 128 bits of `crypto/rand` entropy, so a tool cannot guess a sibling
  call's directory even when the outer root is traversable.
- The runtime `RemoveAll`s the call directory after reading, and `ScrubToolIPCDir`s the root before
  each attempt. Scrubbing restores a `0o755` directory a non-root container user may have created
  before deleting it.

## 5. Error strings (frozen)

```
tool environment key %q is reserved by sofa runtime
<kind>_tool <id> invalid out-of-band result: %v
<kind>_tool <id> stdout exceeds maximum captured size of %d bytes without SOFA_TOOL_RESULT_PATH
```

`internal/trap/runtime` classifies the last two as output-contract violations, so a probe tool that
produces a malformed payload yields `ErrProbeOutput`.

## 6. Compatibility

`ContainerExecFunc`, `ToolExecFactory`, `ContainerRunResult` and `ContainerExecResult` are unchanged.
An existing tool that writes its payload to `stdout` keeps working; a tool that adopts the channel gets
stronger guarantees with no workflow HCL change.
