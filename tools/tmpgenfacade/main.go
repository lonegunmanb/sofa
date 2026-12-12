
// Command tmpgenfacade emits alias/forward facade skeletons for a package.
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
	srcPath := os.Args[1]   // e.g. github.com/lonegunmanb/sofa/nib/sysinfo
	selfPkg := os.Args[2]   // package clause of the facade, e.g. sysinfo
	target := os.Args[3]    // import alias in facade, e.g. nibsysinfo

	cfg := &packages.Config{Mode: packages.NeedName | packages.NeedTypes | packages.NeedTypesInfo | packages.NeedDeps}
	pkgs, err := packages.Load(cfg, srcPath)
	if err != nil {
		panic(err)
	}
	if len(pkgs) != 1 || pkgs[0].Types == nil {
		panic("load failed")
	}
	src := pkgs[0].Types

	imports := map[string]string{}
	qual := func(p *types.Package) string {
		if p.Path() == srcPath {
			return ""
		}
		imports[p.Name()] = p.Path()
		return p.Name()
	}

	scope := src.Scope()
	names := scope.Names()
	sort.Strings(names)

	var aliases, consts, vars, funcs []string
	for _, name := range names {
		obj := scope.Lookup(name)
		if !obj.Exported() {
			continue
		}
		switch o := obj.(type) {
		case *types.TypeName:
			if o.IsAlias() {
				aliases = append(aliases, fmt.Sprintf("%s = %s.%s", name, target, name))
				continue
			}
			named, ok := o.Type().(*types.Named)
			if !ok {
				aliases = append(aliases, fmt.Sprintf("%s = %s.%s", name, target, name))
				continue
			}
			if tps := named.TypeParams(); tps != nil && tps.Len() > 0 {
				var decls, args []string
				for i := 0; i < tps.Len(); i++ {
					tp := tps.At(i)
					decls = append(decls, fmt.Sprintf("%s %s", tp.Obj().Name(), tp.Constraint().String()))
					args = append(args, tp.Obj().Name())
				}
				aliases = append(aliases, fmt.Sprintf("%s[%s] = %s.%s[%s]", name, strings.Join(decls, ", "), target, name, strings.Join(args, ", ")))
				continue
			}
			aliases = append(aliases, fmt.Sprintf("%s = %s.%s", name, target, name))
		case *types.Const:
			consts = append(consts, fmt.Sprintf("%s = %s.%s", name, target, name))
		case *types.Var:
			vars = append(vars, fmt.Sprintf("%s = %s.%s", name, target, name))
		case *types.Func:
			sig, ok := o.Type().(*types.Signature)
			if !ok {
				continue
			}
			if sig.Recv() != nil {
				continue
			}
			if sig.TypeParams() != nil && sig.TypeParams().Len() > 0 {
				fmt.Fprintf(os.Stderr, "SKIP generic func %s\n", name)
				continue
			}
			params := sig.Params()
			var decls, args []string
			for i := 0; i < params.Len(); i++ {
				p := params.At(i)
				ts := types.TypeString(p.Type(), qual)
				switch {
				case sig.Variadic() && i == params.Len()-1:
					slice, ok := p.Type().(*types.Slice)
					if !ok {
						panic("variadic param is not slice: " + name)
					}
					decls = append(decls, fmt.Sprintf("p%d ...%s", i, types.TypeString(slice.Elem(), qual)))
					args = append(args, fmt.Sprintf("p%d...", i))
				default:
					decls = append(decls, fmt.Sprintf("p%d %s", i, ts))
					args = append(args, fmt.Sprintf("p%d", i))
				}
			}
			results := sig.Results()
			var res string
			var rets []string
			switch results.Len() {
			case 0:
			case 1:
				res = " " + types.TypeString(results.At(0).Type(), qual)
				rets = append(rets, "")
			default:
				var rs []string
				for i := 0; i < results.Len(); i++ {
					rs = append(rs, types.TypeString(results.At(i).Type(), qual))
					rets = append(rets, "")
				}
				res = " (" + strings.Join(rs, ", ") + ")"
			}
			body := "return"
			if len(rets) == 0 {
				body = ""
			}
			if len(rets) == 1 {
				body = "return"
			}
			var stmt string
			if len(rets) > 1 {
				stmt = fmt.Sprintf("r0, r1, r2 := %s.%s(%s)", target, name, strings.Join(args, ", "))
				// generic: emit per-arity
				switch len(rets) {
				case 2:
					stmt = fmt.Sprintf("r0, r1 := %s.%s(%s)", target, name, strings.Join(args, ", "))
					stmt += "\n\treturn r0, r1"
				default:
					panic("too many results for " + name)
				}
			} else if len(rets) == 1 {
				stmt = fmt.Sprintf("%s %s.%s(%s)", body, target, name, strings.Join(args, ", "))
			} else {
				stmt = fmt.Sprintf("%s.%s(%s)", target, name, strings.Join(args, ", "))
			}
			funcs = append(funcs, fmt.Sprintf("func %s(%s)%s {\n\t%s\n}", name, strings.Join(decls, ", "), res, stmt))
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "// Package %s is the compatibility facade kept for the gradual Stage 12\n// migration to the nib substrate.\n//\n// Deprecated: every symbol below is a real Go type alias or a plain constant /\n// variable / function forward to %s. New code must\n// import the nib package directly; slice 191 deletes this package.\npackage %s\n\n", selfPkg, srcPath, selfPkg)
	var imps []string
	for name, path := range imports {
		if name == path {
			imps = append(imps, fmt.Sprintf("\t%q", path))
			continue
		}
		imps = append(imps, fmt.Sprintf("\t%s %q", name, path))
	}
	sort.Strings(imps)
	if len(imps) > 0 {
		b.WriteString("import (\n")
		b.WriteString(strings.Join(imps, "\n"))
		b.WriteString("\n\n")
		fmt.Fprintf(&b, "\t%s %q\n)\n\n", target, srcPath)
	} else {
		b.WriteString("import (\n")
		fmt.Fprintf(&b, "\t%s %q\n)\n\n", target, srcPath)
	}

	if len(consts) > 0 {
		b.WriteString("const (\n")
		for _, c := range consts {
			fmt.Fprintf(&b, "\t%s\n", c)
		}
		b.WriteString(")\n\n")
	}
	if len(vars) > 0 {
		b.WriteString("var (\n")
		for _, v := range vars {
			fmt.Fprintf(&b, "\t%s\n", v)
		}
		b.WriteString(")\n\n")
	}
	if len(aliases) > 0 {
		b.WriteString("type (\n")
		for _, a := range aliases {
			fmt.Fprintf(&b, "\t%s\n", a)
		}
		b.WriteString(")\n\n")
	}
	for _, f := range funcs {
		b.WriteString(f)
		b.WriteString("\n\n")
	}
	fmt.Print(b.String())
}
