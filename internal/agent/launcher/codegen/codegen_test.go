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

package codegen

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// TestEveryMutationMacroIsRefused: every VRTG_MUT_ macro used in the
// launcher's sources (the generated header included) is refused outside a
// mutation build by mutations.h, which the launcher includes, and has a
// round in hack/launcher.sh's mutation list.
func TestEveryMutationMacroIsRefused(t *testing.T) {
	src := filepath.Join(repoRoot, "cmd", "vrtg-launcher")
	var files []string
	for _, pat := range []string{"*.c", "*.h", filepath.Join("test", "*.c")} {
		m, err := filepath.Glob(filepath.Join(src, pat))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	used := map[string]bool{}
	re := regexp.MustCompile(`VRTG_MUT_[A-Z0-9_]+`)
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- a launcher source file
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllString(string(b), -1) {
			used[m] = true
		}
	}
	if len(used) < 10 {
		t.Fatalf("only %d mutation macros found", len(used))
	}
	guard, err := os.ReadFile(filepath.Join(src, "mutations.h"))
	if err != nil {
		t.Fatal(err)
	}
	launcher, err := os.ReadFile(filepath.Join(src, "launcher.c"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(launcher), `#include "mutations.h"`) {
		t.Fatal("launcher.c does not include mutations.h")
	}
	script, err := os.ReadFile(filepath.Join(repoRoot, "hack", "launcher.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for m := range used {
		refusal := "#if defined(" + m + ") && !defined(VRTG_MUTATION)\n#error"
		if !strings.Contains(string(guard), refusal) {
			t.Errorf("%s has no refusal in mutations.h", m)
		}
		if !regexp.MustCompile(`\|[^|"]*\b` + m + `\b[^|"]*\|`).Match(script) {
			t.Errorf("%s has no round in hack/launcher.sh", m)
		}
	}
}

const repoRoot = "../../../.."

// TestGeneratedFilesAreCurrent: every generated file on disk is what the
// generator produces now (run make generate-launcher-profiles otherwise),
// and no stale golden file is left.
func TestGeneratedFilesAreCurrent(t *testing.T) {
	files, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(repoRoot, name)) // #nosec G304 -- a generated file
		if err != nil {
			t.Fatalf("%s: %v (run make generate-launcher-profiles)", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s is not current: run make generate-launcher-profiles", name)
		}
	}
	gold, _ := filepath.Glob(filepath.Join(repoRoot, GoldenDir, "*.json"))
	for _, g := range gold {
		rel := filepath.ToSlash(strings.TrimPrefix(g, repoRoot+"/"))
		if _, ok := files[rel]; !ok {
			t.Errorf("stale golden file %s", rel)
		}
	}
}

// TestHeaderShape: test-only profiles are compiled only into the test
// build, and the mutant filters only into mutation builds.
func TestHeaderShape(t *testing.T) {
	files, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	h := string(files[ProfilesHeader])
	for _, p := range profile.All() {
		marker := "/* ---- " + p.Key() + ":"
		i := strings.Index(h, marker)
		if i < 0 {
			t.Fatalf("%s missing from the header", p.Key())
		}
		guarded := strings.HasPrefix(h[i+strings.Index(h[i:], "\n")+1:], "#ifdef "+TestBuildMacro)
		if guarded != p.TestOnly {
			t.Errorf("%s: test-build guard %v, test-only %v", p.Key(), guarded, p.TestOnly)
		}
	}
	if strings.Count(h, "vrtg_mutfilter_") != 2*len(profile.All()) || strings.Count(h, "#ifdef "+MutationWriteAnyFD) != len(profile.All())+1 {
		t.Error("mutant filters are not all guarded")
	}
}

// TestCompileAllRefusesAWrongGoldenVerdict: a golden probe that disagrees
// with the policy stops the generator.
func TestCompileAllRefusesAWrongGoldenVerdict(t *testing.T) {
	ps := profile.All()
	ps[0].Probes = append([]profile.Probe{}, ps[0].Probes...)
	ps[0].Probes[0].Want = profile.Errno(profile.EPERM)
	ps[0].Probes[0].Run = "EPERM"
	if _, err := CompileAll(ps[:1]); err == nil || !strings.Contains(err.Error(), "golden table says") {
		t.Fatalf("CompileAll: %v", err)
	}
	ps = profile.All()
	ps = append(ps, ps[0])
	if _, err := CompileAll(ps); err == nil || !strings.Contains(err.Error(), "share id") {
		t.Fatalf("CompileAll with a duplicate id: %v", err)
	}
}
