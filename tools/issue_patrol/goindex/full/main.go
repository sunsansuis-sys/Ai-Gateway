// Offline Linux analysis of a frozen module. Never execute the target program.
package main

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/tools/go/callgraph"
	"golang.org/x/tools/go/callgraph/cha"
	"golang.org/x/tools/go/callgraph/rta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

type function struct {
	Path       string
	Start, End int
	Name       string
}
type edge struct {
	From, To, Line int
	Possible       bool
	Method         string
}
type graph struct {
	Functions                                                              []function
	Edges                                                                  []edge
	Packages, ExternalPackages, Files, Generated, Roots                    int
	TypeErrors, ParseErrors, LoadErrors, Unresolved, Dropped               int
	StaticSites, DynamicSites, ExternalSites, CHACandidates, RTACandidates int
	AmbiguousSites, RetainedRTA, RetainedCHA                               int
}

func unpack(dir string, input io.Reader) error {
	tr := tar.NewReader(input)
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		total += h.Size
		if total > 160_000_000 || h.Typeflag != tar.TypeReg || !filepath.IsLocal(h.Name) || filepath.Clean(h.Name) != h.Name {
			return fmt.Errorf("invalid source file")
		}
		p := filepath.Join(dir, h.Name)
		if err = os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, err = io.CopyN(f, tr, h.Size)
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return err
	}
	m, err := modfile.Parse("go.mod", b, nil)
	if err != nil {
		return fmt.Errorf("invalid go.mod")
	}
	for _, r := range m.Replace {
		if r.New.Version == "" {
			return fmt.Errorf("local module replacements are unsupported")
		}
	}
	return nil
}

func load(dir string, g *graph) ([]*packages.Package, error) {
	env := append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local", "GOENV=off", "GOFLAGS=", "GOPROXY=off", "GONOPROXY=none", "GOPACKAGESDRIVER=off", "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	pkgs, err := packages.Load(&packages.Config{
		Dir: dir, Mode: packages.LoadAllSyntax, Env: env, BuildFlags: []string{"-mod=readonly", "-buildvcs=false"},
	}, "./...")
	if err != nil || len(pkgs) == 0 {
		return nil, fmt.Errorf("module load failed")
	}
	g.Packages = len(pkgs)
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		g.ExternalPackages++
		for _, e := range p.Errors {
			switch e.Kind {
			case packages.ParseError:
				g.ParseErrors++
			case packages.TypeError:
				g.TypeErrors++
			default:
				g.LoadErrors++
			}
		}
	})
	g.ExternalPackages -= len(pkgs)
	if g.ParseErrors+g.TypeErrors+g.LoadErrors > 0 {
		return nil, fmt.Errorf("package errors: load=%d parse=%d type=%d", g.LoadErrors, g.ParseErrors, g.TypeErrors)
	}
	return pkgs, nil
}

// Use physical source positions, including nested closures. Never follow //line
// directives when mapping a call back to the snapshot sent by the reviewer.
func declarations(dir string, pkgs []*packages.Package, g *graph) map[token.Pos]int {
	type item struct {
		pos token.Pos
		f   function
	}
	var decls []item
	for _, p := range pkgs {
		for _, file := range p.Syntax {
			g.Files++
			if ast.IsGenerated(file) {
				g.Generated++
			}
			path, _ := filepath.Rel(dir, p.Fset.PositionFor(file.Pos(), false).Filename)
			ast.Inspect(file, func(n ast.Node) bool {
				var pos token.Pos
				var name string
				switch d := n.(type) {
				case *ast.FuncDecl:
					if d.Body == nil {
						return false
					}
					pos = d.Name.Pos()
					obj, ok := p.TypesInfo.Defs[d.Name].(*types.Func)
					if !ok {
						return false
					}
					name = obj.FullName()
				case *ast.FuncLit:
					pos = d.Type.Func
					name = fmt.Sprintf("%s.closure@%d:%d", p.PkgPath, p.Fset.PositionFor(pos, false).Line, p.Fset.PositionFor(pos, false).Column)
				default:
					return true
				}
				start, end := p.Fset.PositionFor(n.Pos(), false).Line, p.Fset.PositionFor(n.End(), false).Line
				decls = append(decls, item{pos, function{filepath.ToSlash(path), start, end, name}})
				return true
			})
		}
	}
	sort.Slice(decls, func(i, j int) bool {
		a, b := decls[i], decls[j]
		if a.f.Path != b.f.Path {
			return a.f.Path < b.f.Path
		}
		return a.pos < b.pos
	})
	ids := map[token.Pos]int{}
	for _, d := range decls {
		ids[d.pos] = len(g.Functions)
		g.Functions = append(g.Functions, d.f)
	}
	return ids
}

