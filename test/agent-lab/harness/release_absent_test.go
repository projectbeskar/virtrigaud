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

// This file has no build constraint: its tests run in every build, so that
// both `make test` (release build) and the development-build tests check
// that the harness and every test helper stay out of every shipped binary.

package harness_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// module is this repository's module path.
const module = "github.com/projectbeskar/virtrigaud"

// devTag is the development build tag the harness is compiled under.
const devTag = "virtrigaud_dev"

// Harness packages.
const (
	harnessPkg    = module + "/test/agent-lab/harness"
	harnessCmdPkg = module + "/test/agent-lab/cmd/vrtg-agent-harness"
)

// Package paths of the rule below.
const (
	testToolingPrefix = module + "/test/"
	internalPrefix    = module + "/internal/"
	// cmdInternalPrefix holds the binaries' shared internal packages.
	cmdInternalPrefix = module + "/cmd/internal/"
	// attestPkg is a production package whose name ends in "test".
	attestPkg = module + "/internal/agent/attest"
	// testingPkg is the standard library's test framework.
	testingPkg = "testing"
)

// forbidden reports why a binary must not link the package path pkg, or ""
// when it may: any package under test/ (the harness, its command, the lab
// identity and every other lab tool), any package under internal/ or
// cmd/internal/ whose last path element ends in "test" (the test helpers:
// attesttest, hostchecktest, hostidentitytest, signtest, trusttest,
// journaltest and any new one), except the production package
// internal/agent/attest, and the testing package.
func forbidden(pkg string) string {
	internal := strings.HasPrefix(pkg, internalPrefix) || strings.HasPrefix(pkg, cmdInternalPrefix)
	switch {
	case pkg == testingPkg:
		return "the testing package"
	case strings.HasPrefix(pkg, testToolingPrefix):
		return "test tooling"
	case internal && pkg != attestPkg && strings.HasSuffix(filepath.Base(pkg), "test"):
		return "a test helper"
	}
	return ""
}

// goCmd is a go command whose build flags come only from its arguments: an
// inherited GOFLAGS (for example -tags=virtrigaud_dev) would otherwise make
// the release checks check a development build.
func goCmd(args ...string) *exec.Cmd {
	cmd := exec.Command("go", args...) // #nosec G204 -- fixed arguments
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	return cmd
}

