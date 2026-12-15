// Local static analysis over the supplied snapshot only. No go list, downloads,
// filesystem imports, init code, generators or analyzed code are executed.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path"
	"sort"
	"strings"
)

type function struct {
	Path       string
	Start, End int
	Name       string
}
type edge struct {
	From, To, Line int
	Possible       bool
}
type graph struct {
	Functions                                                      []function
	Edges                                                          []edge
	ParseErrors, TypeErrors, Unresolved, ExternalPackages, Dropped int
}
type unit struct {
	name  string
	files []*ast.File
	info  types.Info
	pkg   *types.Package
	busy  bool
}
type loader struct {
	fs       *token.FileSet
	units    map[string]*unit
	external map[string]*types.Package
	g        graph
}

func (l *loader) Import(p string) (*types.Package, error) {
	if p == "unsafe" {
		return types.Unsafe, nil
	}
	u := l.units[p]
	if u == nil {
		if l.external[p] == nil {
			// Leave external types unresolved instead of inventing a local target.
			l.external[p] = types.NewPackage(p, path.Base(p))
			l.external[p].MarkComplete()
		}
		return l.external[p], nil
	}
	if u.busy {
		return nil, fmt.Errorf("cycle")
	}
	if u.pkg != nil {
		return u.pkg, nil
	}
	u.busy = true
	defer func() { u.busy = false }()
	u.info = types.Info{
		Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{},
		Types: map[ast.Expr]types.TypeAndValue{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	cfg := types.Config{Importer: l, Error: func(error) { l.g.TypeErrors++ }, DisableUnusedImportCheck: true}
	u.pkg, _ = cfg.Check(p, l.fs, u.files, &u.info)
	return u.pkg, nil
}

func target(e ast.Expr, info *types.Info) (*types.Func, *types.Interface) {
	var obj types.Object
	var iface *types.Interface
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
			continue
		case *ast.IndexExpr:
			e = x.X
			continue
		case *ast.IndexListExpr:
			e = x.X
			continue
		case *ast.Ident:
			obj = info.Uses[x]
		case *ast.SelectorExpr:
			if sel := info.Selections[x]; sel != nil {
				obj = sel.Obj()
				iface, _ = sel.Recv().Underlying().(*types.Interface)
			} else {
				obj = info.Uses[x.Sel]
			}
		}
		break
	}
	f, _ := obj.(*types.Func)
	if f != nil {
		f = f.Origin()
	}
	return f, iface
}

func main() {
	var in struct {
		Module, Root string
		Files        map[string]string
	}
	if json.NewDecoder(os.Stdin).Decode(&in) != nil {
		os.Exit(2)
	}
	l := loader{fs: token.NewFileSet(), units: map[string]*unit{}, external: map[string]*types.Package{}}
	paths := []string{}
	for p := range in.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	units := []string{}
	for _, p := range paths {
		file, err := parser.ParseFile(l.fs, p, in.Files[p], parser.SkipObjectResolution)
		if err != nil {
			l.g.ParseErrors++
			continue
		}
		pkg := path.Join(in.Module, strings.TrimPrefix(path.Dir(p)+"/", in.Root))
		u := l.units[pkg]
		if u == nil {
			u = &unit{name: file.Name.Name}
			l.units[pkg] = u
			units = append(units, pkg)
		}
		if file.Name.Name != u.name {
			l.g.ParseErrors++
			continue
		}
		u.files = append(u.files, file)
	}
	for _, p := range units {
		l.Import(p)
	}
	type body struct {
		decl *ast.FuncDecl
		info *types.Info
		fn   *types.Func
	}
	var funcs []body
	ids := map[*types.Func]int{}
	methods := map[string][]int{}
	for _, p := range units {
		u := l.units[p]
		for _, file := range u.files {
			for _, decl := range file.Decls {
				d, ok := decl.(*ast.FuncDecl)
				if !ok || d.Body == nil {
					continue
				}
				f, ok := u.info.Defs[d.Name].(*types.Func)
				if !ok {
					continue
				}
				id := len(funcs)
				ids[f] = id
				funcs = append(funcs, body{d, &u.info, f})
				pos := l.fs.PositionFor(d.Pos(), false)
				l.g.Functions = append(l.g.Functions, function{pos.Filename, pos.Line, l.fs.PositionFor(d.End(), false).Line, f.FullName()})
				if d.Recv != nil {
					methods[f.Name()] = append(methods[f.Name()], id)
				}
			}
		}
	}
	type dispatch struct {
		f     *types.Func
		iface *types.Interface
	}
	cache := map[dispatch][]int{}
	for i, b := range funcs {
		ast.Inspect(b.decl.Body, func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			} // no claims about callbacks
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			tv := b.info.Types[c.Fun]
			if tv.IsType() || tv.IsBuiltin() {
				return true // conversions and language built-ins have no project call edge
			}
			f, iface := target(c.Fun, b.info)
			line := l.fs.PositionFor(c.Pos(), false).Line
			if id, ok := ids[f]; ok {
				l.g.Edges = append(l.g.Edges, edge{i, id, line, false})
			} else if f != nil && iface != nil && iface.NumMethods() > 0 {
				key := dispatch{f, iface}
				matches, found := cache[key]
				if !found {
					// Invalid external types may compare equal in go/types after recovery.
					// Do not turn a missing dependency into an apparent interface match.
					valid := true
					for k := 0; k < iface.NumMethods(); k++ {
						if strings.Contains(iface.Method(k).Type().String(), "invalid type") {
							valid = false
							break
						}
					}
					for _, id := range methods[f.Name()] {
						if !valid || strings.Contains(funcs[id].fn.Type().String(), "invalid type") {
							continue
						}
						r := funcs[id].fn.Type().(*types.Signature).Recv().Type()
						if types.Implements(r, iface) || types.Implements(types.NewPointer(r), iface) {
							matches = append(matches, id)
						}
					}
					cache[key] = matches
				}
				if len(matches) == 0 {
					l.g.Unresolved++
				}
				for j, id := range matches {
					if j >= 8 {
						l.g.Dropped++
						continue
					}
					l.g.Edges = append(l.g.Edges, edge{i, id, line, true})
				}
			} else {
				l.g.Unresolved++
			}
			return true
		})
	}
	l.g.ExternalPackages = len(l.external)
	if json.NewEncoder(os.Stdout).Encode(l.g) != nil {
		os.Exit(3)
	}
}
