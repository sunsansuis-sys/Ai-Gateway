package main

import (
	"archive/tar"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T, src string) (string, *graph) {
	t.Helper()
	dir := t.TempDir()
	for path, content := range map[string]string{"go.mod": "module example.test/fixture\n\ngo 1.27.4\n", "code.go": src, "ignored_windows.go": "package wrong\nfunc Invalid() { missing() }"} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, new(graph)
}

func TestDynamicTargets(t *testing.T) {
	for _, tt := range []struct {
		pkg, want string
		targets   int
	}{{"main", "rta", 1}, {"library", "cha", 2}} {
		t.Run(tt.pkg, func(t *testing.T) {
			dir, g := fixture(t, "package "+tt.pkg+`
type Runner interface { Run() }
type A struct{}
type B struct{}
func (A) Run() {}
func (B) Run() {}
func call(r Runner) { r.Run() }
func direct() { A{}.Run() }
func main() { call(A{}); direct() }
`)
			pkgs, err := load(dir, g)
			if err != nil {
				t.Fatal(err)
			}
			analyze(dir, pkgs, g)
			calls, direct := 0, 0
			for _, e := range g.Edges {
				from, to := g.Functions[e.From].Name, g.Functions[e.To].Name
				if strings.HasSuffix(from, ".call") {
					calls++
					if !e.Possible || e.Method != tt.want || e.Line != 7 || tt.want == "rta" && !strings.HasSuffix(to, ".A).Run") {
						t.Errorf("unexpected target %s via %+v", to, e)
					}
				}
				if strings.HasSuffix(from, ".direct") {
					direct++
					if e.Possible || !strings.HasSuffix(to, ".A).Run") {
						t.Errorf("unexpected direct call to %s", to)
					}
				}
			}
			if calls != tt.targets || direct != 1 || g.Files != 1 {
				t.Fatalf("incorrect edges: %+v", g)
			}
		})
	}
}

func TestTypeErrorDoesNotProduceGraph(t *testing.T) {
	dir, g := fixture(t, "package example\nfunc Bug() { missing() }\n")
	if _, err := load(dir, g); err == nil || g.TypeErrors == 0 {
		t.Fatal("expected type error")
	}
}

func TestNoArbitrarySubsetForWideDispatch(t *testing.T) {
	src := "package library\ntype Runner interface { Run() }\nfunc call(r Runner){r.Run()}\n"
	for i := 0; i < 33; i++ {
		src += fmt.Sprintf("type A%d struct{}\nfunc (A%d) Run(){}\n", i, i)
	}
	dir, g := fixture(t, src)
	pkgs, err := load(dir, g)
	if err != nil {
		t.Fatal(err)
	}
	analyze(dir, pkgs, g)
	if g.Dropped != 33 || g.AmbiguousSites != 1 || len(g.Edges) > 0 {
		t.Fatalf("unexpected truncation %+v", g)
	}
}

func TestSnapshotBoundary(t *testing.T) {
	for name, content := range map[string]string{"../outside": "x", "go.mod": "module a\nreplace example.test/b => ../outside\n"} {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(content))
		w.Close()
		if unpack(t.TempDir(), &buf) == nil {
			t.Fatal("expected unsafe input to be refused")
		}
	}
}
