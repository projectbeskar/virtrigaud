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

package helper

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
)

// nopVMM is a vmm helper that does nothing.
type nopVMM struct{}

func (nopVMM) CreateLeaf(context.Context, uint64, layout.Kind, string, client.LeafLimits) (client.LeafInfo, error) {
	return client.LeafInfo{}, nil
}
func (nopVMM) KillLeaf(context.Context, uint64, layout.Kind, string) error { return nil }
func (nopVMM) KillHelpers(context.Context, uint64, []byte) error           { return nil }
func (nopVMM) RemoveLeaf(context.Context, uint64, layout.Kind, string) error {
	return nil
}
func (nopVMM) ScanVMM(context.Context) (client.ScanResult, error) { return client.ScanResult{}, nil }

type verified struct{}

func (verified) VerifiedScope() (uint64, bool) { return 1, true }

// TestRunnerRequiresFence: a runner is built only next to the real fence;
// without it (or without the helper) New refuses.
func TestRunnerRequiresFence(t *testing.T) {
	if _, err := New(nopVMM{}, nil); !errors.Is(err, ErrNoFence) {
		t.Errorf("without a fence: %v", err)
	}
	if _, err := New(nopVMM{}, &vmmfence.Scope{}); !errors.Is(err, ErrNoFence) {
		t.Errorf("with a zero fence: %v", err)
	}
	fence, err := vmmfence.NewScope(vmmfence.ScopeOptions{VMM: nopVMM{}, Source: verified{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(nil, fence); !errors.Is(err, ErrNoHelper) {
		t.Errorf("without a helper: %v", err)
	}
	r, err := New(nopVMM{}, fence)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), Request{}); !errors.Is(err, ErrNotImplemented) {
		t.Errorf("Run: %v", err)
	}
}

// TestNewTakesTheRealFenceByType: New's fence parameter is *vmmfence.Scope,
// not the Fence interface, so neither vmmfence.Unknown nor vmmfence.Dev can
// be passed.
func TestNewTakesTheRealFenceByType(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "runner_linux.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "New" || fn.Recv != nil {
			continue
		}
		found = true
		params := fn.Type.Params.List
		last := params[len(params)-1]
		star, ok := last.Type.(*ast.StarExpr)
		if !ok {
			t.Fatalf("New's fence parameter is not a pointer")
		}
		sel, ok := star.X.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Scope" {
			t.Errorf("New's fence parameter is not *vmmfence.Scope")
		}
	}
	if !found {
		t.Fatal("no New")
	}
}