type site struct {
	from int
	pos  token.Pos
}
type link struct {
	site
	to int
}

func analyze(dir string, pkgs []*packages.Package, g *graph) {
	ids := declarations(dir, pkgs, g)
	prog, initial := ssautil.AllPackages(pkgs, ssa.InstantiateGenerics)
	prog.Build()
	var roots []*ssa.Function
	for _, p := range ssautil.MainPackages(initial) {
		roots = append(roots, p.Func("init"), p.Func("main"))
	}
	g.Roots = len(roots)
	// RTA refines reachable indirect calls. Preserve CHA for library/unreachable
	// callers, without claiming that a possible target was executed.
	targets := map[link]string{}
	refined := map[site]bool{}
	resolved := map[site]bool{}
	sites := map[site]bool{}
	consume := func(cg *callgraph.Graph, method string) {
		for fn, node := range cg.Nodes {
			if fn == nil || fn.Synthetic != "" && fn.Origin() == nil {
				continue
			}
			from, ok := ids[fn.Pos()]
			if !ok {
				continue
			}
			for _, block := range fn.Blocks {
				for _, inst := range block.Instrs {
					c, ok := inst.(ssa.CallInstruction)
					if !ok || !c.Pos().IsValid() {
						continue
					}
					if _, ok := c.Common().Value.(*ssa.Builtin); ok {
						continue
					}
					sites[site{from, c.Pos()}] = c.Common().StaticCallee() == nil
				}
			}
			for _, e := range node.Out {
				if e.Site == nil || !e.Site.Pos().IsValid() {
					continue
				}
				s := site{from, e.Site.Pos()}
				dynamic, found := sites[s]
				if !found {
					continue
				}
				resolved[s] = true
				if dynamic && method == "rta" {
					refined[s] = true
				}
				to, local := ids[e.Callee.Func.Pos()]
				if !local {
					continue
				}
				key := link{s, to}
				if !dynamic {
					targets[key] = "static"
					continue
				}
				if method == "rta" {
					g.RTACandidates++
				} else {
					g.CHACandidates++
					if refined[s] {
						continue
					}
				}
				targets[key] = method
			}
		}
	}
	if len(roots) > 0 {
		consume(rta.Analyze(roots, true).CallGraph, "rta")
	}
	consume(cha.CallGraph(prog), "cha")
	// For a highly polymorphic site there is no principled way to pick the
	// first few names. Do not surface arbitrary targets as evidence.
	local := map[site]int{}
	for k := range targets {
		local[k.site]++
	}
	for k, method := range targets {
		if method != "static" && local[k.site] > 32 {
			g.Dropped++
			continue
		}
		switch method {
		case "rta":
			g.RetainedRTA++
		case "cha":
			g.RetainedCHA++
		}
		g.Edges = append(g.Edges, edge{k.from, k.to, prog.Fset.PositionFor(k.pos, false).Line, method != "static", method})
	}
	for s, dynamic := range sites {
		if dynamic {
			g.DynamicSites++
		} else {
			g.StaticSites++
		}
		if !resolved[s] {
			g.Unresolved++
		} else if dynamic && local[s] > 32 {
			g.AmbiguousSites++
		} else if local[s] == 0 {
			g.ExternalSites++
		}
	}
	sort.Slice(g.Edges, func(i, j int) bool {
		a, b := g.Edges[i], g.Edges[j]
		if a.From != b.From {
			return a.From < b.From
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Method != b.Method {
			return a.Method < b.Method
		}
		return a.To < b.To
	})
}

func run() error {
	dir, err := os.MkdirTemp("", "patrol-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err = unpack(dir, os.Stdin); err != nil {
		return fmt.Errorf("invalid snapshot")
	}
	g := new(graph)
	pkgs, err := load(dir, g)
	if err != nil {
		return err
	}
	analyze(dir, pkgs, g)
	return json.NewEncoder(os.Stdout).Encode(g)
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, strings.TrimSpace(err.Error()))
		os.Exit(1)
	}
}
