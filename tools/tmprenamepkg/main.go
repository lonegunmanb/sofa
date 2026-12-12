// Command tmprenamepkg rewrites the package clause identifier of the given Go
// files without touching any other byte.
package main

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
)

func main() {
	newName := os.Args[1]
	for _, path := range os.Args[2:] {
		src, err := os.ReadFile(path)
		if err != nil {
			panic(err)
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, src, parser.PackageClauseOnly)
		if err != nil {
			panic(err)
		}
		start := fset.Position(file.Name.Pos()).Offset
		end := fset.Position(file.Name.End()).Offset
		if string(src[start:end]) == newName {
			continue
		}
		out := append(append(append([]byte{}, src[:start]...), []byte(newName)...), src[end:]...)
		if err := os.WriteFile(path, out, 0o644); err != nil {
			panic(err)
		}
		fmt.Printf("rewrote %s: %s -> %s\n", path, string(src[start:end]), newName)
	}
}
