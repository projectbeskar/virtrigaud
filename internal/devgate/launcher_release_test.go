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

package devgate

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// launcherNames are the names that mark a build of the per-host agent's
// launcher or of the static artefacts its profiles run (the qemu-img built
// here, the pinned Cloud Hypervisor release and firmware; development
// builds only): their programs, scripts and make targets.
var launcherNames = []string{"vrtg-launcher", "hack/launcher", "launcher-toolchain", "build-launcher",
	"verify-launcher", "test-launcher", "launcher-mutation", "generate-launcher-profiles", "launcher/codegen",
	"qemu-img-static", "build-qemu-img", "verify-qemu-img", "launcher/artefact", "bin/qemu-img",
	"cloud-hypervisor-static", "bin/cloud-hypervisor"}

// devTestJob is the one CI job allowed to build and test the launcher; it
// ships nothing.
const devTestJob = "test-dev"

// releaseRootTargets are the Makefile targets release builds use, besides
// those the release workflows call by name.
var releaseRootTargets = []string{"build", "build-installer", "docker-build", "docker-build-multiplatform",
	"docker-push", "docker-buildx", "docker-buildx-providers", "gen-helm-crds", "manifests", "generate"}

// withoutJob returns a workflow without the job named job (the lines from
// "  <job>:" to the next job or top-level key).
func withoutJob(workflow, job string) (string, bool) {
	lines := strings.Split(workflow, "\n")
	var out []string
	in, found := false, false
	jobKey := regexp.MustCompile(`^  [A-Za-z0-9_-]+:\s*$`)
	for _, l := range lines {
		switch {
		case l == "  "+job+":":
			in, found = true, true
			continue
		case in && (jobKey.MatchString(l) || (l != "" && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "#"))):
			in = false
		}
		if !in {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n"), found
}

// makeRule is one Makefile rule.
type makeRule struct {
	prereqs []string
	recipe  []string
}

var (
	ruleRE    = regexp.MustCompile(`^([A-Za-z0-9_./%-]+(?:\s+[A-Za-z0-9_./%-]+)*)\s*:([^=].*)?$`)
	subMakeRE = regexp.MustCompile(`(?:\$\(MAKE\)|\bmake)\s+((?:-[A-Za-z]\S*\s+)*)([A-Za-z0-9_ .-]+)`)
)

// parseMakefile returns the rules of a Makefile by target (a target with
// several rule lines gets their union).
func parseMakefile(text string) map[string]*makeRule {
	rules := map[string]*makeRule{}
	var cur []*makeRule
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "\t") {
			for _, r := range cur {
				r.recipe = append(r.recipe, l)
			}
			continue
		}
		m := ruleRE.FindStringSubmatch(l)
		if m == nil || strings.HasPrefix(l, ".PHONY") {
			if strings.TrimSpace(l) != "" && !strings.HasPrefix(l, "#") {
				cur = nil
			}
			continue
		}
		pre := m[2]
		if i := strings.Index(pre, "##"); i >= 0 {
			pre = pre[:i]
		}
		pre = strings.ReplaceAll(pre, "|", " ")
		cur = nil
		for _, t := range strings.Fields(m[1]) {
			r := rules[t]
			if r == nil {
				r = &makeRule{}
				rules[t] = r
			}
			r.prereqs = append(r.prereqs, strings.Fields(pre)...)
			cur = append(cur, r)
		}
	}
	return rules
}

// closure returns every target reachable from roots through prerequisites
// and recursive make calls in recipes, with the recipe lines of each.
func closure(rules map[string]*makeRule, roots []string) map[string][]string {
	out := map[string][]string{}
	queue := append([]string{}, roots...)
	for len(queue) > 0 {
		t := queue[0]
		queue = queue[1:]
		if _, seen := out[t]; seen {
			continue
		}
		r := rules[t]
		if r == nil {
			out[t] = nil
			continue
		}
		out[t] = r.recipe
		queue = append(queue, r.prereqs...)
		for _, l := range r.recipe {
			for _, m := range subMakeRE.FindAllStringSubmatch(l, -1) {
				queue = append(queue, strings.Fields(m[2])...)
			}
		}
	}
	return out
}

// launcherHits names every launcher name in text.
func launcherHits(text string) []string {
	var hits []string
	for _, n := range launcherNames {
		if strings.Contains(text, n) {
			hits = append(hits, n)
		}
	}
	return hits
}

// releaseClosureHits returns the launcher targets and recipe lines in the
// prerequisite closure of the release targets.
func releaseClosureHits(makefile string, roots []string) []string {
	var hits []string
	for t, recipe := range closure(parseMakefile(makefile), roots) {
		for _, h := range launcherHits(t) {
			hits = append(hits, "target "+t+" ("+h+")")
		}
		for _, l := range recipe {
			for _, h := range launcherHits(l) {
				hits = append(hits, "recipe of "+t+" ("+h+")")
			}
		}
	}
	sort.Strings(hits)
	return hits
}

