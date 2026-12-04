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
// that the harness stays out of every shipped binary.

package harness_test

import (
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

// forbiddenInBinaries are the packages no binary under cmd/ may link, in a
// release or a development build: the test tooling under test/ (the harness,
// its command, the lab identity) and the test helpers the harness builds on,
// which hold no production code path.
var forbiddenInBinaries = []string{
	module + "/test/",
	module + "/internal/agent/attest/attesttest",
	module + "/internal/agent/hostcheck/hostchecktest",
	module + "/internal/hostidentity/hostidentitytest",
}

// goList runs go list with args and returns its output fields.
func goList(t *testing.T, args ...string) []string {
	t.Helper()
	out, err := exec.Command("go", append([]string{"list"}, args...)...).CombinedOutput() // #nosec G204 -- fixed arguments
	if err != nil {
		t.Fatalf("go list %v: %v\n%s", args, err, out)
	}
	return strings.Fields(string(out))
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

// TestNoBinaryLinksTheHarness: no binary under cmd/ (the agent, the signer
// tooling, the manager, the Providers, the CLIs) links the harness or the
// test helpers it uses, in a release or a development build.
func TestNoBinaryLinksTheHarness(t *testing.T) {
	for _, tags := range []string{"", devTag} {
		deps := goList(t, "-tags", tags, "-deps", "-f", "{{.ImportPath}}", module+"/cmd/...")
		if len(deps) < 100 {
			t.Fatalf("tags %q: go list returned too few packages: %d", tags, len(deps))
		}
		agent := false
		for _, d := range deps {
			if d == module+"/internal/agent/daemon" {
				agent = true
			}
			for _, f := range forbiddenInBinaries {
				if strings.HasPrefix(d, f) {
					t.Errorf("tags %q: a binary under cmd/ links %s", tags, d)
				}
			}
		}
		if !agent {
			t.Errorf("tags %q: the agent's daemon is not among the binaries' dependencies; the check covers nothing", tags)
		}
	}
}

// TestReleaseAgentHasNoHarnessSymbols: a release build of vrtg-agent
// carries no symbol of the harness, its command or the lab identity.
func TestReleaseAgentHasNoHarnessSymbols(t *testing.T) {
	if testing.Short() {
		t.Skip("builds vrtg-agent")
	}
	bin := filepath.Join(t.TempDir(), "vrtg-agent")
	if out, err := exec.Command("go", "build", "-o", bin, module+"/cmd/vrtg-agent").CombinedOutput(); err != nil { // #nosec G204 -- fixed arguments
		t.Fatalf("build vrtg-agent: %v\n%s", err, out)
	}
	out, err := exec.Command("go", "tool", "nm", bin).CombinedOutput() // #nosec G204 -- a path of this test
	if err != nil {
		t.Fatalf("go tool nm: %v\n%s", err, out)
	}
	syms := string(out)
	if !strings.Contains(syms, "internal/agent/daemon.Run") {
		t.Fatal("the agent binary's symbol table does not name daemon.Run; the check covers nothing")
	}
	for _, f := range []string{"test/agent-lab", "attesttest", "hostchecktest", "hostidentitytest"} {
		if strings.Contains(syms, f) {
			t.Errorf("the release agent binary carries a %s symbol", f)
		}
	}
}
