# Quickstart: `hookspurity`

## Run the analyzer as a gate

```bash
# build the standalone vet tool
go build -o /tmp/hookspurity ./cmd/hookspurity

# scan the whole module (only internal/actor/*/domain packages report)
go vet -vettool=/tmp/hookspurity ./...
```

A violation looks like:

```text
internal/actor/merge/domain/merge.go:21:2: [HP004] non-deterministic call time.Now breaks state-machine replayability | FIX: pass logical timestamps or epochs via request parameters rather than reading wall-clock time or random generators.
```

## Run the slice tests

```bash
gofmt -l ./tools/linters/hookspurity ./cmd/hookspurity
go vet ./tools/linters/hookspurity/... ./cmd/hookspurity/...
go test -v ./tools/linters/hookspurity/... -count=1
go build ./cmd/hookspurity
```

The `analysistest` fixtures live under
`tools/linters/hookspurity/testdata/src/sofa/internal/actor/`:

| Fixture | Purpose |
| :--- | :--- |
| `valid/domain/valid.go` | pure data state + service that must stay quiet (`time.Time` value methods, caller-supplied `io.Reader`) |
| `bad/domain/bad.go` | one `// want` per `HP001`–`HP005` violation |
| `bad/domain/service.go` | `HP005` field/write matrix: named underlying struct, grouped names, nested/interface/channel fields, index/deref/increment writes |
| `other/nondomain.go` | non-`domain` package that must be skipped |

Five in-memory `analysis.Pass` tests (`TestHooksPurity_ImportMatrices`,
`TestHooksPurity_TimeValueMethodsStayPure`, `TestHooksPurity_CryptoRandReaderCalls`,
`TestHooksPurity_ServiceTypeResolution`, `TestHooksPurity_DiagnosticMessageTemplates`) assert the
import matrices, `time.Time` value-method purity, `crypto/rand.Reader` identity, type-based service
discovery, and the exact frozen diagnostic text at fixed line numbers.

## Write a new domain package

1. Keep state in one plain struct (`map`/`slice`/pointers are fine) and give it a value-receiver
   `Clone()`.
2. Put behaviour on a service struct holding only read-only scalars and a `*slog.Logger`.
3. Never call `time.Now`/`rand.*`; pass logical timestamps in request parameters.
4. Never start goroutines or use channels; emit outcomes and let the generated actor coordinate.
