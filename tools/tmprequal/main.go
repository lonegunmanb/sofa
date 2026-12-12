// Command tmprequal rewrites one package qualifier and its import path across Go
// files with byte-precise edits (no reformatting of untouched code).
package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
)

type edit struct {
	start, end int
	text       string
}

func main() {
	oldQual, newQual, oldPath, newPath := os.Args[1], os.Args[2], os.Args[3], os.Args[4]
	for _, path := range os.Args[5:] {
		src, err := os.ReadFile(path)
		if err != nil {
			panic(err)
		}
		if !strings.Contains(string(src), oldQual) && !strings.Contains(string(src), oldPath) {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
		if err != nil {
			panic(err)
		}
		var edits []edit
		for _, imp := range file.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if p == oldPath {
				// Replace the quoted path literal exactly.
				start := fset.Position(imp.Path.Pos()).Offset
				end := fset.Position(imp.Path.End()).Offset
				edits = append(edits, edit{start, end, `"` + newPath + `"`})
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || ident.Name != oldQual {
				return true
			}
			// Skip selector chains rooted at a shadowed identifier.
			if ident.Obj != nil {
				return true
			}
			start := fset.Position(ident.Pos()).Offset
			end := fset.Position(ident.End()).Offset
			edits = append(edits, edit{start, end, newQual})
			return true
		})
		if len(edits) == 0 {
			continue
		}
		sort.Slice(edits, func(i, j int) bool { return edits[i].start > edits[j].start })
		out := append([]byte{}, src...)
		for _, e := range edits {
			out = append(append(append([]byte{}, out[:e.start]...), []byte(e.text)...), out[e.end:]...)
		}
		if err := os.WriteFile(path, out, 0o644); err != nil {
			panic(err)
		}
	}
}
