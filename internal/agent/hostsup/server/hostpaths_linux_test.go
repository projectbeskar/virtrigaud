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

package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// helperPackages are the packages a helper role's code runs, relative to
// this one.
var helperPackages = []string{".", "../anchor", "../sysdbus", "../cgroupfs", "../layout", "../fsident", "../../internal/peercred",
	"../../../../cmd/vrtg-helper"}

// hostPathPrefixes start the absolute host path literals the scan looks
// for.
var hostPathPrefixes = []string{"/proc", "/sys", "/run", "/dev"}

// pathLiterals returns the absolute host path string literals of the
// non-test Go files of dir (format verbs cut at the first %).
func pathLiterals(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || filepath.Base(f) == "hostpaths_linux.go" {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(token.NewFileSet(), f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(af, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			for _, p := range hostPathPrefixes {
				if s == p || strings.HasPrefix(s, p+"/") {
					s, _, _ = strings.Cut(s, "%")
					out[strings.TrimSuffix(s, "/")] = f
				}
			}
			return true
		})
	}
	return out
}

// covered reports whether a path literal is in the table: an entry is the
// literal, or the literal lies under an entry, or (a base path that code
// joins further) an entry lies under it. "<pid>" matches one component.
func covered(lit string, table []HostPath) bool {
	norm := func(p string) string { return strings.ReplaceAll(p, "/<pid>", "/self") }
	l := norm(lit)
	for _, hp := range table {
		e := norm(hp.Path)
		if hp.List {
			if l == e {
				return true
			}
			continue
		}
		if l == e || strings.HasPrefix(l, e+"/") || strings.HasPrefix(e, l+"/") {
			return true
		}
	}
	return false
}

// TestHostPathTableComplete: every absolute host path literal in the helper
// packages is covered by a role's table entry.
func TestHostPathTableComplete(t *testing.T) {
	var table []HostPath
	for _, r := range role.All() {
		table = append(table, RoleHostPaths(r)...)
	}
	n := 0
	for _, dir := range helperPackages {
		for lit, file := range pathLiterals(t, dir) {
			n++
			if !covered(lit, table) {
				t.Errorf("%s: host path %q is not in RoleHostPaths", file, lit)
			}
		}
	}
	if n < 5 {
		t.Fatalf("only %d path literals found: the scan is not looking at the helper code", n)
	}
	// The scan notices a missing entry.
	if covered("/dev/kvm", table) || covered("/proc/sys/vm/x", table) || !covered("/proc/self/task/1/status", table) {
		t.Error("the coverage rule")
	}
}
