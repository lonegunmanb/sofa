// Command hookspurity runs the actor, turn, harness, and worker domain purity
// analyzer, including generated gen/<actor>/logic.go adapter files, as a
// standalone go vet tool:
//
//	go build -o ./hookspurity ./cmd/hookspurity
//	go vet -vettool=./hookspurity ./...
package main

import (
	"golang.org/x/tools/go/analysis/singlechecker"

	"github.com/lonegunmanb/sofa/tools/linters/hookspurity"
)

func main() {
	singlechecker.Main(hookspurity.Analyzer)
}
