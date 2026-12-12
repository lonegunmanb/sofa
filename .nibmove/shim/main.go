// Command nibshim generates the transitional real type-alias shim that keeps an
// internal import path compiling after its implementation moved into nib/.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/format"
	"go/types"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

func main() {
	pkgSub := flag.String("pkg", "", "internal package sub-path, e.g. sandbox/runtime")
	flag.Parse()
	if *pkgSub == "" {
		fmt.Fprintln(os.Stderr, "-pkg is required")
		os.Exit(2)
	}
	root, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	nibPath := "github.com/lonegunmanb/sofa/nib/" + *pkgSub
	cfg := &packages.Config{Mode: packages.NeedTypes | packages.NeedName, Dir: root}
	pkgs, err := packages.Load(cfg, nibPath)
	if err != nil {
		panic(err)
	}
	if len(pkgs) != 1 {
		panic(fmt.Sprintf("expected one package for %s, got %d", nibPath, len(pkgs)))
	}
	p := pkgs[0]
	if len(p.Errors) > 0 {
		for _, e := range p.Errors {
			fmt.Fprintln(os.Stderr, "load error:", e)
		}
		os.Exit(1)
	}
	pkgName := p.Name
	alias := path.Base(*pkgSub)

	var body bytes.Buffer
	scope := p.Types.Scope()
	names := scope.Names()
	sort.Strings(names)
	for _, name := range names {
		obj := scope.Lookup(name)
		if !obj.Exported() {
			continue
		}
		switch o := obj.(type) {
		case *types.TypeName:
			if o.IsAlias() {
				continue
			}
			typeParams := ""
			if named, ok := o.Type().(*types.Named); ok && named.TypeParams() != nil && named.TypeParams().Len() > 0 {
				params := make([]string, 0, named.TypeParams().Len())
				for i := 0; i < named.TypeParams().Len(); i++ {
					tp := named.TypeParams().At(i)
					params = append(params, fmt.Sprintf("%s %s", tp.Obj().Name(), types.TypeString(tp.Constraint(), nil)))
				}
				typeParams = "[" + strings.Join(params, ", ") + "]"
			}
			fmt.Fprintf(&body, "type %s%s = %s.%s%s\n\n", name, typeParams, alias, name, typeParams)
		case *types.Const:
			fmt.Fprintf(&body, "const %s = %s.%s\n\n", name, alias, name)
		case *types.Var:
			fmt.Fprintf(&body, "var %s = %s.%s\n\n", name, alias, name)
		case *types.Func:
			sig, ok := o.Type().(*types.Signature)
			if !ok {
				continue
			}
			if sig.TypeParams() != nil && sig.TypeParams().Len() > 0 {
				fmt.Fprintf(os.Stderr, "generic func %s.%s needs a hand-written wrapper\n", *pkgSub, name)
				continue
			}
			fmt.Fprintf(&body, "var %s = %s.%s\n\n", name, alias, name)
		}
	}

	var out bytes.Buffer
	fmt.Fprintf(&out, "package %s\n\n", pkgName)
	fmt.Fprintf(&out, "// Transitional aliases onto the extracted nib substrate.\n")
	fmt.Fprintf(&out, "//\n")
	fmt.Fprintf(&out, "// Deprecated: use %s instead. This file only exists so that\n", nibPath)
	fmt.Fprintf(&out, "// not-yet-migrated callers keep compiling; it will be removed once the\n")
	fmt.Fprintf(&out, "// imports are rewritten.\n")
	fmt.Fprintf(&out, "\nimport %s %q\n\n", alias, nibPath)
	out.Write(body.Bytes())

	src, err := format.Source(out.Bytes())
	if err != nil {
		fmt.Fprintf(os.Stderr, "format error: %v\nraw:\n%s\n", err, out.String())
		os.Exit(1)
	}
	dst := filepath.Join(root, "internal", *pkgSub, "alias_nib.go")
	if err := os.WriteFile(dst, src, 0o644); err != nil {
		panic(err)
	}
	fmt.Printf("wrote %s\n", dst)
}
