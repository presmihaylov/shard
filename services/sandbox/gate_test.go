package sandbox_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// bringUps are the provider calls that leave a runtime up, which a parked daemon must never make.
var bringUps = []string{"Create", "Start", "Resume", "Fork"}

// Every function that makes one admits it first, so a new path to a runtime cannot pass the park unseen.
func TestEveryBringUpPassesTheGate(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var found []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			admits, calls := false, []string{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if sel.Sel.Name == "admit" {
					admits = true
				}
				if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "Provider" && slices.Contains(bringUps, sel.Sel.Name) {
					calls = append(calls, sel.Sel.Name)
				}
				return true
			})
			for _, c := range calls {
				found = append(found, fn.Name.Name+" "+c)
				if !admits {
					t.Errorf("%s calls Provider.%s without s.admit first", fn.Name.Name, c)
				}
			}
		}
	}
	// The paths as they stand, so one that moves or a new one is looked at here.
	want := []string{"Complete Create", "Complete Start", "Fork Fork", "Resume Resume", "startWithin Start"}
	slices.Sort(found)
	if !slices.Equal(found, want) {
		t.Errorf("the bring-ups are %q, want %q", found, want)
	}
}