// No release build path builds or ships the per-host agent's launcher or its
// selftest program (development builds only): no Dockerfile, goreleaser
// config or workflow names them, except the CI workflow's development-build
// test job (which ships nothing); and the prerequisite closure of the
// Makefile targets release builds use holds no launcher target or recipe.
func TestNoReleaseBuildShipsTheLauncher(t *testing.T) {
	root := filepath.Join("..", "..")
	var candidates []string
	for _, pattern := range []string{"Dockerfile*", ".goreleaser*", filepath.Join(".github", "workflows", "*"),
		filepath.Join("cmd", "*", "Dockerfile*"), filepath.Join("build", "*")} {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatalf("glob %s: %v", pattern, err)
		}
		candidates = append(candidates, matches...)
	}
	roots := append([]string{}, releaseRootTargets...)
	checked := 0
	for _, path := range candidates {
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			continue
		}
		data, err := os.ReadFile(path) // #nosec G304 -- a repository file named by the globs above
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(data)
		if filepath.Base(path) == "ci.yml" {
			var found bool
			if text, found = withoutJob(text, devTestJob); !found {
				t.Fatalf("%s has no %s job", path, devTestJob)
			}
		} else if strings.Contains(path, filepath.Join(".github", "workflows")) {
			for _, m := range subMakeRE.FindAllStringSubmatch(text, -1) {
				roots = append(roots, strings.Fields(m[2])...)
			}
		}
		checked++
		for _, h := range launcherHits(text) {
			t.Errorf("%s names %s: release builds must never build or ship the launcher", path, h)
		}
	}
	if checked == 0 {
		t.Fatal("found no build files to check")
	}
	makefile, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	rules := parseMakefile(string(makefile))
	for _, r := range []string{"build", "build-installer", "docker-build", "build-launcher", "test-launcher", "build-qemu-img", "verify-qemu-img"} {
		if rules[r] == nil {
			t.Fatalf("Makefile target %s not parsed", r)
		}
	}
	if hits := releaseClosureHits(string(makefile), roots); len(hits) > 0 {
		t.Errorf("release Makefile targets reach the launcher: %v", hits)
	}
}

// The checks above catch a regression: a launcher step outside the
// development test job, and a release target that reaches a launcher target
// directly, through a chain, or by a recursive make call.
func TestLauncherReleaseChecksCatchRegressions(t *testing.T) {
	ci := "on: push\njobs:\n  test-dev:\n    steps:\n      - run: make test-launcher\n  build:\n    steps:\n      - run: make build\n"
	rest, found := withoutJob(ci, devTestJob)
	if !found || len(launcherHits(rest)) != 0 || !strings.Contains(rest, "make build") {
		t.Fatalf("the development job is not cut out exactly: %q", rest)
	}
	leak := ci + "  release:\n    steps:\n      - run: make build-launcher\n"
	if rest, _ := withoutJob(leak, devTestJob); len(launcherHits(rest)) == 0 {
		t.Fatal("a launcher step in another job is not seen")
	}
	afterDev := "jobs:\n  test-dev:\n    steps:\n      - run: make test-launcher\npermissions:\n  launcher-mutation: x\n"
	if rest, _ := withoutJob(afterDev, devTestJob); len(launcherHits(rest)) == 0 {
		t.Fatal("a top-level key after the development job is cut out with it")
	}
	for name, mk := range map[string]string{
		"direct":           "build: gen fmt build-launcher ## x\n\tgo build\n",
		"chain":            "build: a\na: b\nb: launcher-toolchain\n",
		"recursive":        "build: a\na:\n\t$(MAKE) test-launcher\n",
		"script":           "build: a\na:\n\t./hack/launcher.sh build\n",
		"union":            "build: a\nbuild: verify-launcher\na:\n",
		"qemu-img":         "build: a\na: build-qemu-img\n",
		"qemu-img script":  "build: a\na:\n\t./hack/qemu-img-static.sh build\n",
		"cloud-hypervisor": "build: a\na:\n\t./hack/cloud-hypervisor-static.sh install dl\n",
	} {
		if hits := releaseClosureHits(mk, []string{"build"}); len(hits) == 0 {
			t.Errorf("%s: a release target reaching the launcher is not seen", name)
		}
	}
	clean := "build: a ## Build.\na:\n\tgo build\nbuild-launcher: launcher-toolchain\n\t./hack/launcher.sh build\n"
	if hits := releaseClosureHits(clean, []string{"build"}); len(hits) != 0 {
		t.Errorf("an unreachable launcher target is reported: %v", hits)
	}
}
