package hostinput

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectedHostInputsUseReader(t *testing.T) {
	// These functions read Agentbox state or discover approved mount sources.
	exempt := map[string]map[string]int{
		"auxfiles/auxfiles.go": {"Install": 3, "hasLiveSiblingSession": 2},
		"pkgcfg/conda.go":      {"condaPrefix": 1, "identity": 1},
	}
	for _, pkg := range []string{"claudebridge", "agybridge", "grokbridge", "codexbridge", "oauthbridge", "auxfiles", "pkgcfg"} {
		files, err := os.ReadDir(filepath.Join("..", pkg))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range files {
			name := entry.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			file := filepath.Join(pkg, name)
			set := token.NewFileSet()
			node, err := parser.ParseFile(set, filepath.Join("..", file), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			var osName string
			for _, imp := range node.Imports {
				if imp.Path.Value != `"os"` {
					continue
				}
				osName = "os"
				if imp.Name != nil {
					osName = imp.Name.Name
				}
				if osName == "." {
					t.Errorf("%s: dot-import of os defeats the host input guard", file)
				}
			}
			for _, decl := range node.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if osName == "" {
					continue
				}
				n, allowed := 0, 0
				if ok {
					allowed = exempt[file][fn.Name.Name]
				}
				ast.Inspect(decl, func(node ast.Node) bool {
					sel, ok := node.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					id, ok := sel.X.(*ast.Ident)
					if !ok || id.Name != osName {
						return true
					}
					switch sel.Sel.Name {
					case "Open", "ReadFile", "Stat":
						n++
						if n > allowed {
							t.Errorf("%s: use hostinput to read host inputs", set.Position(sel.Pos()))
						}
					}
					return true
				})
			}
		}
	}
}
