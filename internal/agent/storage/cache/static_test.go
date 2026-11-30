//go:build virtrigaud_dev

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cache

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every fsync of the package goes through syncPoint, so that each
// durability point has a named guard: a static check over the sources.
func TestEveryFsyncIsANamedDurabilityPoint(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	banned := map[string]bool{"Sync": true, "Datasync": true, "RenameDurable": true, "Fsync": true, "Fdatasync": true, "WritePrealloc": true}
	fset := token.NewFileSet()
	seen := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if sel.Sel.Name == "syncPoint" {
					seen++
				}
				if banned[sel.Sel.Name] && fn.Name.Name != "syncPoint" {
					t.Errorf("%s: %s calls %s outside syncPoint", fset.Position(call.Pos()), fn.Name.Name, sel.Sel.Name)
				}
				return true
			})
		}
	}
	require.Positive(t, seen)
}

// The guard list in the documentation names every durability point.
func TestDurabilityPointsAreDocumented(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "docs", "per-host-agent-development.md"))
	require.NoError(t, err)
	for _, g := range []string{"cache-sync-tmp-mkdir", "cache-sync-image", "cache-sync-tmp-op", "cache-sync-sha256-publish",
		"cache-sync-tmp-publish", "cache-sync-quarantine-sha256", "cache-sync-quarantine-trash", "cache-sync-discard-tmp",
		"cache-sync-evict-sha256", "cache-sync-evict-trash", "cache-sync-evict-rmtree", "cache-sync-gc-trash", "cache-sync-recover-tmp",
		"cache-sync-recover-quarantine-tmp", "cache-sync-recover-quarantine-trash"} {
		require.Contains(t, string(b), g)
	}
}
