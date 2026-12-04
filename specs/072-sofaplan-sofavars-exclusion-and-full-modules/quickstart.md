# Quickstart: 072 `.sofaplan` SofaVars Exclusion & Full Static-Module Packaging

## Observe the exclusion

```bash
# Given a project with local variable files:
#   sofa.sofavars  sofa.sofavars.json  prod.auto.sofavars  sub/leak.auto.sofavars
sofa plan -out workflow.sofaplan
unzip -l workflow.sofaplan | grep -i sofavars   # => no output (zero leakage)
unzip -l workflow.sofaplan | grep main.sofa.hcl # => bundle/config/main.sofa.hcl
```

## Observe declared-module packaging

```hcl
# main.sofa.hcl
module "inactive_feature" {
  source   = "./modules/inactive_feature"
  for_each = toset([])   # zero runtime instances today
}
```

```bash
sofa init                                # populates .sofa/modules/inactive_feature
sofa plan -out workflow.sofaplan
unzip -l workflow.sofaplan | grep inactive_feature   # => bundle/modules/inactive_feature/...
unzip -l workflow.sofaplan | grep orphan             # => no output (undeclared orphan excluded)
```

## Programmatic check (Tier 1)

```go
planned, _ := plan.New(plan.Args{Directory: cfg, BundlePath: "config" /* no module nodes */})
_ = plan.SaveArchive(archivePath, planned, plan.ArchiveSource{ConfigDir: cfg, ModulesDir: mods})
loaded, _ := plan.LoadArchive(archivePath, t.TempDir(), plan.LoadArchiveOptions{})
// loaded.ModulesDir/inactive_feature/main.sofa.hcl must exist
// loaded.ModulesDir/orphan/stale.txt must not exist
```

## Verification commands

```bash
gofmt -l .
go vet ./...
go test ./internal/plan/... -count=1
go test ./... -count=1
```