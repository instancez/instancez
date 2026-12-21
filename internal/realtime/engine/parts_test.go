package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"testing"
)

func recvName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return ""
	}
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

var guarded = map[string]bool{"router": true, "dispatcher": true, "core": true, "sessions": true, "sweeper": true, "dispatchState": true}

func failOnEngine(t *testing.T, what string, n ast.Node) {
	t.Helper()
	ast.Inspect(n, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == "Engine" {
			t.Errorf("%s mentions Engine", what)
		}
		return true
	})
}

func TestPartsDoNotReferenceEngine(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := map[string]int{}
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if gd, ok := d.(*ast.GenDecl); ok {
				for _, sp := range gd.Specs {
					if ts, ok := sp.(*ast.TypeSpec); ok && guarded[ts.Name.Name] {
						seen[ts.Name.Name+" type"]++
						failOnEngine(t, ts.Name.Name+" type", ts.Type)
					}
				}
				continue
			}
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			recv := recvName(fd)
			if !guarded[recv] {
				continue
			}
			seen[recv]++
			failOnEngine(t, recv+"."+fd.Name.Name, fd)
		}
	}
	for _, k := range []string{"router", "dispatcher", "core", "sessions", "sweeper", "router type", "dispatcher type", "core type", "sessions type", "sweeper type", "dispatchState type"} {
		if seen[k] == 0 {
			t.Fatalf("no %s declarations found, got %v", k, seen)
		}
	}
}

func TestEnginePublicSurface(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var got []string
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || recvName(fd) != "Engine" {
				continue
			}
			if !fd.Name.IsExported() {
				t.Errorf("Engine has unexported method %s in %s", fd.Name.Name, name)
			}
			got = append(got, fd.Name.Name)
		}
	}
	slices.Sort(got)
	want := []string{
		"AuthenticateREST", "BroadcastREST", "Dispatch", "Event", "InlineSweep", "Lease", "Limits",
		"MaxChangesPerTx", "MaybeSweep", "PublicChannelsEnabled", "RunSweeper",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Engine methods = %v, want %v", got, want)
	}
}

func TestPartsExportNothing(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && (recvName(fd) == "sessions" || recvName(fd) == "sweeper") && fd.Name.IsExported() {
				t.Errorf("%s.%s is exported", recvName(fd), fd.Name.Name)
			}
		}
	}
}
