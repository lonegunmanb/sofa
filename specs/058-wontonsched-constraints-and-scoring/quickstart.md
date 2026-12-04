# Quickstart: `internal/third_party/wontonsched` core

**Feature Directory**: `specs/058-wontonsched-constraints-and-scoring/`

## Verify the slice

```bash
cd /workspace

gofmt -l .                                                   # must print nothing
go vet ./...                                                 # must exit 0
go test ./internal/third_party/wontonsched/... -count=1 -race
go test ./... -count=1                                       # full Tier 1 suite
```

Licence and isolation gates:

```bash
# every Go file must carry the MPL-2.0 SPDX header
grep -L 'SPDX-License-Identifier: MPL-2.0' internal/third_party/wontonsched/*.go   # prints nothing

# full canonical MPL-2.0 text
wc -l internal/third_party/wontonsched/LICENSE                                     # 360
grep -n 'Mozilla Public License\|^1\. Definitions\|Exhibit B' internal/third_party/wontonsched/LICENSE

# no sofa imports, no third-party imports beyond go-version
grep -rn 'lonegunmanb/sofa' internal/third_party/wontonsched/ || echo clean
go list -f '{{join .Imports "\n"}}' ./internal/third_party/wontonsched | sort -u
```

## Observe the behaviour

```bash
go test ./internal/third_party/wontonsched/... -run 'TestParse|TestCPUSet' -v -count=1
go test ./internal/third_party/wontonsched/... -run 'TestConstraint|TestAffinity' -v -count=1
go test ./internal/third_party/wontonsched/... -run 'TestAllocsFit|TestScore|TestSelect' -v -count=1
```

## Tiny REPL-style example

```go
cpu, _ := wontonsched.ParseMilliCPU("0.25")        // 250
mem, _ := wontonsched.ParseMemoryBytes("1.5g")     // 1610612736

c := wontonsched.Constraint{LTarget: "memory.total", Operand: ">=", RTarget: "24g"}
c.Evaluate(map[string]string{"memory.total": "25769803776"})   // true

a := wontonsched.Affinity{Constraint: wontonsched.Constraint{
    LTarget: "meta.pool", Operand: "=", RTarget: "gpu-ci"}, Weight: 50}
a.Score(map[string]string{"meta.pool": "gpu-ci"})              // 0.5

best, ok := wontonsched.SelectCandidate(
    wontonsched.ResourceRequest{ResourceTuple: wontonsched.ResourceTuple{MilliCPU: 1000, MemoryBytes: 1 << 30}},
    []wontonsched.NodeCandidate{
        {ID: "gpu-1", Allocatable: wontonsched.ResourceTuple{MilliCPU: 8000, MemoryBytes: 32 << 30}, HealthyGPUCount: 2},
        {ID: "cpu-1", Allocatable: wontonsched.ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 << 30}, Used: wontonsched.ResourceTuple{MilliCPU: 2000, MemoryBytes: 8 << 30}},
    },
    wontonsched.ScoringBinPack,
) // cpu-1, true
```
