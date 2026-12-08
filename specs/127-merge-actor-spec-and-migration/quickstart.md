# Quickstart: slice 127

```bash
# the two acceptance gates
go run ./cmd/hookspurity ./internal/actor/merge/domain   # purity gate, no output = pass
go run ./scripts/check-go-quality.go                     # gofmt + vet + build

# behavioural proof: the 24 frozen merge behaviours plus the new domain suite
go test ./internal/actor/merge/... -count=1

# the specgen capability this slice adds
go test ./internal/specgen -run 'ManualConstructor|RejectsUnknownConstructor' -count=1
```

Inspect the persisted shape (it is now one envelope, not a flattened document):

```bash
go test ./internal/actor/merge -run TestMergeActor_EnqueueAccepted -count=1 -v
# state key: actorrt.KeyActorEnvelope ("sofa:actor:envelope")
# shape:     {"control": {...}, "domain": {...}, "outbox": [...]}
```

Re-run the generator probes that block the full migration:

```bash
grep -n "has no TLA+ translation" internal/specgen/gen_tla.go
```
