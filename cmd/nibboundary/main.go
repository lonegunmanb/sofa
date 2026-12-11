// Command nibboundary runs the nib substrate dependency boundary analyzer as a
// standalone go vet tool:
//
//	go run ./cmd/nibboundary ./nib/...
//
// Or via go vet -vettool:
//
//	go build -o ./nibboundary ./cmd/nibboundary
//	go vet -vettool=./nibboundary ./...
package main

import (
	"golang.org/x/tools/go/analysis/singlechecker"

	"github.com/lonegunmanb/sofa/tools/linters/nibboundary"
)

func main() {
	singlechecker.Main(nibboundary.Analyzer)
}
