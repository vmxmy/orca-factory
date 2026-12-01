package machine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestPureCoreArchitectureBoundary enforces Functional Core, Imperative Shell:
// pure domain packages (machine, task) and *_decide.go decision kernels
// must never import I/O/adapter packages or read wall-clock time via time.Now().
func TestPureCoreArchitectureBoundary(t *testing.T) {
	forbiddenImports := map[string]bool{
		"context":                                     true,
		"database/sql":                                true,
		"log/slog":                                    true,
		"net":                                         true,
		"net/http":                                    true,
		"os":                                          true,
		"os/exec":                                     true,
		"syscall":                                     true,
		"github.com/vmxmy/orca-factory/driver/internal/feishu": true,
		"github.com/vmxmy/orca-factory/driver/internal/github": true,
		"github.com/vmxmy/orca-factory/driver/internal/issues": true,
		"github.com/vmxmy/orca-factory/driver/internal/orca":   true,
		"github.com/vmxmy/orca-factory/driver/internal/runx":   true,
	}

	internalRoot := filepath.Clean("..")
	purePackages := map[string]bool{
		"machine": true,
		"task":    true,
	}

	var checked int
	err := filepath.WalkDir(internalRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(internalRoot, path)
		if err != nil {
			return err
		}
		pkg := filepath.Dir(rel)
		base := filepath.Base(rel)
		if !purePackages[pkg] && !strings.HasSuffix(base, "_decide.go") {
			return nil
		}
		checked++
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Errorf("parse %s: %v", rel, err)
			return nil
		}
		for _, imp := range file.Imports {
			unquoted, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if forbiddenImports[unquoted] {
				t.Errorf("%s: pure core file must not import %q", rel, unquoted)
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if ok && ident.Name == "time" && sel.Sel.Name == "Now" {
				t.Errorf("%s:%d: pure core file must not call time.Now() directly; inject time as a parameter", rel, fset.Position(call.Pos()).Line)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 4 {
		t.Fatalf("expected at least 4 pure core files checked, got %d", checked)
	}
}