// goList runs go list with args and returns its output fields.
func goList(t *testing.T, args ...string) []string {
	t.Helper()
	out, err := goCmd(append([]string{"list"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("go list %v: %v\n%s", args, err, out)
	}
	return strings.Fields(string(out))
}

// tagArgs are the go flags of a build with tags ("" is a release build).
func tagArgs(tags string) []string {
	if tags == "" {
		return nil
	}
	return []string{"-tags", tags}
}

// TestForbiddenRule pins the rule's edges.
func TestForbiddenRule(t *testing.T) {
	for pkg, want := range map[string]bool{
		testingPkg:      true,
		"testing/quick": false,
		harnessPkg:      true,
		harnessCmdPkg:   true,
		module + "/test/agent-lab/internal/labpki":   true,
		module + "/internal/agent/attest/attesttest": true,
		module + "/internal/agent/trust/trusttest":   true,
		module + "/internal/operation/signtest":      true,
		module + "/internal/agent/attest":            false,
		module + "/internal/agent/daemon":            false,
		module + "/internal/hostidentity":            false,
		module + "/cmd/internal/envtestutil":         false,
		module + "/cmd/internal/clitest":             true,
		module + "/cmd/vrtg":                         false,
	} {
		if got := forbidden(pkg) != ""; got != want {
			t.Errorf("%s: forbidden %v, want %v", pkg, got, want)
		}
	}
}

// TestHarnessIsEmptyInReleaseBuilds: without the development build tag the
// harness package holds only its package comment and the harness command
// holds no file at all; with the tag both compile.
func TestHarnessIsEmptyInReleaseBuilds(t *testing.T) {
	if got := goList(t, "-f", "{{join .GoFiles \" \"}}", harnessPkg); len(got) != 1 || got[0] != "doc.go" {
		t.Fatalf("release build of the harness compiles %v, want only doc.go", got)
	}
	if got := goList(t, "-e", "-f", "{{join .GoFiles \" \"}}", harnessCmdPkg); len(got) != 0 {
		t.Fatalf("release build of the harness command compiles %v, want nothing", got)
	}
	if got := goList(t, "-tags", devTag, "-f", "{{join .GoFiles \" \"}}", harnessPkg); len(got) < 4 {
		t.Fatalf("development build of the harness compiles only %v", got)
	}
	if got := goList(t, "-tags", devTag, "-f", "{{join .GoFiles \" \"}}", harnessCmdPkg); len(got) == 0 {
		t.Fatal("development build of the harness command compiles nothing")
	}
}

// TestNoBinaryLinksTestCode: no binary under cmd/ (the agent, the manager,
// the Providers, the CLIs and tools) links test tooling, a test helper or the
// testing package, in a release or a development build.
func TestNoBinaryLinksTestCode(t *testing.T) {
	for _, tags := range []string{"", devTag} {
		mains := goList(t, append(tagArgs(tags), "-f", "{{if eq .Name \"main\"}}{{.ImportPath}}{{end}}", module+"/cmd/...")...)
		if len(mains) < 10 {
			t.Fatalf("tags %q: only %d binaries under cmd/: %v", tags, len(mains), mains)
		}
		deps := goList(t, append(append(tagArgs(tags), "-deps", "-f", "{{.ImportPath}}"), mains...)...)
		agent := false
		for _, d := range deps {
			if d == module+"/internal/agent/daemon" {
				agent = true
			}
			if why := forbidden(d); why != "" {
				t.Errorf("tags %q: a binary under cmd/ links %s (%s)", tags, d, why)
			}
		}
		if !agent {
			t.Errorf("tags %q: the agent's daemon is not among the binaries' dependencies; the check covers nothing", tags)
		}
	}
}

// symbolPrefixes are the linker's prefixes of type descriptors and
// interface tables, stripped before a symbol's package path is read.
var symbolPrefixes = []string{"go:itab.", "type:"}

// forbiddenSymbol reports why a symbol name must not be in a binary, by the
// same rule as forbidden, applied to the symbol's package path: a leading
// "type:" or "go:itab." and pointer stars are stripped, and the name is cut
// at the first "[" (a generic instantiation's type arguments) and the first
// "," (an interface table's interface) before the package path is read.
func forbiddenSymbol(name string) string {
	for _, p := range symbolPrefixes {
		name = strings.TrimPrefix(name, p)
	}
	name = strings.TrimLeft(name, "*")
	if i := strings.IndexAny(name, "[,"); i >= 0 {
		name = name[:i]
	}
	if strings.HasPrefix(name, testingPkg+".") {
		return forbidden(testingPkg)
	}
	if !strings.HasPrefix(name, module+"/") {
		return ""
	}
	// The package path ends at the first dot after the last slash.
	slash := strings.LastIndex(name, "/")
	dot := strings.Index(name[slash:], ".")
	if dot < 0 {
		return ""
	}
	return forbidden(name[:slash+dot])
}

// TestForbiddenSymbolRule pins how symbol names are read.
func TestForbiddenSymbolRule(t *testing.T) {
	for name, want := range map[string]bool{
		"testing.(*T).Run": true,
		module + "/internal/agent/attest/attesttest.Attest":            true,
		module + "/test/agent-lab/harness.Init":                        true,
		module + "/internal/agent/attest.NewChallenges":                false,
		module + "/internal/agent/daemon.Run":                          false,
		"type:*" + module + "/internal/agent/attest/attesttest.Signer": true,
		"type:" + module + "/test/agent-lab/harness.Event":             true,
		"type:*testing.T": true,
		"go:itab.*" + module + "/internal/agent/hostcheck/hostchecktest.Fake,io.Reader":                      true,
		"go:itab.*" + module + "/internal/agent/daemon.notes," + module + "/internal/agent/systemd.Notifier": false,
		module + "/internal/agent/daemon.f[" + module + "/internal/agent/attest/attesttest.Signer]":          false,
		module + "/internal/operation/signtest.New[go.shape.int]":                                            true,
		"type:" + module + "/internal/agent/opstore.Set[" + module + "/test/x.T]":                            false,
		"runtime.main": false,
	} {
		if got := forbiddenSymbol(name) != ""; got != want {
			t.Errorf("symbol %s: forbidden %v, want %v", name, got, want)
		}
	}
}

// TestReleaseAgentHasNoTestSymbols: a release build of vrtg-agent carries
// no symbol of test tooling, a test helper or the testing package.
func TestReleaseAgentHasNoTestSymbols(t *testing.T) {
	if testing.Short() {
		t.Skip("builds vrtg-agent")
	}
	bin := filepath.Join(t.TempDir(), "vrtg-agent")
	if out, err := goCmd("build", "-o", bin, module+"/cmd/vrtg-agent").CombinedOutput(); err != nil {
		t.Fatalf("build vrtg-agent: %v\n%s", err, out)
	}
	out, err := goCmd("tool", "nm", bin).CombinedOutput()
	if err != nil {
		t.Fatalf("go tool nm: %v\n%s", err, out)
	}
	seen := false
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		name := strings.Join(f[2:], " ")
		if name == module+"/internal/agent/daemon.Run" {
			seen = true
		}
		if why := forbiddenSymbol(name); why != "" {
			t.Errorf("the release agent binary carries %s (%s)", name, why)
		}
	}
	if !seen {
		t.Fatal("the agent binary's symbol table does not name daemon.Run; the check covers nothing")
	}
}
