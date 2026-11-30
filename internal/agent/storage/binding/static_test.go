//go:build virtrigaud_dev && linux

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

package binding

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage"
)

// Every fsync of the package goes through syncPoint, so that each
// durability point has a named guard; and no flock is ever taken on a pool
// file (blind to the VMM's OFD locks): a static check over the sources.
func TestEveryFsyncIsANamedDurabilityPoint(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	banned := map[string]bool{"Sync": true, "Datasync": true, "RenameDurable": true, "Fsync": true, "Fdatasync": true, "Flock": true}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Name.Name == "syncPoint" {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && banned[sel.Sel.Name] {
					t.Errorf("%s: %s calls %s outside syncPoint", fset.Position(call.Pos()), fn.Name.Name, sel.Sel.Name)
				}
				return true
			})
		}
	}
}

// No record, audit event, log line or error carries the seed content or the
// image URL, on the success and the failure paths; the pool holds the user
// data only inside seed.iso.
func TestNoSecretsOutsideTheSeed(t *testing.T) {
	x := newBx(t)
	s := x.spec(4096)
	x.mustCreate(s)
	bad := x.spec(4096)
	bad.RootSize = 1
	_, err := x.create(bad)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "CANARY")
	x.images.err = os.ErrDeadlineExceeded
	_, err = x.create(x.spec(4096))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "CANARY")

	var dump bytes.Buffer
	require.NoError(t, x.j.View(context.Background(), func(tx *journal.Tx) error {
		for _, b := range storage.Buckets() {
			if err := tx.ForEach(b, nil, func(k, v []byte) error {
				dump.Write(k)
				dump.Write(v)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	x.mu.Lock()
	for _, a := range x.audits {
		dump.WriteString(a.Event + a.Detail + a.Reason)
	}
	dump.Write(x.logs.Bytes())
	x.mu.Unlock()
	assert.NotContains(t, dump.String(), "CANARY")

	require.NoError(t, filepath.Walk(x.pools.Dir(), func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || fi.Name() == "seed.iso" {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		assert.NotContains(t, string(b), "CANARY", p)
		return nil
	}))
}
