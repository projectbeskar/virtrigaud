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

package guard

import (
	"bufio"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"testing"
)

// TestAllListsEveryGuard: All lists every Name constant declared in guard.go,
// exactly once. hack/agent-mutation.sh reads the constants from the source;
// a guard missing from All is refused by TestMutationGuardIsKnown, a failure
// the script must not mistake for a killed mutant.
func TestAllListsEveryGuard(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "guard.go", nil, 0)
	if err != nil {
		t.Fatalf("parse guard.go: %v", err)
	}
	var declared []string
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "Name" {
				continue
			}
			for _, v := range vs.Values {
				lit, ok := v.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("a Name constant is not a string literal: %v", v)
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("unquote %s: %v", lit.Value, err)
				}
				declared = append(declared, s)
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("no Name constants found in guard.go")
	}
	listed := map[string]int{}
	for _, n := range All() {
		listed[string(n)]++
	}
	for name, count := range listed {
		if count != 1 {
			t.Errorf("All lists %q %d times", name, count)
		}
		if !slices.Contains(declared, name) {
			t.Errorf("All lists %q, which guard.go does not declare", name)
		}
	}
	for _, name := range declared {
		if listed[name] == 0 {
			t.Errorf("guard %q is declared but missing from All", name)
		}
	}
}

// declaredGuards returns the string constants of type typeName declared in
// the Go file path, in any form (grouped or not, several per line).
func declaredGuards(t *testing.T, path, typeName string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	var out []string
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != typeName {
				continue
			}
			for _, v := range vs.Values {
				if lit, ok := v.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					s, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatalf("unquote %s: %v", lit.Value, err)
					}
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// scriptGuards returns the guard names hack/agent-mutation.sh reads from
// path: one declaration per line, "<ident> <typeName> = \"<name>\"".
func scriptGuards(t *testing.T, path, typeName string) []string {
	t.Helper()
	re := regexp.MustCompile(`^[[:space:]]*[A-Za-z0-9_]+ ` + typeName + ` = "([a-z0-9-]+)"$`)
	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fh.Close() }()
	var out []string
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		if m := re.FindStringSubmatch(sc.Text()); m != nil {
			out = append(out, m[1])
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestMutationScriptSeesEveryGuard: hack/agent-mutation.sh reads guard names
// from the source line by line; every guard constant each of its files
// declares must have the one form it reads, or the script would never switch
// that guard off and its removal would go unnoticed.
func TestMutationScriptSeesEveryGuard(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..")
	for _, c := range []struct{ file, typeName string }{
		{"internal/agent/internal/guard/guard.go", "Name"},
		{"internal/controller/mutation_guard.go", "mutationGuard"},
		{"internal/operation/grantverify/mutation_guard.go", "mutationGuard"},
		{"internal/operation/custody/mutation_guard_dev.go", "mutationGuard"},
		{"internal/fencing/mutation_guard.go", "mutationGuard"},
	} {
		path := filepath.Join(root, c.file)
		declared, read := declaredGuards(t, path, c.typeName), scriptGuards(t, path, c.typeName)
		if len(declared) == 0 {
			t.Errorf("%s declares no %s constant", c.file, c.typeName)
		}
		slices.Sort(declared)
		slices.Sort(read)
		if !slices.Equal(declared, read) {
			t.Errorf("%s: declared %v, the mutation script reads %v", c.file, declared, read)
		}
	}
	// The script's agent list is guard.All().
	var all []string
	for _, n := range All() {
		all = append(all, string(n))
	}
	read := scriptGuards(t, filepath.Join(root, "internal/agent/internal/guard/guard.go"), "Name")
	slices.Sort(all)
	slices.Sort(read)
	if !slices.Equal(all, read) {
		t.Errorf("All() %v, the mutation script reads %v", all, read)
	}
}
