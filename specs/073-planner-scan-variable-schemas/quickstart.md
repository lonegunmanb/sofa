# Quickstart: `planner.ScanVariableSchemas`

```go
package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lonegunmanb/sofa/internal/planner"
)

func main() {
	schemas, err := planner.ScanVariableSchemas(context.Background(), "examples/copilot-agy-self-host")
	if err != nil {
		panic(err)
	}
	for _, s := range schemas {
		fmt.Printf("%-24s %-8s %-12s sensitive=%v default=%s\n",
			s.Name, s.Kind, s.TypeExpr, s.Sensitive, string(s.DefaultValue))
	}
	encoded, err := json.MarshalIndent(schemas, "", "  ")
	if err != nil {
		panic(err)
	}
	fmt.Println(string(encoded))
}
```

Expected properties against `examples/copilot-agy-self-host`:

- All 22 top-level variables are returned in declaration order, starting with `repo_url`.
- `work_api_key` has `Sensitive: true`, `HasDefault: true`, `DefaultValue == nil`.
- `writable_paths` has `Kind: "complex"` and a JSON array default.
- `plan_human_approval` / `enable_pr_delivery` have `Kind: "bool"`.

## Verification commands

```sh
go test ./internal/planner/ -run 'ScanVariableSchemas' -count=1
gofmt -l .
go vet ./...
go test ./... -count=1
```
