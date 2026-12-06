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

package agent_test

import (
	"os/exec"
	"strings"
	"testing"
)

// forbiddenImports are the packages nothing under internal/agent may link,
// directly or transitively: the agent runs on a host, outside the cluster,
// and must not pull in Kubernetes, controller-runtime, the API types, the
// controllers or the provider contract package (which depends on them).
var forbiddenImports = []string{
	"k8s.io/",
	"sigs.k8s.io/",
	"github.com/projectbeskar/virtrigaud/api/",
	"github.com/projectbeskar/virtrigaud/internal/controller",
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts",
}

func TestImportBoundary(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", "github.com/projectbeskar/virtrigaud/internal/agent/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	deps := strings.Fields(string(out))
	if len(deps) < 10 {
		t.Fatalf("go list returned too few packages: %v", deps)
	}
	for _, d := range deps {
		for _, f := range forbiddenImports {
			if strings.HasPrefix(d, f) {
				t.Errorf("internal/agent links %s", d)
			}
		}
	}
	// The host helper protocol packages are listed too.
	for _, want := range []string{"internal/agent/hostsup/wire", "internal/agent/hostsup/role", "internal/agent/internal/peercred"} {
		if !containsSuffix(deps, want) {
			t.Errorf("%s not in the dependency list", want)
		}
	}
	// The store must actually be under test: its own packages are listed.
	for _, want := range []string{"internal/agent/journal", "internal/agent/opstore", "internal/agent/executor", "go.etcd.io/bbolt"} {
		found := false
		for _, d := range deps {
			if strings.HasSuffix(d, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s not in the dependency list", want)
		}
	}
}

// containsSuffix reports whether a dependency in deps ends with want.
func containsSuffix(deps []string, want string) bool {
	for _, d := range deps {
		if strings.HasSuffix(d, want) {
			return true
		}
	}
	return false
}

// goListDeps lists the dependencies of pkg built with tags ("" for none).
func goListDeps(t *testing.T, tags, pkg string) []string {
	t.Helper()
	args := []string{"list", "-deps", "-f", "{{.ImportPath}}"}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	out, err := exec.Command("go", append(args, pkg)...).CombinedOutput()
	if err != nil {
		t.Fatalf("go list %s: %v\n%s", pkg, err, out)
	}
	deps := strings.Fields(string(out))
	if len(deps) < 5 {
		t.Fatalf("go list %s returned too few packages: %v", pkg, deps)
	}
	return deps
}

// TestImportBoundaryHelper: the privileged host helper links no network
// server, TLS, gRPC or Kubernetes code (its only input is a local socket),
// and a release build of the agent links neither the helper server nor its
// client nor a D-Bus library.
func TestImportBoundaryHelper(t *testing.T) {
	const module = "github.com/projectbeskar/virtrigaud/"
	forbidden := []string{"google.golang.org/grpc", "net/http", "crypto/tls", "k8s.io/", "sigs.k8s.io/"}
	for _, pkg := range []string{module + "internal/agent/hostsup/server", module + "cmd/vrtg-helper"} {
		deps := goListDeps(t, "virtrigaud_dev", pkg)
		if !containsSuffix(deps, "internal/agent/hostsup/server") {
			t.Errorf("%s: the helper server is not in its dependency list", pkg)
		}
		for _, d := range deps {
			for _, f := range forbidden {
				if d == f || strings.HasPrefix(d, f) {
					t.Errorf("%s links %s", pkg, d)
				}
			}
		}
	}
	for _, d := range goListDeps(t, "", module+"cmd/vrtg-agent") {
		for _, f := range []string{module + "internal/agent/hostsup/server", module + "internal/agent/hostsup/client", "github.com/godbus/dbus"} {
			if strings.HasPrefix(d, f) {
				t.Errorf("a release build of the agent links %s", d)
			}
		}
	}
	// And the helper's release build links no helper code at all.
	for _, d := range goListDeps(t, "", module+"cmd/vrtg-helper") {
		if strings.Contains(d, "internal/agent/hostsup") {
			t.Errorf("a release build of vrtg-helper links %s", d)
		}
	}
}
