// SPDX-License-Identifier: MIT
// Temporary facade generator for the Stage 12 nib extraction; deleted after use.

package main

import (
	"fmt"
	"go/types"
	"os"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

func main() {
	src, dst, pkgName, docLine := os.Args[1], os.Args[2], os.Args[3], os.Args[4]
	cfg := &packages.Config{Mode: packages.NeedTypes | packages.NeedName | packages.NeedCompiledGoFiles | packages.NeedImports | packages.NeedDeps}
	pkgs, err := packages.Load(cfg, src)
	if err != nil {
		panic(err)
	}
	if len(pkgs) != 1 {
		panic(fmt.Sprintf("expected 1 package, got %d", len(pkgs)))
	}
	pkg := pkgs[0]
	if len(pkg.Errors) > 0 {
		panic(pkg.Errors)
	}
	srcPath := pkg.PkgPath
	imports := map[string]string{srcPath: "nib"}
	q := func(p *types.Package) string {
		if p == nil {
			return ""
		}
		if alias, ok := imports[p.Path()]; ok {
			return alias
		}
		imports[p.Path()] = p.Name()
		return p.Name()
	}
	ts := func(t types.Type) string { return types.TypeString(t, q) }

	scope := pkg.Types.Scope()
	names := scope.Names()
	sort.Strings(names)

	var consts, vars, typesOut, funcs []string
	for _, name := range names {
		obj := scope.Lookup(name)
		if !obj.Exported() {
			continue
		}
		switch o := obj.(type) {
		case *types.Const:
			consts = append(consts, fmt.Sprintf("%s = nib.%s", name, name))
		case *types.Var:
			vars = append(vars, fmt.Sprintf("%s = nib.%s", name, name))
		case *types.TypeName:
			if o.IsAlias() {
				typesOut = append(typesOut, fmt.Sprintf("type %s = nib.%s", name, name))
				break
			}
			named, ok := o.Type().(*types.Named)
			if !ok {
				panic("unexpected type " + name)
			}
			tp, use := "", ""
			if tps := named.TypeParams(); tps != nil && tps.Len() > 0 {
				var params, args []string
				for i := 0; i < tps.Len(); i++ {
					p := tps.At(i)
					params = append(params, p.Obj().Name()+" "+ts(p.Constraint()))
					args = append(args, p.Obj().Name())
				}
				tp = "[" + strings.Join(params, ", ") + "]"
				use = "[" + strings.Join(args, ", ") + "]"
			}
			typesOut = append(typesOut, fmt.Sprintf("type %s%s = nib.%s%s", name, tp, name, use))
		case *types.Func:
			sig := o.Type().(*types.Signature)
			if sig.TypeParams() != nil && sig.TypeParams().Len() > 0 {
				panic("generic func not supported: " + name)
			}
			params, args, results := "", "", ""
			var ps, as, rs []string
			for i := 0; i < sig.Params().Len(); i++ {
				p := sig.Params().At(i)
				t := ts(p.Type())
				if sig.Variadic() && i == sig.Params().Len()-1 {
					t = "..." + ts(p.Type().(*types.Slice).Elem())
					as = append(as, p.Name()+"...")
				} else {
					as = append(as, p.Name())
				}
				ps = append(ps, p.Name()+" "+t)
			}
			params = "(" + strings.Join(ps, ", ") + ")"
			args = "(" + strings.Join(as, ", ") + ")"
			switch sig.Results().Len() {
			case 0:
			case 1:
				results = " " + ts(sig.Results().At(0).Type())
			default:
				for i := 0; i < sig.Results().Len(); i++ {
					rs = append(rs, ts(sig.Results().At(i).Type()))
				}
				results = " (" + strings.Join(rs, ", ") + ")"
			}
			ret := ""
			if sig.Results().Len() > 0 {
				ret = "return "
			}
			funcs = append(funcs, fmt.Sprintf("func %s%s%s {\n\t%s nib.%s%s\n}", name, params, results, ret, name, args))
		default:
			panic(fmt.Sprintf("unsupported object %s (%T)", name, obj))
		}
	}

	var out strings.Builder
	fmt.Fprintf(&out, "// Package %s is the transitional compatibility facade kept for the gradual\n", pkgName)
	fmt.Fprintf(&out, "// Stage 12 migration to the nib substrate.\n//\n")
	fmt.Fprintf(&out, "// Deprecated: every symbol below is a real Go type alias, constant re-export or\n")
	fmt.Fprintf(&out, "// a plain function forward to the nib package. New code must import\n")
	fmt.Fprintf(&out, "// %s directly; slice 191 deletes this package.\n", docLine)
	fmt.Fprintf(&out, "package %s\n\nimport (\n", pkgName)
	paths := make([]string, 0, len(imports))
	for p := range imports {
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool {
		ai, aj := imports[paths[i]], imports[paths[j]]
		if ai == aj {
			return paths[i] < paths[j]
		}
		return ai < aj
	})
	for _, p := range paths {
		alias := imports[p]
		base := p[strings.LastIndex(p, "/")+1:]
		if alias == base {
			fmt.Fprintf(&out, "\t%q\n", p)
			continue
		}
		fmt.Fprintf(&out, "\t%s %q\n", alias, p)
	}
	fmt.Fprintf(&out, ")\n")
	block := func(prefix string, items []string) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&out, "\n%s (\n", prefix)
		for _, it := range items {
			fmt.Fprintf(&out, "\t%s\n", it)
		}
		fmt.Fprintf(&out, ")\n")
	}
	block("const", consts)
	block("var", vars)
	for _, it := range typesOut {
		fmt.Fprintf(&out, "\n// %s mirrors its nib counterpart.\n%s\n", strings.Fields(it)[1], it)
	}
	for _, it := range funcs {
		fmt.Fprintf(&out, "\n%s\n", it)
	}
	if err := os.WriteFile(dst, []byte(out.String()), 0o644); err != nil {
		panic(err)
	}
}
