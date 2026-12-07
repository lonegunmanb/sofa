// Command hookspurity runs the actor domain purity analyzer as a standalone
// go vet tool:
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
