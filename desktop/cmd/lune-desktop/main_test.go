//go:build mygo_nowebview

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo"
)

// The build tag removes the backend. Also catch code that would try to use
// the disabled page API, including code for another target platform.
func TestSelfDrawnDesktop(t *testing.T) {
	if mygo.WebViewAvailable() {
		t.Fatal("desktop was built with a browser backend")
	}
	fset := token.NewFileSet()
	windows := 0
	for _, root := range []string{"../../cmd", "../../internal"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for n := range ast.Preorder(f) {
				switch node := n.(type) {
				case *ast.SelectorExpr:
					switch node.Sel.Name {
					case "WebView", "NewWebView", "Page", "LoadURL", "LoadHTML", "Eval", "EvalContext", "OpenDevTools":
						t.Errorf("%s: unexpected page API %s", fset.Position(node.Pos()), node.Sel)
					}
				case *ast.CompositeLit:
					if typ, ok := node.Type.(*ast.SelectorExpr); ok && typ.Sel.Name == "WindowOptions" {
						windows++
						checkWindow(t, fset, node)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if windows == 0 {
		t.Fatal("missing self-drawn window")
	}
}

func checkWindow(t *testing.T, fset *token.FileSet, node *ast.CompositeLit) {
	t.Helper()
	content := false
	for _, field := range node.Elts {
		kv, ok := field.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		switch key.Name {
		case "URL":
			t.Errorf("%s: window URL is not allowed", fset.Position(field.Pos()))
		case "Content":
			if call, ok := kv.Value.(*ast.CallExpr); ok {
				content = types.ExprString(call.Fun) == "ui.View"
			}
		}
	}
	if !content {
		t.Errorf("%s: window must render ui.View", fset.Position(node.Pos()))
	}
}
