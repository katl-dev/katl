package operation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// Functions outside this package that may still set outcome fields. See
// docs/open-migrations.md.
var outcomeWritersAwaitingMigration = []string{
	"github.com/katl-dev/katl/internal/katlc/agent.failConfigApplyRecord",
}

func TestOnlyThisPackageEndsOperations(t *testing.T) {
	const self = "github.com/katl-dev/katl/internal/installer/operation"
	cmd := exec.Command("go", "list", "-export", "-deps", "-json=ImportPath,Dir,GoFiles,Imports,Export", "./...")
	cmd.Dir = filepath.Join("..", "..", "..")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	type listed struct {
		ImportPath, Dir, Export string
		GoFiles, Imports        []string
	}
	exports := map[string]string{}
	var importers []listed
	for decoder := json.NewDecoder(bytes.NewReader(out)); ; {
		var pkg listed
		if err := decoder.Decode(&pkg); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		exports[pkg.ImportPath] = pkg.Export
		if slices.Contains(pkg.Imports, self) {
			importers = append(importers, pkg)
		}
	}
	if len(importers) == 0 {
		t.Fatal("found no package that imports the operation package")
	}

	fset := token.NewFileSet()
	imports := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		return os.Open(exports[path])
	})
	for _, pkg := range importers {
		var files []*ast.File
		for _, name := range pkg.GoFiles {
			file, err := parser.ParseFile(fset, filepath.Join(pkg.Dir, name), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, file)
		}
		info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
		if _, err := (&types.Config{Importer: imports}).Check(pkg.ImportPath, fset, files, info); err != nil {
			t.Fatalf("type check %s: %v", pkg.ImportPath, err)
		}
		isRecord := func(typ types.Type) bool {
			if pointer, ok := typ.Underlying().(*types.Pointer); ok {
				typ = pointer.Elem()
			}
			named, ok := types.Unalias(typ).(*types.Named)
			return ok && named.Obj().Name() == "OperationRecord" && named.Obj().Pkg().Path() == self
		}
		owned := func(field string) bool {
			return field == "Terminal" || field == "Result" || field == "RecoveryRequired"
		}
		for _, file := range files {
			for _, decl := range file.Decls {
				scope := "package declaration"
				if function, ok := decl.(*ast.FuncDecl); ok {
					scope = function.Name.Name
				}
				if slices.Contains(outcomeWritersAwaitingMigration, pkg.ImportPath+"."+scope) {
					continue
				}
				report := func(node ast.Node, field string) {
					t.Error(fmt.Sprintf("%s: %s sets OperationRecord.%s; end the operation with an outcome from %s", fset.Position(node.Pos()), scope, field, self))
				}
				ast.Inspect(decl, func(node ast.Node) bool {
					switch node := node.(type) {
					case *ast.AssignStmt:
						for _, target := range node.Lhs {
							selector, ok := target.(*ast.SelectorExpr)
							if !ok || !owned(selector.Sel.Name) {
								continue
							}
							if selection := info.Selections[selector]; selection != nil && isRecord(selection.Recv()) {
								report(node, selector.Sel.Name)
							}
						}
					case *ast.CompositeLit:
						if typed, ok := info.Types[node]; !ok || !isRecord(typed.Type) {
							return true
						}
						for _, element := range node.Elts {
							if pair, ok := element.(*ast.KeyValueExpr); ok {
								if key, ok := pair.Key.(*ast.Ident); ok && owned(key.Name) {
									report(pair, key.Name)
								}
							}
						}
					}
					return true
				})
			}
		}
	}
}
